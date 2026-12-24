package lab

import (
	"context"
	"errors"
	"time"

	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/tests/testutils"
)

// claimLimit is how much longer an event may take after a fault. When the
// webhooks plugin claims an event and doesn't learn of it, the event has to wait
// for the end of the claim, which is a minute.
const claimLimit = 70 * time.Second

// window is a time in which something was broken. A request or a log line from
// that time may report a failure.
type window struct{ from, to time.Time }

// fault is what the driver of a replica's database does wrong. It travels to
// the replica as JSON, and replaces the fault before it.
type fault struct {
	Delay      time.Duration `json:",omitempty"`
	Hang       bool          `json:",omitempty"`
	Refuse     bool          `json:",omitempty"`
	Table      string        `json:",omitempty"`
	After      int           `json:",omitempty"`
	LoseCommit int           `json:",omitempty"` // the number of the commit, from 1
	FailCommit int           `json:",omitempty"` // as LoseCommit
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
// The faults of the network happen in a proxy in front of the server. SQLite has
// none, so the driver in the replica causes them. Break, LoseCommit, and
// FailCommit happen in the driver for every SQL database. A method that the
// chosen database doesn't have skips the test.
type Database struct{ l *Lab }

// Database returns the database, to make it fail.
func (l *Lab) Database() Database { return Database{l} }

// Delay makes every reply of the database wait for d.
func (d Database) Delay(delay time.Duration) {
	d.l.Helper()
	d.network(func(p *testutils.Proxy) { p.Delay(delay) }, fault{Delay: delay})
}

// Hang stops the database from answering. It keeps its connections and takes
// new ones, and goes on where it was after Restore.
func (d Database) Hang() {
	d.l.Helper()
	d.network((*testutils.Proxy).Hang, fault{Hang: true})
}

// Refuse makes the database unreachable: it closes its connections, and takes
// no new ones.
func (d Database) Refuse() {
	d.l.Helper()
	d.network((*testutils.Proxy).Refuse, fault{Refuse: true})
}

// Cut ends one connection in the middle of a reply, after n more bytes of
// replies. SQLite has no connection to cut.
func (d Database) Cut(n int) {
	d.l.Helper()
	if !d.l.bubble && d.l.database == nil {
		d.l.Skip("lab: SQLite has no connection to cut")
	}
	d.network(func(p *testutils.Proxy) { p.Cut(n) }, fault{})
}

// Break makes each query that names table fail after it has returned the given
// number of rows.
func (d Database) Break(table string, after int) {
	d.l.Helper()
	d.driver(fault{Table: table, After: after})
}

// LoseCommit makes one commit succeed in the database and fail in the replica,
// as when the connection ends before the reply. It is the next one, after the
// given number of others.
func (d Database) LoseCommit(after int) {
	d.l.Helper()
	d.driver(fault{LoseCommit: after + 1})
}

// FailCommit makes one commit fail in both: the connection ends before it, and
// the database rolls back. after is as for LoseCommit.
func (d Database) FailCommit(after int) {
	d.l.Helper()
	d.driver(fault{FailCommit: after + 1})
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
// database without one.
func (d Database) network(inProxy func(*testutils.Proxy), inDriver fault) {
	d.l.Helper()
	if d.l.database == nil {
		d.driver(inDriver)
		return
	}
	d.l.breaks()
	if d.l.sql {
		d.l.setDriverFault(fault{})
	}
	inProxy(d.l.database)
}

func (d Database) driver(f fault) {
	d.l.Helper()
	d.l.breaks()
	if !d.l.sql {
		d.l.Skip("lab: MongoDB's driver has no place for this fault")
	}
	if d.l.database != nil {
		d.l.database.Restore()
	}
	d.l.setDriverFault(f)
}

func (l *Lab) setDriverFault(f fault) {
	l.Helper()
	for _, replica := range l.replicas {
		if _, err := replica.call(l.Context(), controlFault, controlRequest{Fault: &f}); err != nil {
			l.Fatalf("set a fault in %s: %v", replica.name, err)
		}
	}
}

// Redis makes Redis fail, as Database does the database. A scenario that uses it
// passes NeedsRedis to Run.
type Redis struct{ l *Lab }

// Redis returns the Redis, to make it fail.
func (l *Lab) Redis() Redis { return Redis{l} }

// Delay makes every reply of Redis wait for d.
func (r Redis) Delay(delay time.Duration) {
	r.l.Helper()
	r.proxy().Delay(delay)
}

// Hang stops Redis from answering, until Restore.
func (r Redis) Hang() {
	r.l.Helper()
	r.proxy().Hang()
}

// Refuse makes Redis unreachable.
func (r Redis) Refuse() {
	r.l.Helper()
	r.proxy().Refuse()
}

func (r Redis) proxy() *testutils.Proxy {
	r.l.Helper()
	if r.l.redis == nil {
		r.l.Fatal("lab: there is no Redis: pass NeedsRedis to Run")
	}
	r.l.breaks()
	return r.l.redis
}

// breaks records that something is broken from now on.
func (l *Lab) breaks() {
	l.Helper()
	if l.bubble {
		l.Fatal("lab: a Bubble has no faults")
	}
	l.faultMu.Lock()
	defer l.faultMu.Unlock()
	if n := len(l.windows); n == 0 || !l.windows[n-1].to.IsZero() {
		l.windows = append(l.windows, window{from: time.Now()})
	}
}

// broken reports whether a fault has been set and not ended.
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
		if !to.Before(w.from) && (w.to.IsZero() || !from.After(w.to)) {
			return true
		}
	}
	return false
}

// Restore ends every fault, and waits until the system works again. The test
// fails when that takes longer than 10 seconds.
func (l *Lab) Restore() {
	l.Helper()
	if !l.broken() {
		return
	}
	for _, proxy := range []*testutils.Proxy{l.database, l.redis} {
		if proxy != nil {
			proxy.Restore()
		}
	}
	if l.sql {
		l.setDriverFault(fault{})
	}
	start := time.Now()
	for _, replica := range l.replicas {
		for {
			err := l.works(replica)
			if err == nil {
				break
			}
			if time.Since(start) > l.recoveryLimit {
				l.Fatalf("%s does not work %s after the last fault: %v", replica.name, time.Since(start).Round(time.Millisecond), err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	l.Logf("the system works again after %s", time.Since(start).Round(time.Millisecond))
	l.faultMu.Lock()
	defer l.faultMu.Unlock()
	l.windows[len(l.windows)-1].to = time.Now()
}

// works returns an error unless a replica is ready and signs a new user up.
func (l *Lab) works(replica *Replica) error {
	ctx, cancel := context.WithTimeout(l.Context(), l.recoveryLimit)
	defer cancel()
	if _, err := replica.call(ctx, controlReady, controlRequest{}); err != nil {
		return err
	}
	c := l.Client()
	c.only = replica
	if a := c.SignUp(l.NewUser()); !a.Done() {
		return errors.New(a.String())
	}
	return nil
}
