package lab

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/core/hooks"
)

// started starts the components that the flags name with two replicas and no
// gateway, which would hide which replica answers.
func started(t *testing.T) *Lab {
	t.Helper()
	// 	// l := &Lab{TB: t, t: t, running: newRunning()}
	l := newLab(t)
	components := chosen.combinations[0]
	components.replicas, components.gateway = 2, gatewayNone
	l.start(components)
	return l
}

func (l *Lab) stopAll(t *testing.T) {
	t.Helper()
	for _, replica := range l.replicas {
		require.NoError(t, replica.stop())
	}
}

// A replica that was killed gets no requests until Restart, and one that restarts
// is another program with the same name.
func TestKillAndRestart(t *testing.T) {
	l := started(t)
	c, u := l.SignedIn()
	first := l.replicas[0].now.Load()
	l.Restart(1)
	assert.NotSame(t, first, l.replicas[0].now.Load())
	c.Copy().On(1).MustBe(u)
	assert.False(t, l.faulted(), "a restart breaks nothing")

	l.Kill(1)
	assert.True(t, l.broken())
	for range 4 {
		c.MustBe(u)
	}
	assert.Contains(t, ends(t, l, func() { l.Kill(1) }), "replica 1 was killed already")
	assert.Contains(t, ends(t, l, func() { l.Freeze(1) }), "replica 1 was killed, and can't be frozen")
	l.TB = t
	l.Restore()
	assert.Len(t, l.living(), 1, "Restore doesn't start it")
	l.Restart(1)
	c.Copy().On(1).MustBe(u)
	l.stopAll(t)
}

// A replica keeps its settings when it starts again, such as sending no events.
func TestRestartKeepsTheSettings(t *testing.T) {
	// l := &Lab{TB: t, t: t, running: newRunning()}
	l := newLab(t)
	components := chosen.combinations[0]
	components.gateway = gatewayNone
	WithoutEvents(&components)
	l.start(components)
	l.Restart(1)
	u := l.On(1).SignUp()
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond) // an event arrives much sooner
	defer cancel()
	events, _ := l.outside.receiver.await(ctx, hooks.HookUserCreated, u.ID, 1)
	assert.Empty(t, events)
	l.stopAll(t)
}

// A replica that starts during a fault of the database has it too.
func TestRestartDuringAFault(t *testing.T) {
	l := started(t)
	if !l.sql {
		t.Skip("MongoDB has no fault in the replica")
	}
	c, _ := l.SignedIn()
	l.Kill(1)
	l.Database().Break("sessions", 0)
	l.Restart(1)
	assert.True(t, c.Copy().On(1).SignOut().Unknown())
	l.Restore()
	l.stopAll(t)
}

// A frozen replica answers once Restore lets it go on.
func TestFreeze(t *testing.T) {
	l := started(t)
	c, u := l.SignedIn()
	waits := c.Copy().On(2)
	l.Freeze(2)
	answered := make(chan time.Time, 1)
	go func() {
		waits.MustBe(u)
		answered <- time.Now()
	}()
	c.On(1).MustBe(u)
	time.Sleep(50 * time.Millisecond)
	refused := *l // ends changes who hears of a failure, and the request above still runs
	if l.sql {
		assert.Contains(t, ends(t, &refused, func() { refused.Database().Break("users", 0) }), "replica 2 is frozen: cause a fault of the database before Freeze")
	}
	assert.Contains(t, ends(t, &refused, func() { refused.Restart(2) }), "replica 2 is frozen: call Restore before Restart")
	thawed := time.Now()
	l.Restore()
	assert.True(t, (<-answered).After(thawed))

	l.Freeze(2)
	l.Kill(2) // also ends a frozen one
	l.Restart(2)
	l.Restore()
	l.stopAll(t)
}

// What a program wrote before it was killed, such as a panic or a data race, is
// reported.
func TestKillReportsWhatWasWritten(t *testing.T) {
	heard := &complaints{TB: t}
	l := &Lab{TB: heard, running: newRunning()}
	l.kill(newReplica("replica 1", &logLines{}, &program{kill: func() {}, printed: func() string { return "DATA RACE" }}))
	assert.Equal(t, []string{"replica 1 was killed, and had written:\nDATA RACE"}, heard.found)
}
