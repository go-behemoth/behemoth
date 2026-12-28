package lab

import (
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/core/hooks"
)

// The tests in this file break an invariant, or put something false into the
// lab's record, and expect a check to fail. A check that never fails would
// otherwise go unnoticed.

// complaints is a testing.TB that keeps the errors instead of failing the
// test.
type complaints struct {
	testing.TB
	mu    sync.Mutex
	found []string
}

func (c *complaints) Errorf(format string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.found = append(c.found, fmt.Sprintf(format, args...))
}

func (c *complaints) Fatal(args ...any) {
	c.Errorf("%s", fmt.Sprint(args...))
	runtime.Goexit()
}

func (c *complaints) Fatalf(format string, args ...any) {
	c.Errorf(format, args...)
	runtime.Goexit()
}

// refuseUnrecorded makes the database unreachable as Database.Refuse does, but
// the lab doesn't record the fault. The function it returns ends the fault.
func refuseUnrecorded(l *Lab) (restore func()) {
	l.Helper()
	if l.database != nil {
		l.database.Refuse()
		return l.database.Restore
	}
	l.setDriverFault(fault{Refuse: true})
	return func() { l.setDriverFault(fault{}) }
}

// ends runs do on a goroutine of its own, which do may end, and returns the
// complaints.
func ends(t *testing.T, l *Lab, do func()) string {
	t.Helper()
	heard := &complaints{TB: t}
	l.TB = heard
	done := make(chan struct{})
	go func() {
		defer close(done)
		do()
	}()
	<-done
	return strings.Join(heard.found, "\n")
}

// broken starts a system, runs change on it, and returns what the checks at
// the end complain about.
func broken(t *testing.T, change func(l *Lab)) string {
	t.Helper()
	// 	// l := &Lab{TB: t, t: t, running: newRunning()}
	l := newLab(t)
	l.start(chosen.combinations[0])
	heard := &complaints{TB: t}
	l.TB = heard
	change(l)
	l.checkSystem()
	for _, replica := range l.replicas {
		require.NoError(t, replica.stop())
	}
	l.checkLogs()
	return strings.Join(heard.found, "\n")
}

func TestChecksFindNothingInASystemThatWorks(t *testing.T) {
	assert.Empty(t, broken(t, func(l *Lab) {
		c, u := l.SignedIn()
		c.RequestMagicLink(u).MustBeDone()
		c.FollowMagicLink(u, c.Mail(u, MailMagicLink)).MustBeDone()
		c.SignOut().MustBeDone()
		require.NoError(l, l.DeleteUser(l.SignUp()))
		known, u := l.SignedIn()
		l.record.end(known.token(), "a sign-out")
		l.KnownSessions("M1", u)
	}))
}

func TestChecksFindWhatIsWrong(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(l *Lab)
		want   string
	}{
		{"a session that works after it ended", func(l *Lab) {
			c, _ := l.SignedIn()
			l.record.end(c.token(), "a sign-out")
		}, "works on replica 1 after a sign-out"},
		{"a session that works after its expiry", func(l *Lab) {
			c, _ := l.SignedIn()
			l.record.lasts(c.token(), time.Now().Add(-time.Minute))
		}, "works on replica 1 after its expiry"},
		{"a JWT for a session that ended", func(l *Lab) {
			c, _ := l.SignedIn()
			l.record.end(c.token(), "a sign-out")
		}, "replica 1 gives a JWT for a session"},
		{"a session of another user than the known one", func(l *Lab) {
			known, u := l.SignedIn()
			other, _ := l.SignedIn()
			l.record.end(known.token(), "a sign-out")
			l.record.end(other.token(), "a sign-out")
			l.KnownSessions("M1", u)
		}, "works on replica 1 after a sign-out"},
		{"a session that ended by itself", func(l *Lab) {
			c, _ := l.SignedIn()
			c.post("/sign-out", nil).MustBeDone() // the record doesn't know
		}, "and nothing ended it"},
		{"a session that is another user's", func(l *Lab) {
			c, _ := l.SignedIn()
			l.record.began(c.token(), l.SignUp(), false)
		}, "is another user's"},
		{"a sign-in that returns another user", func(l *Lab) {
			u := l.SignUp()
			u.ID = l.SignUp().ID
			l.Client().SignIn(u)
		}, "is another user's"},
		{"a second factor that isn't asked for", func(l *Lab) {
			u := l.SignUp()
			u.setFactor(TOTP, true) // Behemoth doesn't know
			l.Client().SignIn(u)
		}, "the sign-in was finished without it"},
		{"a link that works after it was used", func(l *Lab) {
			c, u := l.Client(), l.SignUp()
			c.RequestMagicLink(u).MustBeDone()
			l.record.used("/magic-link/verify", c.Mail(u, MailMagicLink).Token) // it wasn't
		}, "a link that was used works again"},
		{"a user who is gone", func(l *Lab) {
			u := l.SignUp()
			_, err := l.operate(controlDeleteUser, controlRequest{UserID: u.ID}) // the record doesn't know
			require.NoError(l, err)
		}, "can't sign in with their password"},
		{"a user who is still there after a deletion", func(l *Lab) {
			l.eventLimit = 100 * time.Millisecond // no event will come
			l.SignUp().deleted()
		}, "signed in with a password that is not theirs"},
		{"an old password that works", func(l *Lab) {
			u := l.SignUp()
			u.oldPasswords = []string{u.Password}
		}, "signed in with a password that is not theirs"},
		{"a request without an answer", func(l *Lab) {
			c := l.Client()
			c.only = &Replica{lines: &logLines{}} // it doesn't run
			c.Session()
		}, "a request had no clear answer: GET /api/auth/session"},
		{"a request that an outside service refused", func(l *Lab) {
			c := l.Client()
			who := Identity{Subject: "s", Email: l.NewUser().Email}
			c.Approve(Acme, c.BeginOAuth(Acme).MustBeDone(), who)
			callback := c.Approve(Acme, c.BeginOAuth(Acme).MustBeDone(), who)
			callback.Set("code", "forged")
			c.completeOAuth(Acme, callback)
		}, "refused a request: POST acme.lab.test/token: an unknown code"},
		{"an event that never arrived", func(l *Lab) {
			l.eventLimit = 100 * time.Millisecond
			l.SignUp().ID = "another"
		}, "0 of 1 data.user.created events arrived"},
		{"an event that was sent twice", func(l *Lab) {
			events := l.Events(hooks.HookUserCreated, l.SignUp(), 1)
			deliver(l, events[0])
		}, "nothing was wrong, and the data.user.created event was sent 2 times"},
		{"an event under two IDs", func(l *Lab) {
			again := l.Events(hooks.HookUserCreated, l.SignUp(), 1)[0]
			again.ID = "another"
			deliver(l, again)
		}, "one data.user.created event has the IDs"},
		{"an event that arrived after it was given up", func(l *Lab) {
			u := l.SignUp()
			l.Event(hooks.HookUserCreated, u)
			l.EventsGivenUp(u)
		}, "arrived after it was given up"},
		{"a fault that no request met", func(l *Lab) {
			l.Provider(Acme).At("/jwks").Hang()
		}, "acme/jwks hangs, and no request met this fault"},
		{"a secret in an event", func(l *Lab) {
			l.record.secret(l.SignUp().Email, "an address")
		}, "the receiver of the webhooks got a secret (an address)"},
		{"a client whose address is wrong", func(l *Lab) {
			l.record.signUps[l.SignUp().Email] = []string{"203.0.113.1"}
		}, "signed up from [203.0.113.1], and Behemoth took 10.0.0."},
		{"a session cookie without Secure", func(l *Lab) {
			c, u := l.Client(), l.SignUp()
			c.http.Transport = editing{c.http.Transport, func(res *http.Response) {
				res.Header.Set("Set-Cookie", strings.ReplaceAll(res.Header.Get("Set-Cookie"), "; Secure", ""))
			}}
			c.SignIn(u)
		}, "has Secure false and HttpOnly true"},
		{"two users with one address", func(l *Lab) {
			u := l.SignUp()
			l.outside.receiver.mu.Lock()
			defer l.outside.receiver.mu.Unlock()
			l.outside.receiver.add(Event{ID: "msg_2", Point: hooks.HookUserCreated, Data: map[string]any{
				"user": map[string]any{"id": "another", "email": u.Email},
			}})
		}, "has two users, "},
		{"two passwords that work", func(l *Lab) {
			u := l.SignUp()
			u.maySetPassword(u.Password)
		}, "signed in with 2 passwords"},
		{"a lost user after a fault", func(l *Lab) {
			u := l.SignUp()
			l.Database().Delay(time.Millisecond)
			u.oldPasswords, u.Password = []string{u.Password}, NewPassword()
			u.maySetPassword(NewPassword())
		}, "can't sign in with their password"},
		{"an answer that failed after the fault", func(l *Lab) {
			l.Database().Refuse()
			l.Client().SignIn(l.NewUser()).MustFail()
			l.Restore()
			restore := refuseUnrecorded(l)
			l.Client().SignIn(l.NewUser())
			restore()
		}, "nothing was wrong, and a request had no clear answer"},
		{"a secret in the log", func(l *Lab) {
			l.Client().SignIn(l.NewUser()) // refused, and Behemoth logs why
			l.record.secret("invalid email or password", "a password")
		}, "replica 1 logged a secret (a password)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Contains(t, broken(t, tc.change), tc.want)
		})
	}
}

// editing changes each answer that a transport returns.
type editing struct {
	http.RoundTripper
	edit func(*http.Response)
}

func (e editing) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := e.RoundTripper.RoundTrip(req)
	if err == nil {
		e.edit(res)
	}
	return res, err
}

// A secret in the path of a request would be in the gateway's log.
func TestTheGatewaysLogIsChecked(t *testing.T) {
	outside, err := newOutside()
	require.NoError(t, err)
	heard := &complaints{TB: t}
	l := &Lab{TB: heard, running: &running{record: newRecord(), outside: outside, gateway: &runningGateway{name: "nginx", kept: []string{
		`10.0.0.1 - - [26/Dec/2026:10:00:00 +0000] "GET /api/auth/session HTTP/1.1" 200 120`,
		`10.0.0.1 - - [26/Dec/2026:10:00:01 +0000] "GET /api/auth/verify?token=a-secret-token HTTP/1.1" 200 120`,
	}}}}
	l.record.secret("a-secret-token", "a token")
	l.checkLogs()
	require.Len(t, heard.found, 1)
	assert.Contains(t, heard.found[0], "the log of nginx, which has the path of each request, has a secret (a token)")
}

// The checks of a log need lines that Behemoth doesn't write.
func TestLogChecks(t *testing.T) {
	outside, err := newOutside()
	require.NoError(t, err)
	outside.inbox.messages = []*Message{{Code: "123456"}}
	for _, tc := range []struct{ name, line, want string }{
		{"a code", `{"time":"2026-12-24T10:00:00Z","level":"DEBUG","msg":"sent","code":"123456"}`, "logged a secret (a message)"},
		{"a code inside a text", `{"level":"DEBUG","msg":"the code is 123456."}`, "logged a secret (a message)"},
		{"the same digits in the time", `{"time":"2026-12-24T10:00:00.123456Z","level":"DEBUG","msg":"sent"}`, ""},
		{"the same digits in a longer number", `{"level":"DEBUG","msg":"to +14151234560"}`, ""},
		{"an error", `{"level":"ERROR","msg":"a send failed"}`, "logged an error"},
		{"a panic", `panic: boom`, "a line that is no JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			heard := &complaints{TB: t}
			l := &Lab{TB: heard, running: &running{record: newRecord(), outside: outside, replicas: []*Replica{{name: "replica 1", lines: &logLines{all: []string{tc.line}}}}}}
			l.checkLogs()
			if tc.want == "" {
				assert.Empty(t, heard.found)
				return
			}
			assert.Contains(t, strings.Join(heard.found, "\n"), tc.want)
		})
	}
	t.Run("a line that a kill cut off", func(t *testing.T) {
		heard := &complaints{TB: t}
		lines := &logLines{}
		_, _ = lines.Write([]byte(`{"level":"DEBUG"}`))
		lines.addCut(`{"level":"DEBUG","msg":"se`)
		_, _ = lines.Write([]byte(`{"level":"DEBUG"}`)) // after a restart
		l := &Lab{TB: heard, running: &running{record: newRecord(), outside: outside, replicas: []*Replica{{name: "replica 1", lines: lines}}}}
		l.checkLogs()
		assert.Empty(t, heard.found)
		lines.addCut(`{"level":"DEBUG","code":"123456"`)
		l.checkLogs()
		assert.Len(t, heard.found, 1, "a secret in such a line")
	})
}

// An error in the log is excused while something is broken, and only then.
func TestErrorsDuringAFaultAreExcused(t *testing.T) {
	// 	// l := &Lab{TB: t, t: t, running: newRunning()}
	l := newLab(t)
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	l.windows = []window{{from: at, to: at.Add(time.Minute)}, {from: at.Add(time.Hour)}}
	for after, want := range map[time.Duration]bool{-time.Second: false, 0: true, time.Second: true, 2 * time.Minute: false, 2 * time.Hour: true} {
		entry := map[string]any{"time": at.Add(after).Format(time.RFC3339Nano)}
		assert.Equal(t, want, l.excusedLine(entry), "%s after the first fault", after)
	}
	assert.False(t, l.excusedLine(map[string]any{}), "a line without a time")
	assert.True(t, l.excused(at.Add(-time.Minute), at.Add(2*time.Minute)), "a request that began before the fault and ended after it")
}

// A fault replaces the one before it, whether the proxy or the driver causes
// them.
func TestAFaultReplacesTheOneBefore(t *testing.T) {
	Run(t, func(l *Lab) {
		// The replica can still hold connections that Refuse closed, so works
		// repeats the sign-up until one succeeds.
		works := func() {
			l.Helper()
			require.Eventually(l, func() bool { return l.works(l.replicas[0]) == nil }, 10*time.Second, 20*time.Millisecond)
		}
		l.Database().Refuse()
		l.Client().SignUp(l.NewUser()).MustFail()
		l.Database().Break("no_such_table", 0)
		works()
		l.Database().Break("users", 0)
		l.Client().SignUp(l.NewUser()).MustFail()
		l.Database().Delay(time.Millisecond)
		works()
	})
}

// Restore fails the test when the system doesn't work again.
func TestRestoreFindsASystemThatStaysBroken(t *testing.T) {
	// l := &Lab{TB: t, t: t, running: newRunning()}
	l := newLab(t)
	l.recoveryLimit = 50 * time.Millisecond
	l.start(chosen.combinations[0])
	l.breaks("the database is unreachable")
	refuseUnrecorded(l)
	l.database, l.sql = nil, false // so that Restore does not end the fault
	assert.Contains(t, ends(t, l, l.Restore), "replica 1 does not work")
}

// A system that works again, but too late, also fails the test.
func TestSucceeds(t *testing.T) {
	limit, broken := 50*time.Millisecond, errors.New("broken")
	tries := 0
	assert.NoError(t, succeeds(time.Now(), time.Minute, func() error {
		if tries++; tries < 3 {
			return broken
		}
		return nil
	}))
	assert.Equal(t, 3, tries)
	assert.Equal(t, broken, succeeds(time.Now(), limit, func() error { return broken }))
	assert.ErrorContains(t, succeeds(time.Now(), limit, func() error {
		time.Sleep(2 * limit)
		return nil
	}), "it took")
}

// A method that a run doesn't support says so.
func TestMisuse(t *testing.T) {
	run, bubble := &Lab{t: t, running: newRunning()}, &Lab{t: t, running: newRunning()}
	bubble.bubble = true
	for want, do := range map[string]struct {
		l  *Lab
		do func()
	}{
		"Pass needs a Bubble":                     {run, func() { run.Pass(time.Hour) }},
		"pass NeedsRedis to Run":                  {run, func() { run.Redis().Hang() }},
		"pass NeedsReplicas(2)":                   {run, func() { run.On(2) }},
		"a Bubble has no Part":                    {bubble, func() { bubble.Part("one", nil) }},
		"a Bubble has no Load":                    {bubble, func() { bubble.Load(1, time.Second, nil) }},
		"the storages of a Bubble have no faults": {bubble, func() { bubble.Database().Refuse() }},
		"a Bubble has no events":                  {bubble, func() { bubble.Event(hooks.HookUserCreated, &User{}) }},
	} {
		assert.Contains(t, ends(t, do.l, do.do), want)
	}
}

// A failure in a KnownIssue skips its part, and the scenario goes on.
func TestKnownIssue(t *testing.T) {
	// l := &Lab{TB: t, t: t, running: newRunning()}
	l := newLab(t)
	var ran []string
	l.KnownIssue("M1", "an error", func(l *Lab) {
		l.Errorf("one")
		ran = append(ran, "an error")
	})
	l.KnownIssue("M1", "a failed requirement", func(l *Lab) {
		require.Equal(l, 1, 2)
		ran = append(ran, "never")
	})
	l.KnownIssue("M1", "a fatal error", func(l *Lab) {
		l.Fatal("two")
		ran = append(ran, "never")
	})
	l.KnownIssue("M1", "nothing", func(l *Lab) { ran = append(ran, "nothing") })
	assert.Equal(t, []string{"an error", "nothing"}, ran)
	assert.False(t, t.Failed())
}

// The codes of RFC 6238, appendix B, cut to six digits.
func TestTOTPCode(t *testing.T) {
	const secret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ" // "12345678901234567890"
	for unix, want := range map[int64]string{59: "287082", 1111111109: "081804", 1234567890: "005924", 20000000000: "353130"} {
		assert.Equal(t, want, totpCode(secret, unix/30))
	}
}

// A replica that died is reported when the lab stops it.
func TestStopFindsAReplicaThatDied(t *testing.T) {
	// l := &Lab{TB: t, t: t, running: newRunning()}
	l := newLab(t)
	l.start(chosen.combinations[0])
	l.replicas[0].kill()
	assert.ErrorContains(t, l.replicas[0].stop(), "replica 1 ")
}

// A replica that can't start says why.
func TestStartReplicaReportsAFailure(t *testing.T) {
	_, err := startReplica(t, t.TempDir(), "replica 1", systemConfig{Database: "sql/sqlite", Router: "none"}, place{}, new(timeline).note)
	assert.ErrorContains(t, err, `no router "none"`)
}

// The replicas take turns, and On chooses one of them. A gateway would send some
// requests of the dead replica to the other one.
func TestReplicas(t *testing.T) {
	// l := &Lab{TB: t, t: t, running: newRunning()}
	l := newLab(t)
	components := chosen.combinations[0]
	components.replicas, components.gateway = 2, gatewayNone
	l.start(components)
	c, u := l.SignedIn()
	c.MustBe(u)
	l.replicas[0].kill()
	l.TB = &complaints{TB: t} // hears about the answers that did not arrive
	answered := func(c *Client) (n int) {
		for range 4 {
			if c.Session().Done() {
				n++
			}
		}
		return n
	}
	assert.Equal(t, 2, answered(c), "they take turns")
	assert.Equal(t, 0, answered(c.Copy().On(1)))
	assert.Equal(t, 4, answered(c.Copy().On(2)))
	assert.Equal(t, 401, l.On(2).Client().Session().Status)
	assert.Equal(t, 0, l.On(1).Client().Session().Status)
	assert.NoError(t, l.On(2).RevokeSessions(u))
	assert.Error(t, l.On(1).RevokeSessions(u))
	assert.NoError(t, l.Failover().works(l.replicas[1]), "the recovery check asks the replica it is for")
	l.TB = t
	require.NoError(t, l.replicas[1].stop())
}

// The visits of a Load start on time, although none of the earlier ones has
// ended. A visit that fails ends alone, and fails the test.
func TestLoad(t *testing.T) {
	// l := &Lab{TB: t, t: t, running: newRunning()}
	l := newLab(t)
	l.start(chosen.combinations[0])
	heard := &complaints{TB: t}
	l.TB = heard
	var started, ended atomic.Int64
	release := make(chan struct{})
	load := l.Load(100, 500*time.Millisecond, func(c *Client) {
		n := started.Add(1)
		c.KeySet().MustBeDone()
		<-release
		if n == 1 {
			c.Session().MustBeDone()
		}
		ended.Add(1)
	})
	letGo := sync.OnceFunc(func() { close(release) })
	t.Cleanup(letGo) // or a failure would leave the visits waiting
	require.Eventually(t, func() bool { return started.Load() == 50 }, 10*time.Second, 10*time.Millisecond)
	assert.Zero(t, ended.Load())
	letGo()
	load.Wait()
	assert.EqualValues(t, 49, ended.Load())
	assert.Equal(t, 50, load.Answers(200))
	assert.Equal(t, 1, load.Answers(401))
	require.Len(t, heard.found, 1)
	assert.Contains(t, heard.found[0], "GET /api/auth/session: 401 session_missing")
	l.TB = t
	require.NoError(t, l.replicas[0].stop())
}

// An operation that ends a user's sessions can overlap a sign-in. The session
// may then have ended or not, except after a deletion, which leaves none.
func TestSessionsThatOverlapTheirEnd(t *testing.T) {
	// l := &Lab{TB: t, t: t, running: newRunning()}
	l := newLab(t)
	c, u := l.Client(), l.NewUser()
	u.created("1")
	r := l.record
	r.began("before", u, false)
	r.began("kept", u, false)
	before, start := r.tokensOf(u), time.Now()
	c.began("during, answered first", u, false, start)
	l.endedSessions(u, "a revocation", "kept", before, true)
	c.began("during, answered last", u, false, start)
	time.Sleep(time.Millisecond)
	c.began("after", u, false, time.Now())
	ended := func(token string) string { return r.sessions[token].ended }
	unsure := func(token string) bool { return r.sessions[token].unsure }
	assert.Equal(t, "a revocation", ended("before"))
	for token, want := range map[string]bool{"kept": false, "during, answered first": true, "during, answered last": true, "after": false} {
		assert.Empty(t, ended(token), token)
		assert.Equal(t, want, unsure(token), token)
	}

	l.endedSessions(u, "a revocation", "", r.tokensOf(u), false)
	assert.Empty(t, ended("after"))
	assert.True(t, unsure("after"), "after a revocation without a clear answer")

	u.deleted()
	u.signedIn("1")
	c.began("too late", u, false, start)
	assert.Equal(t, absent, u.state)
	assert.Equal(t, "the user's deletion", ended("too late"))
}

// A refresh token works once, and OnReuse says what a second use does.
func TestReuse(t *testing.T) {
	ada, bob := Identity{Subject: "ada"}, Identity{Subject: "bob"}
	outside, err := newOutside()
	require.NoError(t, err)
	l := &Lab{TB: t, t: t, running: &running{outside: outside}}
	p := outside.provider(Acme)
	p.spent["used"] = ada
	p.access["ada's"], p.refresh["ada's"], p.access["bob's"] = ada, ada, bob

	assert.EqualError(t, p.refuseRefresh("never given"), "an unknown refresh token")
	assert.NotErrorIs(t, p.refuseRefresh("used"), errReused, "it fails the scenario")
	l.OnReuse(Acme, ReuseRefused)
	assert.ErrorIs(t, p.refuseRefresh("used"), errReused)
	assert.True(t, p.knows("ada's", ada))
	l.OnReuse(Acme, ReuseRevokes)
	assert.ErrorIs(t, p.refuseRefresh("used"), errReused)
	assert.False(t, p.knows("ada's", ada))
	assert.Empty(t, p.refresh)
	assert.True(t, p.knows("bob's", bob))
	assert.Equal(t, 3, l.Reused(Acme))
}
