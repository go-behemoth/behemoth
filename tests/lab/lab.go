// Package lab runs Behemoth as a system, for tests that send it traffic. A
// scenario is a test that calls Run. The components it runs on are chosen by
// the flags of the test:
//
//	go test ./lab -run Flows -db bun/sqlserver -router gin -kv redis
//	go test ./lab -db all -timeout 60m
//
// For each run of a scenario, the lab starts:
//
//   - the database, and a Redis when -kv asks for one
//   - the replicas: processes with Behemoth and every plugin, which share the
//     storages. -replicas says how many
//   - fakes of the services around Behemoth, which receive its messages and
//     webhooks, and sign users in with OAuth
//
// A scenario sends its requests through a Client, and names no component, so
// the same scenario runs on all of them.
//
// Bubble runs a scenario on a fake clock, for what takes days or weeks.
//
// Database and Redis make the two storages slow, frozen, or unreachable, and
// Restore ends that. Each database server and Redis is behind a proxy, which
// causes these faults. For a SQL database, the replica also wraps the driver,
// which causes the faults that a proxy can't. The lab sets this up by itself, so
// a scenario needs no preparation. A Bubble has no faults.
//
// On sends a client's requests, or an operation, to one of several replicas, and
// Load sends many requests at once.
//
// Gateways and containers are not built yet, and neither are faults of the
// outside services. docs/internal/plans/scenario_tests.md has the plan.
package lab

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/tests/testutils"
)

// chosen holds the combinations that the flags name. Main sets it before any
// test runs, and nothing changes it afterwards. It is a variable of the package
// because a test can't be given what TestMain read from the flags.
var chosen []combination

// Main runs the tests of a package of scenarios, and exits. Call it from
// TestMain, and do nothing before: in the process of a replica, it runs the
// replica instead.
func Main(m *testing.M) {
	if config := os.Getenv(replicaVariable); config != "" {
		os.Exit(runReplica(config))
	}
	options := newOptions()
	options.register(flag.CommandLine)
	flag.Parse()
	var err error
	if chosen, err = options.combinations(); err != nil {
		fmt.Fprintln(os.Stderr, "lab:", err)
		os.Exit(2)
	}
	os.Exit(m.Run())
}

// Lab is the system that one run of a scenario uses. It is also the
// testing.TB of the run, or of the part of it that Part started.
type Lab struct {
	testing.TB
	t *testing.T
	*running
	only *Replica // takes the requests and the operations of this Lab, or nil when the replicas take turns
}

// running is what the parts of one run share.
type running struct {
	replicas []*Replica
	outside  *outsideServices
	clients  atomic.Int64 // counts the clients, each of which gets an address
	turn     atomic.Int64 // counts the requests, which the replicas take in turn
	record   *record

	bubble        bool          // whether the clock is fake
	eventLimit    time.Duration // how long to wait for an event of the webhooks plugin
	recoveryLimit time.Duration // how long the system may take to work again after a fault

	database *testutils.Proxy // in front of the database, or nil for SQLite
	redis    *testutils.Proxy // in front of Redis, or nil without one
	name     string           // the name of the database in testutils.Databases
	sql      bool             // whether the replicas' driver can cause faults

	faultMu sync.Mutex
	windows []window // when something was broken; the last one has no end until Restore
}

func newRunning() *running {
	return &running{record: newRecord(), eventLimit: answerLimit, recoveryLimit: 10 * time.Second}
}

// Need is something that a scenario can't run without. It changes the
// components of a run, whatever the flags say.
type Need func(c *combination)

// NeedsRedis makes a scenario run with a Redis.
func NeedsRedis(c *combination) { c.kv = kvRedis }

// NeedsReplicas makes a scenario run with at least n replicas.
func NeedsReplicas(n int) Need {
	return func(c *combination) { c.replicas = max(c.replicas, n) }
}

// SessionsLast makes a session end d after its sign-in, and nothing extends it.
// Use 10 seconds or more, so that a slow sign-in doesn't use up the session.
func SessionsLast(d time.Duration) Need {
	return func(c *combination) { c.sessions = d }
}

// MaxConnections limits each replica to n connections to a SQL database. It has
// no effect on MongoDB.
func MaxConnections(n int) Need {
	return func(c *combination) { c.connections = n }
}

// Run runs a scenario once for each combination of components that the flags
// name, each as a subtest with a system of its own. A combination that needs
// Docker is skipped under go test -short.
func Run(t *testing.T, scenario func(l *Lab), needs ...Need) {
	t.Helper()
	if len(chosen) == 0 {
		t.Fatal("lab: no components were chosen: call lab.Main from TestMain")
	}
	for _, components := range meeting(needs, chosen) {
		t.Run(components.name(), func(t *testing.T) {
			l := &Lab{TB: t, t: t, running: newRunning()}
			l.start(components)
			scenario(l)
			l.finish()
		})
	}
}

// meeting returns the combinations in all, changed to meet needs and without the
// duplicates that this causes.
func meeting(needs []Need, all []combination) []combination {
	var found []combination
	seen := map[string]bool{}
	for _, c := range all {
		for _, need := range needs {
			need(&c)
		}
		if !seen[c.name()] {
			seen[c.name()] = true
			found = append(found, c)
		}
	}
	return found
}

// Part runs a part of the scenario as a subtest on the same system, so that a
// part that fails doesn't end the others.
func (l *Lab) Part(name string, part func(l *Lab)) {
	l.Helper()
	if l.bubble {
		l.Fatal("lab: a Bubble has no Part")
	}
	l.t.Run(name, func(t *testing.T) { part(&Lab{TB: t, t: t, running: l.running, only: l.only}) })
}

// On returns the lab with one replica: the requests of its new clients, and its
// operations, go to replica n. The first replica is 1.
func (l *Lab) On(n int) *Lab {
	l.Helper()
	one := *l
	one.only = l.replica(n)
	return &one
}

// Replicas returns how many replicas run.
func (l *Lab) Replicas() int { return len(l.replicas) }

// replica returns replica n, counted from 1.
func (l *Lab) replica(n int) *Replica {
	l.Helper()
	if n < 1 || n > len(l.replicas) {
		l.Fatalf("lab: there is no replica %d: pass NeedsReplicas(%d) to Run", n, n)
	}
	return l.replicas[n-1]
}

// next returns the replica that takes the next request or operation.
func (l *Lab) next(only *Replica) *Replica {
	if only != nil {
		return only
	}
	return l.replicas[int(l.turn.Add(1))%len(l.replicas)]
}

// start starts the components, with each replica in a process of its own. The
// end of the test stops them, in the reverse order, whether or not finish ran.
func (l *Lab) start(components combination) {
	l.Helper()
	l.startOutside()
	var redis string
	if components.kv == kvRedis {
		if testing.Short() {
			l.Skip("starts a Redis container")
		}
		_, address, stop := testutils.StartRedis(l.TB, context.Background())
		l.Cleanup(stop)
		server, err := url.Parse(address)
		if err != nil {
			l.Fatal(err)
		}
		l.redis = testutils.NewProxy(l.TB, server.Host)
		server.Host = l.redis.Address()
		redis = server.String()
	}
	dsn := startDatabase(l.TB, components.database)
	if err := createTables(l.Context(), components.database, dsn); err != nil {
		l.Fatalf("create the tables: %v", err)
	}
	dsn, proxy, err := components.database.BehindProxy(l.TB, dsn)
	if err != nil {
		l.Fatal(err)
	}
	l.database, l.name, l.sql = proxy, components.database.Name, components.database.IsSQL()
	cfg := newConfig(components, dsn)
	cfg.Outside, cfg.Redis = l.serve(l.outside), redis
	for n := range components.replicas {
		replica, err := startReplica(l.TB, fmt.Sprintf("replica %d", n+1), cfg)
		if err != nil {
			l.Fatal(err)
		}
		l.add(replica)
	}
}

// startOutside creates the fakes of the services around Behemoth.
func (l *Lab) startOutside() {
	l.Helper()
	outside, err := newOutside()
	if err != nil {
		l.Fatal(err)
	}
	l.outside = outside
}

// startDatabase starts a database server, and returns the connection string of
// an empty database.
func startDatabase(t testing.TB, database testutils.Database) (dsn string) {
	t.Helper()
	dsn = database.Start(t)
	if strings.HasSuffix(database.Name, "/sqlite") {
		// Plugins read before they write in one transaction. SQLite refuses
		// that while another connection writes, unless the transaction takes
		// the write lock at its start. docs/api/username.md asks for this.
		dsn += "&_txlock=immediate"
	}
	if database.Name == "mongo" {
		// By default, every request waits 30 seconds while the server is gone.
		dsn += "?serverSelectionTimeoutMS=2000"
	}
	return dsn
}

// newConfig returns the settings of a replica on components.
func newConfig(components combination, dsn string) systemConfig {
	return systemConfig{
		Database: components.database.Name, DSN: dsn, Router: components.router.name,
		Secrets: map[int]string{1: masterSecret()}, Current: 1, SessionLife: components.sessions, Connections: components.connections,
	}
}

// add adds a replica that runs. The end of the test ends it.
func (l *Lab) add(replica *Replica) {
	l.Cleanup(func() {
		replica.kill()
		if l.Failed() {
			l.Logf("the end of the log of %s:\n%s", replica.name, replica.tail())
		}
	})
	l.replicas = append(l.replicas, replica)
}

// finish ends a scenario that has run to its end: it checks the invariants,
// and stops the replicas.
func (l *Lab) finish() {
	l.Helper()
	l.checkSystem()
	for _, replica := range l.replicas {
		if err := replica.stop(); err != nil {
			l.Error(err)
		}
	}
	l.checkLogs()
}

// serve serves handler on a free port until the test's end, and returns its
// address.
func (l *Lab) serve(handler http.Handler) string {
	l.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		l.Fatal(err)
	}
	server := serverOf(handler)
	go func() { _ = server.Serve(listener) }()
	l.Cleanup(func() { _ = server.Close() })
	return listener.Addr().String()
}

// createTables creates every table of the plugins, as an application's first
// migration does.
func createTables(ctx context.Context, database testutils.Database, dsn string) error {
	app, err := engine.Prepare(newPlugins(false).list, engine.PrepareConfig{})
	if err != nil {
		return err
	}
	opened, err := database.Open(dsn, app.Resolver)
	if err != nil {
		return err
	}
	defer opened.Close()
	return opened.CreateTables(ctx, app.Schemas.All())
}

// masterSecret returns a new master secret.
func masterSecret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails
	return hex.EncodeToString(b)
}
