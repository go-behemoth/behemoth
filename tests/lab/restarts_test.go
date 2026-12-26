package lab_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/tests/lab"
)

// killedUnderLoad kills each replica in turn while visitors sign up, in, and out.
// Ten more users sign up at that moment, and ten sign out, so that each replica dies
// with requests in progress. The checks at the end look for everything that a client
// was told is done.
func killedUnderLoad(l *lab.Lab) {
	c, u := l.SignedIn()
	load := l.Load(20, time.Minute, func(c *lab.Client) {
		u := l.NewUser()
		c.SignUp(u)
		if c.SignIn(u).Done() {
			c.SignOut()
			c.SignIn(u)
		}
	})
	for n := 1; n <= l.Replicas(); n++ {
		var crowd []func()
		for i := range 10 {
			wait := time.Duration(2*i) * time.Millisecond
			leaving, _ := l.SignedIn()
			arriving, who := l.Client(), l.NewUser()
			crowd = append(crowd,
				func() { time.Sleep(wait); leaving.SignOut() },
				func() { time.Sleep(wait); arriving.SignUp(who) })
		}
		atOnce(append(crowd, func() { time.Sleep(20 * time.Millisecond); l.Kill(n) })...)
		time.Sleep(200 * time.Millisecond)
		l.Restart(n)
		l.Restore()
		c.MustBe(u)
	}
	load.End()
	assert.NotZero(l, load.Answers(200))
}

func TestReplicasKilledUnderLoad(t *testing.T) {
	lab.Run(t, killedUnderLoad, lab.NeedsReplicas(2), lab.WithoutEvents)
}

// TestEventsOfKilledReplicas is the same with the events of the webhooks plugin.
// Each user who was created needs one, also when the replica that was sending it
// is gone. Another replica then sends it once the claim has ended, after a minute.
func TestEventsOfKilledReplicas(t *testing.T) {
	lab.TakesMinutes(t)
	lab.Run(t, func(l *lab.Lab) {
		l.EventReceiver().Slow(200 * time.Millisecond) // so that each replica dies with events to send
		killedUnderLoad(l)
	}, lab.NeedsReplicas(2))
}

// TestRestartsUnderLoad restarts each replica in turn, as a new release does.
// Every request gets its answer, and what a replica still had to send arrives. The
// receivers are slow, so that each replica stops with events to send, and with
// more mail than it sends at a time.
func TestRestartsUnderLoad(t *testing.T) {
	lab.MostlyWaits(t)
	lab.Run(t, func(l *lab.Lab) {
		c, u := l.SignedIn()
		l.MailReceiver().Slow(500 * time.Millisecond)
		l.EventReceiver().Slow(300 * time.Millisecond)
		// Five requests, so that both replicas get sign-ups: the requests go to
		// one after the other.
		load := l.Load(15, time.Minute, func(c *lab.Client) {
			u := l.NewUser()
			c.SignUp(u).MustBeDone()
			c.SignIn(u).MustBeDone()
			c.MustBe(u)
			c.VerifyEmail(c.Mail(u, lab.MailVerification)).MustBeDone()
			c.SignOut().MustBeDone()
		})
		for n := 1; n <= l.Replicas(); n++ {
			time.Sleep(500 * time.Millisecond)
			l.Restart(n)
			c.MustBe(u)
		}
		load.End()
	}, lab.NeedsReplicas(2))
}

// TestFrozenDuringARevocation freezes a replica that has read a session from the
// database, and is about to store it in the session cache. Another replica ends
// the session meanwhile. The first one then goes on with its old copy, which must
// not bring the session back.
//
// The delay of the database makes the freeze fall between the read and the write.
// SQLite has its delay before the read, so only a database server shows this.
func TestFrozenDuringARevocation(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		for round := range 8 {
			c, u := l.SignedIn()
			reader := c.Copy().On(2)
			l.Redis().Flush()
			l.Database().Delay(30 * time.Millisecond)
			var err error
			atOnce(
				func() { reader.Session() },
				func() {
					time.Sleep(time.Duration(5+4*round) * time.Millisecond)
					l.Freeze(2)
					start := time.Now()
					err = l.On(1).RevokeSessions(u)
					assert.Less(l, time.Since(start), promptly, "the other replica waited for the frozen one")
					l.Restore()
				},
			)
			require.NoError(l, err)
			refusedEverywhere(l, c)
		}
	}, lab.NeedsReplicas(2), lab.NeedsRedis)
}
