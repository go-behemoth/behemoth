package lab_test

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/tests/lab"
)

// atOnce runs the functions at the same time, and returns when all of them have
// returned.
func atOnce(all ...func()) {
	var wg sync.WaitGroup
	for _, one := range all {
		wg.Go(one)
	}
	wg.Wait()
}

// refusedEverywhere checks that no replica accepts the session of c, whichever
// way it is asked.
func refusedEverywhere(l *lab.Lab, c *lab.Client) {
	l.Helper()
	for n := 1; n <= l.Replicas(); n++ {
		thief := c.Copy().On(n)
		if a := l.Service().On(n).Introspect(thief); a.Body["active"] != false {
			l.Errorf("a service asked replica %d about a session that ended: %v, active: %v", n, a, a.Body["active"])
		}
		if a := thief.Session(); !a.Refused() {
			l.Errorf("a session that ended, on replica %d: %v", n, a)
		}
		if a := thief.SessionToken(); !a.Refused() {
			l.Errorf("a JWT for a session that ended, on replica %d: %v", n, a)
		}
	}
}

// TestUnlinksAtOnce removes both of a user's provider accounts at the same time.
// The user has no password, so one of the accounts has to stay.
func TestUnlinksAtOnce(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		for range 5 {
			u, c := l.NewUser(), l.Client().On(1)
			u.Password = ""
			c.SignInAt(u, lab.Acme, lab.Identity{Subject: "acme-" + u.Email, Email: u.Email}).MustBeDone()
			c.LinkAt(lab.Globex, lab.Identity{Subject: "globex-" + u.Email, Email: u.Email}).MustBeDone()
			other := c.Copy().On(2)
			var one, two *lab.Answer
			l.Database().Delay(5 * time.Millisecond) // so that the two overlap
			atOnce(
				func() { one = c.UnlinkOAuth(lab.Acme) },
				func() { two = other.UnlinkOAuth(lab.Globex) },
			)
			l.Restore()
			left := lab.Globex
			if two.Done() {
				one, two, left = two, one, lab.Acme
			}
			one.MustBeDone()
			two.MustBeRefused("last_sign_in_method")
			require.Equal(l, left, c.OAuthAccounts())
		}
	}, lab.NeedsReplicas(2))
}

// TestRefreshesAtOnce asks two replicas for a provider's token when the stored
// one has expired. Both callers need a token that works, and the next one too.
func TestRefreshesAtOnce(t *testing.T) {
	refresh := func(l *lab.Lab) {
		for range 5 {
			u, who := l.NewUser(), lab.Identity{}
			u.Password = ""
			who.Subject, who.Email = "acme-"+u.Email, u.Email
			l.TokensLast(lab.Acme, 30*time.Second) // which Behemoth takes for expired
			l.Client().SignInAt(u, lab.Acme, who).MustBeDone()
			l.TokensLast(lab.Acme, time.Hour)
			var errs [2]error
			atOnce(
				func() { _, errs[0] = l.On(1).AccessToken(u, lab.Acme, who) },
				func() { _, errs[1] = l.On(2).AccessToken(u, lab.Acme, who) },
			)
			require.NoError(l, errs[0])
			require.NoError(l, errs[1])
			_, err := l.AccessToken(u, lab.Acme, who)
			require.NoError(l, err, "afterwards")
			require.False(l, l.Failed())
		}
	}
	lab.Run(t, func(l *lab.Lab) {
		l.OnReuse(lab.Acme, lab.ReuseRefused)
		l.KnownIssue("M34", "a provider that refuses a used token", refresh)
		l.OnReuse(lab.Acme, lab.ReuseRevokes)
		l.KnownIssue("M34", "a provider that then revokes the others", refresh)
	}, lab.NeedsReplicas(2))
}

// TestDeletionDuringSignIns deletes a user on one replica while they sign in on
// the other. No session may stay, neither in the database nor in the session
// cache.
func TestDeletionDuringSignIns(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		type attempt struct {
			user   *lab.User
			client *lab.Client
			answer *lab.Answer
		}
		var attempts []*attempt
		// The slow database makes a deletion take from 0.1 to 0.3 seconds, and the
		// sign-ins start during it. On SQL Server, a sign-in can lose a deadlock
		// and get a 500, which the lab accepts while the database is slow.
		l.Database().Delay(5 * time.Millisecond)
		for round := range 10 {
			leaving := l.SignUp()
			var all []func()
			for n := range 6 {
				one := &attempt{user: leaving, client: l.On(1).Client()}
				attempts = append(attempts, one)
				all = append(all, func() {
					time.Sleep(time.Duration(n*20+round*2) * time.Millisecond)
					one.answer = one.client.SignIn(leaving)
				})
			}
			var err error
			all = append(all, func() {
				for range 10 { // SQL Server ends a deletion that loses a deadlock
					if err = l.On(2).DeleteUser(leaving); err == nil {
						return
					}
				}
			})
			atOnce(all...)
			require.NoError(l, err)
		}
		l.Restore()

		outcomes := map[string]int{}
		for _, a := range attempts {
			outcomes[a.answer.String()]++
		}
		l.Logf("the sign-ins: %v", outcomes)

		knownOn(l, "mongo", "L57", "no session stays", func(l *lab.Lab) {
			for _, a := range attempts {
				if a.answer.Done() {
					refusedEverywhere(l, a.client)
				}
			}
		})
		if l.Database().Product() == "mongo" { // docs/api/mongodb.md tells the application to do this
			for _, a := range attempts {
				require.NoError(l, l.RevokeSessions(a.user))
			}
		}
	}, lab.NeedsReplicas(2), lab.NeedsRedis)
}

// TestRevocationsReachEveryReplica ends sessions on one replica that the other
// one has in the session cache, and counts attempts on both.
func TestRevocationsReachEveryReplica(t *testing.T) {
	// everywhere returns a client whose session both replicas have used.
	everywhere := func(l *lab.Lab, u *lab.User) *lab.Client {
		c := l.Client()
		c.SignIn(u).MustBeDone()
		c.On(1).MustBe(u)
		c.On(2).MustBe(u)
		return c
	}
	lab.Run(t, func(l *lab.Lab) {
		l.Part("a sign-out", func(l *lab.Lab) {
			u := l.SignUp()
			c, other := everywhere(l, u), everywhere(l, u)
			thief := c.Copy()
			c.On(1).SignOut().MustBeDone()
			refusedEverywhere(l, thief)
			other.On(2).MustBe(u)
		})
		l.Part("a password reset", func(l *lab.Lab) {
			u := l.SignUp()
			c := everywhere(l, u)
			l.Client().On(1).RequestPasswordReset(u).MustBeDone()
			link := l.Client().Mail(u, lab.MailPasswordReset)
			l.Client().On(1).ResetPassword(u, link, lab.NewPassword()).MustBeDone()
			refusedEverywhere(l, c)
		})
		l.Part("an admin", func(l *lab.Lab) {
			u := l.SignUp()
			c := everywhere(l, u)
			require.NoError(l, l.On(1).RevokeSessions(u))
			refusedEverywhere(l, c)
		})
		l.Part("a deletion", func(l *lab.Lab) {
			u := l.SignUp()
			c := everywhere(l, u)
			require.NoError(l, l.On(1).DeleteUser(u))
			refusedEverywhere(l, c)
		})
		// An address may try ten passwords a minute, wherever it sends them.
		l.Part("the attempts of one address", func(l *lab.Lab) {
			u, c := l.SignUp(), l.Client()
			for n := range 10 {
				c.On(1+n%2).SignInWith(u, lab.NewPassword()).MustBeRefused("invalid_credentials")
			}
			c.On(1).SignIn(u).MustBeRefused("rate_limited")
			c.On(2).SignIn(u).MustBeRefused("rate_limited")
		})
	}, lab.NeedsReplicas(2), lab.NeedsRedis)
}

// TestSessionsExpireOnEveryReplica uses a session on both replicas, so that it
// is in the session cache, and again once it has expired.
func TestSessionsExpireOnEveryReplica(t *testing.T) {
	lab.MostlyWaits(t)
	lab.Run(t, func(l *lab.Lab) {
		c, u := l.SignedIn()
		c.On(1).MustBe(u)
		c.On(2).MustBe(u)
		thief := c.Copy() // a browser drops the cookie at its date
		wait := time.Until(c.SessionEnds().Add(time.Second))
		require.Less(l, wait, 15*time.Second)
		time.Sleep(wait)
		refusedEverywhere(l, thief)
	}, lab.NeedsReplicas(2), lab.NeedsRedis, lab.SessionsLast(10*time.Second))
}

// TestSlowDatabaseUnderLoad slows the database down while visitors keep coming.
// Their requests then need more connections than the pool has, and wait for one.
// Afterwards the system has to catch up, which it can't do if a request holds a
// connection while it waits for a second one.
//
// Without Redis, the database also counts the attempts, and a count gives up
// after 500 milliseconds. A longer delay would end most sign-ins there.
func TestSlowDatabaseUnderLoad(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		users := l.SignUpMany(20)
		load := l.Load(50, 6*time.Second, func(c *lab.Client) {
			if u := users.Any(); c.SignIn(u).Done() {
				c.Session()
				c.SignOut()
			}
		})
		time.Sleep(2 * time.Second)
		l.Database().Delay(40 * time.Millisecond)
		time.Sleep(2 * time.Second)
		l.Restore()
		load.Wait()
		assert.NotZero(l, load.Answers(200))
	}, lab.MaxConnections(5))
}

// TestSignInBurst sends more sign-ins than small replicas can hash passwords
// for. A hash holds 64 MiB while it runs, and with 280 MiB a replica may run one
// at a time. The other sign-ins have to wait or be refused, and no replica may
// run out of memory. Requests that hash no password go on meanwhile.
func TestSignInBurst(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		users := l.SignUpMany(10)
		reader, u := l.SignedIn()
		burst := l.Load(100*l.Replicas(), 2*time.Second, func(c *lab.Client) { c.SignIn(users.Any()) })
		for start := time.Now(); time.Since(start) < 3*time.Second; time.Sleep(100 * time.Millisecond) {
			reader.MustBe(u)
		}
		burst.Wait()
		assert.NotZero(l, burst.Answers(200))
		assert.NotZero(l, burst.Answers(503), "the burst was too small to show anything")
		l.Client().SignIn(u).MustBeDone()
	}, lab.NeedsMemoryLimit(280), lab.DefaultHashCost)
}
