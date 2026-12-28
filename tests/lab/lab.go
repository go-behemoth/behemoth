// Package lab runs Behemoth as a system, for tests that send it traffic. A
// scenario is a test that calls Run. The components it runs on are chosen by
// the flags of the test:
//
//	go test ./lab -run Flows -db bun/sqlserver -router gin -kv redis
//	go test ./lab -db sql/postgres -replicas 2 -in container -gateway nginx
//	go test ./lab -db all -timeout 60m
//
// For each run of a scenario, the lab starts:
//
//   - the database, and a Redis when -kv asks for one
//   - the replicas: processes with Behemoth and every plugin, which share the
//     storages. -replicas says how many. With -in container, each one runs in a
//     container with a memory limit
//   - the gateway of -gateway in front of them, in a container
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
// a scenario needs no preparation. The storages of a Bubble have no faults.
//
// MailReceiver, SMSReceiver, CalloutReceiver, EventReceiver, and Provider do the
// same to the fakes, in a Bubble too.
//
// On sends a client's requests, or an operation, to one of several replicas, and
// Load sends many requests at once. Kill, Freeze, and Restart act on one replica.
// KillUnanswered ends one that has handled requests, before it answers them.
//
// A run that fails prints the command that repeats it. go test -artifacts also
// keeps the logs of the replicas and the gateway, and a timeline of the requests
// and the faults.
//
// Keep starts a system and leaves it running, to try things by hand.
//
// Secrets rotates the master secret. With StartsEmpty, a scenario also runs the
// migrations: Migrate, StartMigration, PauseMigration, and KillMigration.
//
// With -target, the lab starts nothing, and sends the scenarios to a deployment.
// What needs more than HTTP requests is skipped there.
//
// docs/internal/plans/scenario_tests.md has the plan.
package lab

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/tests/testutils"
)

// chosen holds what the flags say. Main sets it before any test runs, and
// nothing changes it afterwards. It is a variable of the package because a test
// can't be given what TestMain read from the flags.
var chosen choices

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
	if chosen, err = options.choices(); err != nil {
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

	failover bool   // see Failover
	coverDir string // coverage directory
}

// newLab returns a root Lab for t. Whatever starts replicas goes through it.
func newLab(t *testing.T) *Lab {
	t.Helper()
	l := &Lab{
		TB: t, t: t,
		running: newRunning(),
	}
	// First, so that it is deleted after every replica has stopped.
	l.coverDir = t.TempDir()
	return l
}

// running is what the parts of one run share.
type running struct {
	replicas   []*Replica
	migrates   bool // whether the tables come from migrations; see StartsEmpty
	migrations []*Migration
	gateway    *runningGateway           // in front of the replicas, or nil without one
	target     *deployment               // in place of all the components, or nil; see -target
	outside    *outsideServices          // nil with a target
	clients    atomic.Int64              // counts the clients, each of which gets an address
	addressOf  func(n int64) string      // returns the address of client n
	limited    atomic.Bool               // whether a rate limit refused a request
	checking   atomic.Bool               // whether the scenario has ended, and the checks run
	part       atomic.Pointer[testing.T] // the innermost Part that runs, or nil
	turn       atomic.Int64              // counts the requests, which the replicas take in turn
	record     *record
	timeline   timeline

	randomMu sync.Mutex
	random   *mathrand.Rand // for the choices that a scenario leaves open
	mayBusy  bool           // whether server_busy is an answer to expect; see DefaultHashCost
	host     string         // the address where the replicas reach the lab

	bubble        bool          // whether the clock is fake
	events        bool          // whether the webhooks plugin sends events
	eventLimit    time.Duration // how long to wait for an event of the webhooks plugin
	recoveryLimit time.Duration // how long the system may take to work again after a fault

	database *testutils.Proxy // in front of the database, or nil for SQLite
	redis    *testutils.Proxy // in front of Redis, or nil without one
	name     string           // the name of the database in testutils.Databases
	sql      bool             // whether the replicas' driver can cause faults
	dsn      string           // the connection string of the replicas

	redisServer string // the address of Redis itself
	place       place  // where the replicas are
	cfg         systemConfig
	secrets     *secretKeeper // the master secrets, or nil when they never change

	faultMu sync.Mutex
	windows []window // when something was broken; the last one has no end until Restore
	kills   []window // when the lab killed a replica, which takes a moment for a container
	altered []window // when a migration could make a request lose a deadlock; see mayLoseDeadlock

	driverFault fault // the one that the replicas' drivers cause now
}

// newRunning returns a run that has started nothing. Each one starts its random
// choices from the seed, so that a scenario that runs alone makes the same ones.
func newRunning() *running {
	return &running{
		record: newRecord(), addressOf: clientAddress, eventLimit: answerLimit, recoveryLimit: 10 * time.Second, host: "127.0.0.1",
		random: mathrand.New(mathrand.NewPCG(chosen.seed, 0)),
	}
}

// choose returns a random number below n.
func (r *running) choose(n int) int {
	r.randomMu.Lock()
	defer r.randomMu.Unlock()
	return r.random.IntN(n)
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

// CallsLast ends a call to an OAuth provider after d, and also the post of a
// message. The default is 10 seconds. Webhooks have limits of their own.
func CallsLast(d time.Duration) Need {
	return func(c *combination) { c.calls = d }
}

// NeedsMemoryLimit makes each replica run in a container with a memory limit, in
// MiB. The container has every processor of the machine. With fewer, Behemoth
// would run fewer things at once, and need less memory. The race detector needs
// several times the memory, so go test -race skips the scenario.
func NeedsMemoryLimit(memory int) Need {
	return func(c *combination) { c.in, c.limits = inContainer, limits{memory: memory} }
}

// DefaultHashCost makes password hashing cost what it does by default: 64 MiB of
// memory, and about a tenth of a second. A replica runs only a few hashes at
// once, so more sign-ins than that have to wait. Behemoth then answers some with
// 503 and server_busy, and that doesn't fail the test.
func DefaultHashCost(c *combination) { c.hashCost = true }

// WithoutEvents makes the webhooks plugin send no events, and the lab expect
// none. Use it in a scenario that kills replicas and doesn't test the events: a
// replica that dies while it sends an event keeps its claim on it, and the event
// arrives up to a minute later.
func WithoutEvents(c *combination) { c.noEvents = true }

// Run runs a scenario once for each combination of components that the flags
// name, each as a subtest with a system of its own. A combination that needs
// Docker is skipped under go test -short.
//
// With -target, it runs the scenario once, on that deployment. A scenario that
// needs more than HTTP requests is skipped there, or the part of it that does.
func Run(t *testing.T, scenario func(l *Lab), needs ...Need) {
	t.Helper()
	if len(chosen.combinations) == 0 {
		t.Fatal("lab: no components were chosen: call lab.Main from TestMain")
	}
	if chosen.target != nil {
		t.Run("target", func(t *testing.T) { runOn(t, chosen.target, scenario, needs) })
		return
	}
	for _, components := range meeting(needs, chosen.combinations) {
		t.Run(components.name(), func(t *testing.T) {
			// 	// l := &Lab{TB: t, t: t, running: newRunning()}
			l := newLab(t)
			l.Cleanup(func() { l.explain(components, chosen.seed) })
			l.coverDir = t.TempDir()
			l.start(components)
			scenario(l)
			l.finish()
		})
	}
}

// MostlyWaits runs a test next to the others that call it, after the rest. Call it
// first in a test that spends its time waiting for a timeout, an expiry, or a
// retry, or in a Bubble that takes seconds: its clock stands still while the other
// tests keep the computer busy. The test runs alone when the flags name a database with a server, or
// replicas in containers, because several of them at once need too much memory.
func MostlyWaits(t *testing.T) {
	t.Helper()
	if chosen.target != nil {
		return
	}
	for _, c := range chosen.combinations {
		if c.in == inContainer || !strings.HasSuffix(c.database.Name, "/sqlite") {
			return
		}
	}
	t.Parallel()
}

// TakesMinutes skips a test unless the flags name a database with a server, or
// replicas in containers, as the nightly run does. Call it first in a test that
// takes a minute or more. Pull requests run the default components, and have to
// stay fast.
func TakesMinutes(t *testing.T) {
	t.Helper()
	if chosen.target != nil {
		return
	}
	for _, c := range chosen.combinations {
		if c.in == inContainer || !strings.HasSuffix(c.database.Name, "/sqlite") {
			return
		}
	}
	t.Skip("lab: takes minutes: choose a database with a server, or -in container")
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
	l.timeline.note("the part %q starts", name)
	l.t.Run(name, func(t *testing.T) {
		one := *l
		one.TB, one.t = t, t
		before := l.part.Swap(t)
		defer l.part.Store(before)
		part(&one)
	})
}

// On returns the lab with one replica: the requests of its new clients, and its
// operations, go to replica n. The first replica is 1.
func (l *Lab) On(n int) *Lab {
	l.Helper()
	return l.at(l.replica(n))
}

// at is On for a replica instead of its number.
func (l *Lab) at(replica *Replica) *Lab {
	one := *l
	one.only, one.failover = replica, false
	return &one
}

// Replicas returns how many replicas run.
func (l *Lab) Replicas() int {
	l.Helper()
	l.needsOwn("replicas that it can choose from")
	return len(l.replicas)
}

// replica returns replica n, counted from 1.
func (l *Lab) replica(n int) *Replica {
	l.Helper()
	l.needsOwn("replicas that it can choose from")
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
	living := l.living()
	if len(living) == 0 {
		living = l.replicas // which say how they ended
	}
	if living[0].now.Load() == nil {
		l.Fatal("lab: no replica runs yet: call Restart first")
	}
	return living[int(l.turn.Add(1))%len(living)]
}

// start starts the components, with each replica in a process or a container of
// its own. The end of the test stops them, in the reverse order, whether or not
// finish ran.
func (l *Lab) start(components combination) {
	l.Helper()
	if components.in == inContainer {
		if testing.Short() {
			l.Skip("starts a container for each replica")
		}
		if runtime.GOOS != "linux" {
			l.Skip("lab: a replica in a container needs Linux")
		}
		if raceDetector() && components.limits.memory < defaultLimits().memory {
			l.Skip("lab: the race detector needs more memory than this scenario allows")
		}
	}
	if components.gateway != gatewayNone && testing.Short() {
		l.Skip("starts a container for the gateway")
	}
	l.startOutside()
	l.mayBusy, l.events = components.hashCost, !components.noEvents
	dsn := startDatabase(l.TB, components.database)
	at, err := newPlace(l.TB, components, dsn)
	if err != nil {
		l.Fatal(err)
	}
	l.place, l.host = at, at.host()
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
		l.redis, l.redisServer = testutils.NewProxyOn(l.TB, l.host, server.Host), server.Host
		server.Host = l.redis.Address()
		redis = server.String()
	}
	if l.migrates = components.empty; l.migrates {
		if !components.database.IsSQL() {
			l.Skip("lab: MongoDB has no migrations")
		}
	} else if err := createTables(l.Context(), components.database, dsn); err != nil {
		l.Fatalf("create the tables: %v", err)
	}
	dsn, proxy, err := components.database.BehindProxy(l.TB, l.host, dsn)
	if err != nil {
		l.Fatal(err)
	}
	l.database, l.name, l.sql, l.dsn = proxy, components.database.Name, components.database.IsSQL(), dsn
	cfg := newConfig(components, dsn)
	if components.rotates {
		l.startSecrets(components, &cfg)
	}
	cfg.Outside, cfg.Redis, cfg.Proxies = l.serve(l.outside), redis, l.host+"/32"
	if components.gateway != gatewayNone {
		cfg.Proxies = at.subnet // the gateway gets its address when it starts, after the replicas
	}
	cfg.NoEvents, cfg.Older = components.noEvents, components.empty
	l.cfg = cfg
	for n := range components.replicas {
		name := fmt.Sprintf("replica %d", n+1)
		if components.empty {
			l.add(newReplica(name, &logLines{}, nil))
			continue
		}
		replica, err := startReplica(l.TB, l.coverDir, name, l.settingsOf(n+1), l.place, l.timeline.note)
		if err != nil {
			l.Fatal(err)
		}
		l.add(replica)
	}
	if g, ok := gatewayNamed(components.gateway); ok {
		var addresses []string
		for n, replica := range l.replicas {
			addresses, replica.lane = append(addresses, replica.now.Load().address), n+1
		}
		if l.gateway, err = startGateway(l.TB, g, at, addresses); err != nil {
			l.Fatal(err)
		}
		l.timeline.note("%s answers", g.name)
	}
}

// startSecrets moves the first master secret from cfg to where the replicas read
// it. Call it before the fake services get requests.
func (l *Lab) startSecrets(components combination, cfg *systemConfig) {
	l.Helper()
	if components.secrets == secretsFiles {
		l.place.secrets = l.TempDir()
	}
	var err error
	first := masterSecrets{Secrets: cfg.Secrets, Current: cfg.Current}
	if l.secrets, err = newSecretKeeper(first, components.replicas, l.place.secrets); err != nil {
		l.Fatal(err)
	}
	l.outside.secrets = l.secrets
	cfg.Secrets, cfg.Current = nil, 0
}

// settingsOf returns the settings of replica n.
func (l *Lab) settingsOf(n int) systemConfig {
	cfg := l.cfg
	if l.secrets != nil {
		cfg.Source = l.secrets.at(n)
	}
	return cfg
}

// startOutside creates the fakes of the services around Behemoth.
func (l *Lab) startOutside() {
	l.Helper()
	outside, err := newOutside()
	if err != nil {
		l.Fatal(err)
	}
	l.outside = outside
	// A scenario that ended early may leave requests waiting for a service.
	l.Cleanup(func() { outside.restore() })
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
		Secrets: map[int]string{1: masterSecret()}, Current: 1, Proxies: "127.0.0.1/32",
		SessionLife: components.sessions, Connections: components.connections, HashCost: components.hashCost,
		CallLimit: components.calls,
	}
}

// add adds a replica that runs. The end of the test ends it.
func (l *Lab) add(replica *Replica) {
	l.Cleanup(func() {
		replica.kill()
		if l.Failed() {
			l.Logf("%s %s. The end of its log:\n%s", replica.name, replica.exited(), replica.lines.tail())
		}
	})
	l.replicas = append(l.replicas, replica)
}

// finish ends a scenario that has run to its end: it checks the invariants,
// and stops the replicas.
func (l *Lab) finish() {
	l.Helper()
	l.checkSystem()
	for _, replica := range l.living() {
		if err := replica.stop(); err != nil {
			l.Error(err)
		}
	}
	l.checkLogs()
}

// serve serves handler on a free port, where the replicas reach it, until the
// test's end. It returns the address.
func (l *Lab) serve(handler http.Handler) string {
	l.Helper()
	listener, err := net.Listen("tcp", net.JoinHostPort(l.host, "0"))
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
