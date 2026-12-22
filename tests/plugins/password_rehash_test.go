package plugins_test

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
)

// adasPassword is the password of the user the rehash tests sign up.
var adasPassword = emailpassword.EmailAndPasswordCredentials{Email: "ada@example.com", Password: "my-primus-stove"}

// rehashApp is the app of a rehash test, and the user it signed up.
type rehashApp struct {
	ac   *core.AuthContext
	p    *emailpassword.Plugin
	rec  *telemetrytest.Recorder
	db   *sql.DB
	user *models.User
}

// newRehashApp boots the plugin over a database the test can reach, signs
// Ada up, and clears the log lines Boot wrote, so a test sees only those of
// its own sign-ins.
func newRehashApp(t *testing.T) rehashApp {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "rehash.db")+"?_foreign_keys=on")
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec(schema)
	require.NoError(t, err)
	tel, rec := telemetrytest.New()
	ac, p, _ := bootedPluginOn(t, db, tel, nil)
	user, err := p.SignUp(context.Background(), emailpassword.SignUpRequest{Email: adasPassword.Email, Password: adasPassword.Password})
	require.NoError(t, err)
	rec.Logger.Reset()
	return rehashApp{ac: ac, p: p, rec: rec, db: db, user: user}
}

// rotatedHasher is the password hasher of a process started after a
// rotation, or after a rollback: its source holds the booted app's version
// 1 and a version 2, and current is the current one.
func rotatedHasher(t *testing.T, current int) (crypto.PasswordHasher, *crypto.DefaultKeyManager) {
	t.Helper()
	keys, err := crypto.NewDefaultKeyManager(context.Background(), crypto.KeyManagerConfig{}, crypto.StaticSecretSource{
		Secrets: map[int]string{1: strings.Repeat("ef", 32), 2: strings.Repeat("12", 32)},
		Current: current,
	}, nil)
	require.NoError(t, err)
	hasher, err := crypto.NewArgon2idHasher(nil, crypto.PasswordLimit{}, keys, nil)
	require.NoError(t, err)
	return hasher, keys
}

// storedPasswordHash reads the hash on the user's credential account.
func storedPasswordHash(t *testing.T, ac *core.AuthContext, userID string) string {
	t.Helper()
	credential, err := ac.Store.FindAccount(context.Background(), models.ProviderCredential, userID)
	require.NoError(t, err)
	return credential.PasswordHash
}

// rehashHasher reports every stored hash as one to replace. Its Hash runs
// during first, if set, and then fails with err, if set.
type rehashHasher struct {
	crypto.PasswordHasher
	during func()
	err    error
}

func (rehashHasher) NeedsRehash(string) bool { return true }

func (h rehashHasher) Hash(ctx context.Context, password string) (string, error) {
	if h.during != nil {
		h.during()
	}
	if h.err != nil {
		return "", h.err
	}
	return h.PasswordHasher.Hash(ctx, password)
}

// A sign-in whose password matches a hash made under another key version
// replaces it with a hash under the current one. Version 1 can then leave
// the source, and the user still signs in. After a rollback the hash moves
// back the same way. The password is the same, so no session ends.
func TestSignInMovesThePasswordToTheCurrentKeyVersion(t *testing.T) {
	ctx := context.Background()
	app := newRehashApp(t)
	ac, p, user := app.ac, app.p, app.user
	signIn := func(t *testing.T) {
		t.Helper()
		_, err := p.SignIn(ctx, adasPassword)
		require.NoError(t, err)
	}
	signIn(t) // a session from before the rotation
	assert.Contains(t, storedPasswordHash(t, ac, user.ID), ",kv=1$")

	hasher, keys := rotatedHasher(t, 2)
	ac.Crypto.Passwords = hasher
	signIn(t)
	moved := storedPasswordHash(t, ac, user.ID)
	assert.Contains(t, moved, ",kv=2$", "the hash moved to the current version")

	require.NoError(t, keys.RemoveVersion(1))
	signIn(t)
	assert.Equal(t, moved, storedPasswordHash(t, ac, user.ID), "a hash under the current version stays")

	ac.Crypto.Passwords, _ = rotatedHasher(t, 1)
	signIn(t)
	assert.Contains(t, storedPasswordHash(t, ac, user.ID), ",kv=1$", "the hash moved back")

	sessions, err := ac.Store.ListSessionsForUser(ctx, user.ID)
	require.NoError(t, err)
	assert.Len(t, sessions, 4)
	for _, s := range sessions {
		assert.Nil(t, s.RevokedAt, "session %s was revoked", s.ID)
	}
	assert.Empty(t, app.rec.Logger.At(slog.LevelWarn))
}

// The rehash writes only while the account still holds the hash the
// sign-in matched. A password set in between, here by a reset that lands
// while the new hash is computed, stays. A lost race isn't a failure, so
// nothing is logged, and the sign-in goes on.
func TestARehashKeepsAPasswordSetDuringTheSignIn(t *testing.T) {
	ctx := context.Background()
	app := newRehashApp(t)
	ac, user := app.ac, app.user
	credential, err := ac.Store.FindAccount(ctx, models.ProviderCredential, user.ID)
	require.NoError(t, err)
	reset, err := ac.Crypto.Passwords.Hash(ctx, "a-new-password")
	require.NoError(t, err)

	ac.Crypto.Passwords = rehashHasher{PasswordHasher: ac.Crypto.Passwords, during: func() {
		_, err := ac.Store.UpdateAccount(ctx, credential.ID, behemoth.M{models.AccountPasswordHash: reset})
		require.NoError(t, err)
	}}
	_, err = app.p.SignIn(ctx, adasPassword)
	require.NoError(t, err)

	assert.Equal(t, reset, storedPasswordHash(t, ac, user.ID), "the password set during the sign-in stays")
	assert.Empty(t, app.rec.Logger.At(slog.LevelWarn))
}

// A rehash that fails, at the hasher or at the write, is logged at Warn
// with the user's id, and with neither the password nor a hash. The sign-in
// goes on, since the password matched, and the old hash stays for the next
// sign-in to replace.
func TestAFailedRehashIsLoggedAndTheSignInGoesOn(t *testing.T) {
	for name, failing := range map[string]func(t *testing.T, app rehashApp) crypto.PasswordHasher{
		"busy hasher": func(t *testing.T, app rehashApp) crypto.PasswordHasher {
			return rehashHasher{PasswordHasher: app.ac.Crypto.Passwords, err: errServerBusy()}
		},
		"failed write": func(t *testing.T, app rehashApp) crypto.PasswordHasher {
			_, err := app.db.Exec(`CREATE TRIGGER refuse_password_hash BEFORE UPDATE OF password_hash ON accounts
				BEGIN SELECT RAISE(ABORT, 'password_hash is read-only'); END`)
			require.NoError(t, err)
			return rehashHasher{PasswordHasher: app.ac.Crypto.Passwords}
		},
	} {
		t.Run(name, func(t *testing.T) {
			app := newRehashApp(t)
			ac, user := app.ac, app.user
			old := storedPasswordHash(t, ac, user.ID)
			ac.Crypto.Passwords = failing(t, app)

			_, err := app.p.SignIn(context.Background(), adasPassword)
			require.NoError(t, err, "the password matched")

			assert.Equal(t, old, storedPasswordHash(t, ac, user.ID), "the old hash stays")
			warnings := app.rec.Logger.At(slog.LevelWarn)
			require.Len(t, warnings, 1)
			assert.Equal(t, "the password hash was not replaced; the next sign-in tries again", warnings[0].Message)
			assert.Equal(t, user.ID, warnings[0].Fields[telemetry.FieldUserID])
			assert.NotEmpty(t, warnings[0].Fields[telemetry.FieldError])
			fields := fmt.Sprint(warnings[0].Fields)
			assert.NotContains(t, fields, adasPassword.Password)
			assert.NotContains(t, fields, "argon2")
		})
	}
}
