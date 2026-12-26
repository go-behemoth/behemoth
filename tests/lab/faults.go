package lab

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/tests/testutils"
)

// claimLimit is how much longer an event may take after a fault. When the
// webhooks plugin claims an event and the reply is lost, nothing sends the event
// until the claim ends, a minute later.
const claimLimit = 70 * time.Second

// window is a time in which something was broken. Requests and log lines from
// that time may report a failure.
type window struct{ from, to time.Time }

// overlaps reports whether w has a time between from and to. A window without an
// end lasts until now.
func (w window) overlaps(from, to time.Time) bool {
	return !to.Before(w.from) && (w.to.IsZero() || !from.After(w.to))
}

// fault is a fault for the database driver inside a replica. The lab sends it to
// the replica as JSON, and it replaces the one before it.
type fault struct {
	Delay      time.Duration `json:",omitempty"`
	Hang       bool          `json:",omitempty"`
	Refuse     bool          `json:",omitempty"`
	Table      string        `json:",omitempty"`
	After      int           `json:",omitempty"`
	LoseCommit int           `json:",omitempty"` // the number of the commit, counted from 1
	FailCommit int           `json:",omitempty"` // counted as LoseCommit is
}

// set makes faults cause f, and nothing else.
func (f fault) set(faults *testutils.SQLFaults) {
	faults.Restore()
	switch {
	case f.Delay > 0:
		faults.Delay(f.Delay)
	case f.Hang:
		faults.Hang()
	case f.Refuse:
		faults.Refuse()
	}
	faults.Break(f.Table, f.After)
	switch {
	case f.LoseCommit > 0:
		faults.LoseCommit(f.LoseCommit - 1)
	case f.FailCommit > 0:
		faults.FailCommit(f.FailCommit - 1)
	}
}

// Database makes the database fail. Each method replaces the fault before it,
// and Lab.Restore ends it.
//
// A proxy in front of the server causes the faults of the network. SQLite has no
// server, so the driver in the replica causes them there. The driver also causes
// Break, LoseCommit, and FailCommit, for every SQL database. A method that the
// chosen database doesn't support skips the test.
type Database struct{ l *Lab }

// Database returns the database, to make it fail.
func (l *Lab) Database() Database { return Database{l} }

// Product returns which database it is, whatever the adapter: sqlite, postgres,
// mysql, sqlserver, or mongo. It is for a KnownIssue that only one of them has.
func (d Database) Product() string {
	_, product, found := strings.Cut(d.l.name, "/")
	if !found {
		return d.l.name
	}
	return product
}

// Delay makes every reply of the database wait for d.
func (d Database) Delay(delay time.Duration) {
	d.l.Helper()
	d.network("answers "+delay.String()+" late", func(p *testutils.Proxy) { p.Delay(delay) }, fault{Delay: delay})
}

// Hang stops the database from answering until Restore. It keeps its connections
// and accepts new ones, and afterwards goes on where it stopped.
func (d Database) Hang() {
	d.l.Helper()
	d.network("hangs", (*testutils.Proxy).Hang, fault{Hang: true})
}

// Refuse makes the database unreachable: it closes its connections and refuses
// new ones.
func (d Database) Refuse() {
	d.l.Helper()
	d.network("is unreachable", (*testutils.Proxy).Refuse, fault{Refuse: true})
}

// Cut ends one connection in the middle of a reply, after n more bytes of
// replies. SQLite has no connection to cut.
func (d Database) Cut(n int) {
	d.l.Helper()
	if !d.l.bubble && d.l.database == nil {
		d.l.Skip("lab: SQLite has no connection to cut")
	}
	d.network(fmt.Sprintf("loses a connection after %d bytes", n), func(p *testutils.Proxy) { p.Cut(n) }, fault{})
}

// Break makes each query that names table fail after it has returned the given
// number of rows.
func (d Database) Break(table string, after int) {
	d.l.Helper()
	d.driver(fmt.Sprintf("fails after %d rows of %s", after, table), fault{Table: table, After: after})
}

// LoseCommit makes one commit succeed in the database and return an error to the
// replica, as when the connection ends before the reply. after is the number of
// commits that work before it.
func (d Database) LoseCommit(after int) {
	d.l.Helper()
	d.driver(fmt.Sprintf("loses the reply to commit %d", after+1), fault{LoseCommit: after + 1})
}

// FailCommit makes one commit fail in both: the connection ends before it, and
// the database rolls back. after counts as it does for LoseCommit.
func (d Database) FailCommit(after int) {
	d.l.Helper()
	d.driver(fmt.Sprintf("fails commit %d", after+1), fault{FailCommit: after + 1})
}

// Tables returns the names of Behemoth's tables in the database, for Break.
func (l *Lab) Tables() []string {
	l.Helper()
	app, err := engine.Prepare(newPlugins(false).list, engine.PrepareConfig{})
	if err != nil {
		l.Fatal(err)
	}
	var names []string
	for _, table := range app.Schemas.All() {
		names = append(names, app.Resolver.Resolve(table.Name))
	}
	return names
}

// network causes a fault of the network: in the proxy, or in the driver for a
// database without one. what describes it in the timeline, such as "hangs".
func (d Database) network(what string, inProxy func(*testutils.Proxy), inDriver fault) {
	d.l.Helper()
	d.l.needsStorageFaults()
	if d.l.database == nil {
		d.driver(what, inDriver)
		return
	}
	d.l.breaks("the database " + what)
	if d.l.sql {
		d.l.setDriverFault(fault{})
	}
	inProxy(d.l.database)
}

func (d Database) driver(what string, f fault) {
	d.l.Helper()
	d.l.needsStorageFaults()
	d.l.breaks("the database " + what)
	if !d.l.sql {
		d.l.Skip("lab: MongoDB has no database/sql driver, which causes this fault")
	}
	if d.l.database != nil {
		d.l.database.Restore()
	}
	d.l.setDriverFault(f)
}

func (l *Lab) setDriverFault(f fault) {
	l.Helper()
	l.driverFault = f
	for _, replica := range l.living() {
		if replica.frozen.Load() {
			l.Fatalf("lab: %s is frozen: cause a fault of the database before Freeze", replica.name)
		}
		if _, err := replica.call(l.Context(), controlFault, controlRequest{Fault: &f}); err != nil {
			l.Fatalf("set a fault in %s: %v", replica.name, err)
		}
	}
}

// Redis makes Redis fail. Its methods work as those of Database do. A scenario
// that uses it passes NeedsRedis to Run.
type Redis struct{ l *Lab }

// Redis returns the Redis of this run, to make it fail.
func (l *Lab) Redis() Redis { return Redis{l} }

// Delay makes every reply of Redis wait for d.
func (r Redis) Delay(delay time.Duration) {
	r.l.Helper()
	r.proxy("answers " + delay.String() + " late").Delay(delay)
}

// Hang stops Redis from answering, until Restore.
func (r Redis) Hang() {
	r.l.Helper()
	r.proxy("hangs").Hang()
}

// Refuse makes Redis unreachable.
func (r Redis) Refuse() {
	r.l.Helper()
	r.proxy("is unreachable").Refuse()
}

// Flush removes everything that Redis holds, as a restart does when Redis keeps no
// copy on disk. No request fails because of it, so nothing has to be restored.
func (r Redis) Flush() {
	r.l.Helper()
	r.l.needsStorageFaults()
	if r.l.redis == nil {
		r.l.Fatal("lab: there is no Redis: pass NeedsRedis to Run, or run with -kv redis")
	}
	client := goredis.NewClient(&goredis.Options{Addr: r.l.redisServer})
	defer client.Close()
	r.l.timeline.note("Redis loses everything it holds")
	if err := client.FlushAll(r.l.Context()).Err(); err != nil {
		r.l.Fatal(err)
	}
}

// proxy returns the proxy, for a method that causes a fault with it. what
// describes the fault in the timeline, such as "hangs".
func (r Redis) proxy(what string) *testutils.Proxy {
	r.l.Helper()
	r.l.needsStorageFaults()
	if r.l.redis == nil {
		r.l.Fatal("lab: there is no Redis: pass NeedsRedis to Run, or run with -kv redis")
	}
	r.l.breaks("Redis " + what)
	return r.l.redis
}

// needsStorageFaults ends the test in a Bubble, whose storages can't fail, and
// skips it on a deployment.
func (l *Lab) needsStorageFaults() {
	l.Helper()
	l.needsOwn("a storage that it can break")
	if l.bubble {
		l.Fatal("lab: the storages of a Bubble have no faults")
	}
}

// breaks records that something is broken from now on. what describes it in the
// timeline, such as "Redis hangs".
func (l *Lab) breaks(what string) {
	l.Helper()
	l.needsOwn("a part that it can break")
	l.timeline.note("%s", what)
	l.faultMu.Lock()
	defer l.faultMu.Unlock()
	if n := len(l.windows); n == 0 || !l.windows[n-1].to.IsZero() {
		l.windows = append(l.windows, window{from: time.Now()})
	}
}

// broken reports whether something is broken now.
func (l *Lab) broken() bool {
	l.faultMu.Lock()
	defer l.faultMu.Unlock()
	n := len(l.windows)
	return n > 0 && l.windows[n-1].to.IsZero()
}

// faulted reports whether something has been broken in this run.
func (l *Lab) faulted() bool {
	l.faultMu.Lock()
	defer l.faultMu.Unlock()
	return len(l.windows) > 0
}

// excused reports whether something was broken at some time between from and to.
func (l *Lab) excused(from, to time.Time) bool {
	l.faultMu.Lock()
	defer l.faultMu.Unlock()
	for _, w := range l.windows {
		if w.overlaps(from, to) {
			return true
		}
	}
	return false
}

// Restore ends every fault, and waits until each replica is ready and signs a
// user up. The test fails when that takes longer than 10 seconds. A replica that
// was killed stays away until Restart.
func (l *Lab) Restore() {
	l.Helper()
	if !l.broken() {
		return
	}
	for _, replica := range l.replicas {
		if err := replica.thaw(); err != nil {
			l.Fatal(err)
		}
	}
	for _, proxy := range []*testutils.Proxy{l.database, l.redis} {
		if proxy != nil {
			proxy.Restore()
		}
	}
	if l.sql {
		l.setDriverFault(fault{})
	}
	unmet := l.outside.restore()
	if l.secrets != nil {
		l.Secrets().CatchUp()
	}
	if _, byHand := l.TB.(attempt); !byHand && !l.Failed() {
		for _, what := range unmet {
			l.Errorf("%s, and no request met this fault", what)
		}
	}
	l.timeline.note("the faults end")
	start := time.Now()
	for _, replica := range l.living() {
		err := succeeds(start, l.recoveryLimit, func() error { return l.works(replica) })
		if err != nil {
			l.Fatalf("%s does not work %s after the last fault: %v", replica.name, l.recoveryLimit, err)
		}
	}
	if l.secrets != nil {
		l.Secrets().Await()
	}
	if l.gateway != nil && len(l.living()) < len(l.replicas) {
		if err := succeeds(start, l.recoveryLimit, func() error { return l.gatewayWorks() }); err != nil {
			l.Fatalf("%s still sends requests to a replica that is gone, %s after its end: %v", l.gateway.name, l.recoveryLimit, err)
		}
	}
	l.Logf("the system works again after %s", time.Since(start).Round(time.Millisecond))
	l.faultMu.Lock()
	defer l.faultMu.Unlock()
	l.windows[len(l.windows)-1].to = time.Now()
}

// succeeds repeats try until it returns nil. It returns an error once limit has
// passed since start, even if a slow try returned nil after that.
func succeeds(start time.Time, limit time.Duration, try func() error) error {
	for {
		err := try()
		took := time.Since(start).Round(time.Millisecond)
		switch {
		case took > limit && err == nil:
			return fmt.Errorf("it took %s", took)
		case took > limit:
			return err
		case err == nil:
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// works returns an error unless the replica is ready and signs a new user up.
func (l *Lab) works(replica *Replica) error {
	ctx, cancel := context.WithTimeout(l.Context(), l.recoveryLimit)
	defer cancel()
	if _, err := replica.call(ctx, controlReady, controlRequest{}); err != nil {
		return err
	}
	if a := l.at(replica).Client().SignUp(l.NewUser()); !a.Done() {
		return errors.New(a.String())
	}
	return nil
}

// gatewayWorks returns an error unless the gateway gets an answer to several
// requests in a row, in the lane of every replica and in that of Failover.
func (l *Lab) gatewayWorks() error {
	for range 4 * len(l.replicas) {
		for _, lane := range []int{0, l.gateway.failover} {
			if err := l.gateway.answers(l.Context(), lane); err != nil {
				return err
			}
		}
	}
	return nil
}
