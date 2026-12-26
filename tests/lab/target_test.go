package lab_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/go-behemoth/behemoth/tests/lab"
)

// TestVisitors has people sign up, sign in, read their session, and sign out, ten
// a second, with nothing broken. It needs nothing but HTTP, so it is the load for a
// deployment that -target names. A sign-in may be refused with server_busy there,
// because the deployment hashes passwords at the full cost.
func TestVisitors(t *testing.T) {
	lab.MostlyWaits(t)
	lab.Run(t, func(l *lab.Lab) {
		c, u := l.SignedIn()
		load := l.Load(10, 5*time.Second, func(c *lab.Client) {
			visitor := l.NewUser()
			if c.SignUp(visitor).Done() && c.SignIn(visitor).Done() {
				c.MustBe(visitor)
				c.SignOut().MustBeDone()
				c.Session().MustBeRefused("session_missing") // the answer removed the cookie
			}
		})
		load.Wait()
		assert.Greater(l, load.Answers(201), 25, "sign-ups, of 50")
		c.MustBe(u)
	})
}
