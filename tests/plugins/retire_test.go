package plugins_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/plugins/oauth"
	"github.com/go-behemoth/behemoth/plugins/twofactor"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/go-behemoth/behemoth/tests/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// retireApp is an app with every plugin that keeps values under a version
// of the master secret: emailpassword (password hashes), twofactor (TOTP
// secrets and recovery codes), and oauth, which stores the provider tokens
// of "google" in the store's accounts.
type retireApp struct {
	*twoFactorApp
	oauth  *oauth.Plugin
	google *fakeProvider
}

// bootRetireOn boots a retireApp over db. With migrate, it creates the
// tables first. Its key manager holds the versions in held, and seals and
// hashes under current. Without migrate, db is another app's, and the new
// app is that app after a restart.
func bootRetireOn(t *testing.T, db *sql.DB, migrate bool, current int, held ...int) *retireApp {
	t.Helper()
	app, err := tryBootRetireOn(t, db, migrate, current, held...)
	require.NoError(t, err)
	return app
}

// tryBootRetireOn is bootRetireOn, returning Boot's error.
func tryBootRetireOn(t *testing.T, db *sql.DB, migrate bool, current int, held ...int) (*retireApp, error) {
	t.Helper()
	app := &retireApp{twoFactorApp: &twoFactorApp{mail: &outbox{}, sms: &texts{}, db: db}, google: &fakeProvider{id: "google"}}
	app.passwords = emailpassword.New(emailpassword.Options{Reset: emailpassword.ResetOptions{LinkURL: "https://app.example.com/auth/reset"}})
	app.plugin = twofactor.New(twofactor.Options{Issuer: "Example"})
	app.oauth = oauth.New(oauth.Options{
		CustomProviders: []oauth.Provider{app.google}, StoreTokens: []string{"google"},
		CallbackURL: "https://app.example.com/auth/callback",
	})
	prepared, err := engine.Prepare([]core.Plugin{app.passwords, app.plugin, app.oauth}, engine.PrepareConfig{})
	require.NoError(t, err)
	if migrate {
		testutils.MigrateApp(t, db, prepared)
	}
	tel, rec := telemetrytest.New()
	app.rec = rec
	cfg := engine.BootConfig{
		Mail:      core.MailConfig{Sender: app.mail},
		SMS:       core.SMSConfig{Sender: app.sms},
		Telemetry: tel,
	}
	secretsAt(current, held...)(&cfg)
	inst, err := testutils.Boot(t, context.Background(), prepared, sqliteAdapter.NewSQLiteAdapter(db, prepared.Resolver), cfg)
	if err != nil {
		return nil, err
	}
	app.inst, app.ac = inst, inst.Auth
	return app, nil
}

// signUpWithGoogle signs a new user up through Google, whose tokens the app
// stores, and returns the user's ID.
func (app *retireApp) signUpWithGoogle(t *testing.T, identity oauth.Identity, tokens oauth.Tokens) string {
	t.Helper()
	app.google.identity, app.google.tokens = identity, tokens
	result, err := app.oauth.Begin(context.Background(), oauth.BeginRequest{Provider: "google"})
	require.NoError(t, err)
	done, err := app.oauth.Complete(context.Background(), oauth.CompleteRequest{
		Provider: "google", Code: "code", State: app.google.last(t).State, Binding: result.Binding})
	require.NoError(t, err)
	return done.User.ID
}

// A version of the master secret retires end to end, with each value made
// through its plugin's flow:
//
//   - Under version 1, Ada sets a password and TOTP, Grace signs up through
//     Google, whose tokens are stored, and Bob sets a password and asks for
//     a reset link.
//   - After the rotation to version 2, Ada signs in, which moves Ada's
//     password. RetireVersion refuses before the reseal, and again without
//     Drop. With Drop, it drops Bob's password, Ada's recovery codes, the
//     sessions, and Bob's link, and marks version 1 retired.
//   - On an app without version 1, Ada's TOTP code verifies and Grace's
//     token opens. Bob is answered like a wrong password until a new reset
//     link restores the credential account.
func TestRetiringAVersionEndToEnd(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite3", "file:"+t.TempDir()+"/retire.db?_foreign_keys=on&_busy_timeout=10000&_txlock=immediate")
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	// Under version 1.
	first := bootRetireOn(t, db, true, 1, 1)
	_, adaCtx, _ := first.signedIn(t, "ada@example.com")
	adaSecret, confirmed := first.enableTOTP(t, adaCtx)
	grace := first.signUpWithGoogle(t, oauth.Identity{Subject: "g-grace", Email: "grace@example.com", EmailVerified: true},
		oauth.Tokens{AccessToken: "grace-access", RefreshToken: "grace-refresh", IDToken: "grace-id"})
	first.signedIn(t, "bob@example.com")
	_, err = first.passwords.RequestPasswordReset(ctx, emailpassword.ResetRequest{Email: "bob@example.com"})
	require.NoError(t, err)
	oldLink := first.mail.to(t, core.MailPasswordReset, "bob@example.com")

	// After the rotation to version 2, with version 1 still held.
	second := bootRetireOn(t, db, false, 2, 1, 2)
	second.pendingSignIn(t, "ada@example.com") // moves Ada's password to version 2

	_, err = second.inst.RetireVersion(ctx, 1, engine.RetireOptions{Drop: true})
	assert.True(t, errs.IsValidationError(err), "sealed values are left: %v", err)
	assert.ErrorContains(t, err, "Instance.Reseal")
	report, err := second.inst.Reseal(ctx, 1, store.ResealOptions{})
	require.NoError(t, err)
	assert.Equal(t, store.ResealReport{Resealed: 4}, report, "Grace's three tokens and Ada's TOTP secret")

	usage, err := second.inst.RetireVersion(ctx, 1, engine.RetireOptions{})
	assert.True(t, errs.IsValidationError(err), "without Drop: %v", err)
	assert.ErrorContains(t, err, "RetireOptions.Drop")
	assert.Equal(t, []engine.HashedCount{
		{Owner: emailpassword.PluginName, VersionCount: store.VersionCount{Table: models.AccountTable, Column: models.AccountPasswordHash, Count: 1}},
		{Owner: twofactor.PluginName, VersionCount: store.VersionCount{Table: twofactor.RecoveryCodeTable, Column: "code_hash", Count: len(confirmed.RecoveryCodes)}},
	}, usage.Hashed, "Bob's password and Ada's recovery codes")
	require.Len(t, usage.Rows, 3)
	assert.Equal(t, 3, usage.Rows[0].Count, "Ada's, Grace's, and Bob's first sessions")
	assert.Positive(t, usage.Rows[1].Count, "Bob's reset link")

	_, err = tryBootRetireOn(t, db, false, 2, 2)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "a start without version 1 before it retires: %v", err)

	_, err = second.inst.RetireVersion(ctx, 1, engine.RetireOptions{Drop: true})
	require.NoError(t, err)
	versions, err := second.ac.Store.ListSecretVersions(ctx)
	require.NoError(t, err)
	require.Len(t, versions, 2)
	assert.NotNil(t, versions[0].RetiredAt, "version 1 is retired")
	assert.Nil(t, versions[1].RetiredAt)
	events := second.rec.Audit.OfType(telemetry.AuditSecretRetired)
	require.Len(t, events, 1)
	assert.EqualValues(t, 3, events[0].Metadata["sessions"])
	left, err := second.inst.VersionUsage(ctx, 1)
	require.NoError(t, err)
	for _, c := range left.Sealed {
		assert.Zero(t, c.Count, c.Owner)
	}
	for _, c := range left.Hashed {
		assert.Zero(t, c.Count, c.Owner)
	}
	for _, r := range left.Rows {
		assert.Zero(t, r.Count, r.Table)
	}

	// Without version 1.
	third := bootRetireOn(t, db, false, 2, 2)
	_, pendingCtx := third.pendingSignIn(t, "ada@example.com")
	challenge, err := third.plugin.Challenge(pendingCtx)
	require.NoError(t, err)
	assert.Equal(t, []twofactor.ChallengeMethod{{Method: twofactor.MethodTOTP}}, challenge.Methods, "Ada's recovery codes were dropped")
	_, err = third.plugin.Verify(pendingCtx, twofactor.VerifyRequest{Method: twofactor.MethodTOTP, Code: nextTOTP(adaSecret)})
	assert.NoError(t, err, "Ada's TOTP secret opens")

	token, err := third.oauth.AccessToken(actingFor(ctx, grace), oauth.AccessTokenRequest{Provider: "google"})
	require.NoError(t, err)
	assert.Equal(t, "grace-access", token.AccessToken, "Grace's token opens")
	graceSessions, err := third.ac.Store.ListSessionsForUser(ctx, grace)
	require.NoError(t, err)
	require.Len(t, graceSessions, 1)
	assert.Equal(t, models.SessionRevoked, graceSessions[0].State)
	assert.Equal(t, engine.RevokeReasonKeyVersionRetired, graceSessions[0].RevokedReason)

	_, err = third.passwords.SignIn(ctx, emailpassword.EmailAndPasswordCredentials{Email: "bob@example.com", Password: password})
	assert.True(t, errs.IsCode(err, emailpassword.ErrorCodeInvalidCredentials), "Bob's password was dropped: %v", err)
	_, err = third.passwords.ResetPassword(ctx, emailpassword.ResetPasswordRequest{Token: oldLink.Token, Password: "a brand new staple"})
	assert.Error(t, err, "the link under version 1 was dropped")
	_, err = third.passwords.RequestPasswordReset(ctx, emailpassword.ResetRequest{Email: "bob@example.com"})
	require.NoError(t, err)
	link := third.mail.to(t, core.MailPasswordReset, "bob@example.com")
	_, err = third.passwords.ResetPassword(ctx, emailpassword.ResetPasswordRequest{Token: link.Token, Password: "a brand new staple"})
	require.NoError(t, err)
	_, err = third.passwords.SignIn(ctx, emailpassword.EmailAndPasswordCredentials{Email: "bob@example.com", Password: "a brand new staple"})
	assert.NoError(t, err, "the reset restored Bob's credential account")
}
