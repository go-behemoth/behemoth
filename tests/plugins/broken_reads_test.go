package plugins_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/plugins/twofactor"
	"github.com/go-behemoth/behemoth/tests/testutils"
)

// A flow that acts on the rows that aren't there fails when it can't read
// them. A sign-in without the user's methods, or without the count of the
// user's sessions, would pass a check it should fail, and a revoke of every
// session would leave some.
func TestFlowsRefuseAListTheyCannotRead(t *testing.T) {
	ctx := context.Background()
	const email = "ada@example.com"
	reads := &testutils.SQLFaults{}
	db, err := reads.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "broken.db")+"?_foreign_keys=on&_busy_timeout=10000&_txlock=immediate")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	app, err := bootTwoFactorOn(t, db, true, twofactor.Options{Issuer: "Example"}, func(cfg *engine.BootConfig) {
		cfg.Session = core.SessionConfig{MaxConcurrent: 2}
	})
	require.NoError(t, err)
	refused := func(t *testing.T, table string) { // while table can't be read
		t.Helper()
		before := app.rows(t, "sessions", "1 = 1")
		reads.Break(table, 0)
		result, err := app.passwords.SignIn(ctx, emailpassword.EmailAndPasswordCredentials{Email: email, Password: password})
		assert.ErrorIs(t, err, testutils.ErrBrokenRead)
		assert.Nil(t, result)
		reads.Break("", 0)
		assert.Equal(t, before, app.rows(t, "sessions", "1 = 1"), "no session was created")
	}

	user, setup, _ := app.signedIn(t, email)
	app.signIn(t, email)
	t.Run("the session limit", func(t *testing.T) {
		refused(t, "sessions")
	})
	t.Run("revoking every session", func(t *testing.T) {
		reads.Break("sessions", 1)
		err := app.ac.SessionManager.RevokeAllForUser(ctx, user.ID, "password_changed", "")
		reads.Break("", 0)
		assert.ErrorIs(t, err, testutils.ErrBrokenRead)
		assert.Equal(t, 2, app.rows(t, "sessions", "state = 'active'"))
	})
	t.Run("the second factor", func(t *testing.T) {
		app.enableTOTP(t, setup)
		refused(t, twofactor.MethodTable)
		app.pendingSignIn(t, email)
	})
}
