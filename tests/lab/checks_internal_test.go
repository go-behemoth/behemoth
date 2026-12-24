package lab

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests in this file break an invariant, or put something false into the
// lab's record, and expect a check to fail. A check that never fails would
// otherwise go unnoticed.

// complaints is a testing.TB that keeps the errors instead of failing the
// test.
type complaints struct {
	testing.TB
	found []string
}

func (c *complaints) Errorf(format string, args ...any) {
	c.found = append(c.found, fmt.Sprintf(format, args...))
}

// broken starts a system, runs change on it, and returns what the checks at
// the end complain about.
func broken(t *testing.T, change func(l *Lab)) string {
	t.Helper()
	l := &Lab{TB: t, t: t, running: newRunning()}
	l.start(chosen[0])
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
			c.only = &Replica{} // it doesn't run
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
		}, "no data.user.created event arrived"},
		{"a secret in an event", func(l *Lab) {
			l.record.secret(l.SignUp().Email, "an address")
		}, "the receiver of the webhooks got a secret (an address)"},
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
	l := &Lab{TB: t, t: t, running: newRunning()}
	l.start(chosen[0])
	l.replicas[0].kill()
	assert.ErrorContains(t, l.replicas[0].stop(), "replica 1 exited with code -1")
}

// A replica that can't start says why.
func TestStartReplicaReportsAFailure(t *testing.T) {
	_, err := startReplica(t, "replica 1", systemConfig{Database: "sql/sqlite", Router: "none"})
	assert.ErrorContains(t, err, `no router "none"`)
}
