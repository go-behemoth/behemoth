package lab

import (
	"time"
)

// gatewayNotices is how long a gateway may take to see that a replica has gone or
// is back. All three look at least once a second.
const gatewayNotices = 1500 * time.Millisecond

// lastRequests is how long a replica without a gateway goes on after the lab has
// stopped sending it requests. The last ones have reached it by then.
const lastRequests = 100 * time.Millisecond

// Kill ends replica n without asking it, as when its machine fails. A change that
// it was making is lost, or is saved without an answer. The messages in its queue
// are lost. The first replica is 1.
//
// The other replicas take the requests from then on. Restore ends the time in
// which requests may fail, and Restart starts the replica again.
func (l *Lab) Kill(n int) {
	l.Helper()
	replica := l.runningOf(n)
	if replica.away.Load() {
		l.Fatalf("lab: %s was killed already", replica.name)
	}
	l.breaks(replica.name + " is killed")
	l.kill(replica)
}

// Freeze stops replica n where it is until Restore, as a virtual machine that is
// being moved does. Its connections stay open, and its requests wait. It then goes
// on without knowing that time has passed.
func (l *Lab) Freeze(n int) {
	l.Helper()
	replica := l.runningOf(n)
	if replica.away.Load() {
		l.Fatalf("lab: %s was killed, and can't be frozen", replica.name)
	}
	l.breaks(replica.name + " is frozen")
	if err := replica.now.Load().pause(); err != nil {
		l.Fatal(err)
	}
	replica.frozen.Store(true)
}

// thaw ends Freeze.
func (r *Replica) thaw() error {
	if !r.frozen.Swap(false) {
		return nil
	}
	return r.now.Load().resume()
}

// Restart stops replica n and starts it again, as a new release does with one
// replica after the other. After Kill or KillUnanswered, it starts the replica
// again.
//
// It breaks nothing, so every request still has to get its answer. The replica
// gets no new requests first, and finishes those that it has. The other replicas
// take the requests meanwhile. With one replica, nothing does.
func (l *Lab) Restart(n int) {
	l.Helper()
	if err := l.restart(n); err != nil {
		l.Fatal(err)
	}
}

// RestartFails is Restart for a replica that can't start, such as while the secret
// manager is gone. It returns the reason, and ends the test when the replica starts.
// The replica stays away until Restart.
func (l *Lab) RestartFails(n int) error {
	l.Helper()
	err := l.restart(n)
	if err == nil {
		l.Fatalf("replica %d started, and should not have", n)
	}
	return err
}

func (l *Lab) restart(n int) error {
	l.Helper()
	replica := l.programOf(n)
	if replica.frozen.Load() {
		l.Fatalf("lab: %s is frozen: call Restore before Restart", replica.name)
	}
	cfg, wait := l.settingsOf(n), lastRequests
	if l.gateway != nil {
		// The gateway knows the replica by its address.
		cfg.Listen, wait = replica.now.Load().address, gatewayNotices // StartsEmpty has no gateway
	}
	if !replica.away.Swap(true) {
		if l.gateway != nil {
			if _, err := replica.call(l.Context(), controlLeave, controlRequest{}); err != nil {
				l.Fatal(err)
			}
		}
		time.Sleep(wait)
		start := time.Now()
		if err := replica.stop(); err != nil {
			l.Error(err)
		}
		l.timeline.note("%s stopped within %s", replica.name, time.Since(start).Round(time.Millisecond))
	}
	p, err := startProgram(l.TB, l.coverDir, replica.name, cfg, l.place, replica.lines, l.timeline.note)
	if err != nil {
		return err
	}
	replica.now.Store(p)
	if l.sql && l.broken() {
		if _, err := replica.call(l.Context(), controlFault, controlRequest{Fault: &l.driverFault}); err != nil {
			l.Fatal(err)
		}
	}
	if l.gateway != nil {
		time.Sleep(wait)
	}
	replica.away.Store(false)
	return nil
}

// programOf returns replica n, whose program the lab is about to kill, freeze, or
// restart. In a Bubble, the program is the test itself, so it ends the test.
func (l *Lab) programOf(n int) *Replica {
	l.Helper()
	if l.bubble {
		l.Fatal("lab: a Bubble can't kill, freeze, or restart its replica")
	}
	return l.replica(n)
}

// runningOf is programOf for a replica that has to run already, or to have run.
func (l *Lab) runningOf(n int) *Replica {
	l.Helper()
	replica := l.programOf(n)
	if replica.now.Load() == nil {
		l.Fatalf("lab: %s doesn't run yet: call Restart first", replica.name)
	}
	return replica
}
