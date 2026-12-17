package plugins_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/plugins/oauth"
	"github.com/go-behemoth/behemoth/plugins/twofactor"
	"github.com/go-behemoth/behemoth/plugins/twofactor/totp"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// versionSecrets are the versions of the master secret in these tests.
// Version 1 is bootTwoFactor's.
var versionSecrets = map[int]string{1: strings.Repeat("2f", 32), 2: strings.Repeat("3e", 32)}

// secretsAt gives an app the versions in held, with current as the one it
// seals and hashes under.
func secretsAt(current int, held ...int) func(*engine.BootConfig) {
	return func(cfg *engine.BootConfig) {
		secrets := map[int]string{}
		for _, v := range held {
			secrets[v] = versionSecrets[v]
		}
		cfg.Crypto.Secrets = crypto.StaticSecretSource{Secrets: secrets, Current: current}
	}
}

// secretsLosing is secretsAt for a start without the versions in lost,
// which secret_versions records and which aren't retired, as when their
// secret is lost (BootConfig.AllowMissingSecretVersions).
func secretsLosing(lost []int, current int, held ...int) func(*engine.BootConfig) {
	return func(cfg *engine.BootConfig) {
		secretsAt(current, held...)(cfg)
		cfg.AllowMissingSecretVersions = lost
	}
}

// After a rotation to version 2, the two-factor plugin moves the TOTP
// secrets, set up and pending, to version 2, and counts and drops the
// recovery codes under version 1 that aren't used. Then, on an app without
// version 1, a user passes the second step with TOTP, and another finishes
// the setup they started.
func TestTwoFactorMovesItsValuesOffAVersion(t *testing.T) {
	ctx := context.Background()
	opts := twofactor.Options{Issuer: "Example"}
	first := bootTwoFactor(t, opts, nil)
	_, adaCtx, _ := first.signedIn(t, "ada@example.com")
	adaSecret, confirmed := first.enableTOTP(t, adaCtx)
	_, err := first.db.Exec("UPDATE two_factor_recovery_codes SET used_at = ? WHERE id = (SELECT MIN(id) FROM two_factor_recovery_codes)", time.Now())
	require.NoError(t, err)
	_, bobCtx, _ := first.signedIn(t, "bob@example.com")
	enrollment, err := first.plugin.Enroll(bobCtx, twofactor.EnrollRequest{Method: twofactor.MethodTOTP})
	require.NoError(t, err)
	bobSecret, err := totp.DecodeSecret(enrollment.Secret)
	require.NoError(t, err)

	second, err := bootTwoFactorOn(t, first.db, false, opts, secretsAt(2, 1, 2))
	require.NoError(t, err)
	assert.Equal(t, []string{"twofactor.totp_secret"}, second.plugin.SealPurposes())

	counts, err := second.plugin.CountHashed(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, []store.VersionCount{{Table: twofactor.RecoveryCodeTable, Column: "code_hash", Count: len(confirmed.RecoveryCodes) - 1}}, counts,
		"the codes that aren't used")

	dry, err := second.plugin.Reseal(ctx, 1, store.ResealOptions{DryRun: true})
	require.NoError(t, err)
	assert.Equal(t, store.ResealReport{Left: 2}, dry, "Ada's secret and Bob's pending one")
	report, err := second.plugin.Reseal(ctx, 1, store.ResealOptions{})
	require.NoError(t, err)
	assert.Equal(t, store.ResealReport{Resealed: 2}, report)
	assert.Equal(t, 2, second.rows(t, twofactor.MethodTable, "secret LIKE 'v2:%' OR pending_secret LIKE 'v2:%'"))

	require.NoError(t, second.plugin.DropHashed(ctx, 1))
	assert.Equal(t, 1, second.rows(t, twofactor.RecoveryCodeTable, "key_version = 1"), "the used code stays")
	counts, err = second.plugin.CountHashed(ctx, 1)
	require.NoError(t, err)
	assert.Zero(t, counts[0].Count)

	// Sign-in on the second app moves both passwords to version 2.
	second.pendingSignIn(t, "ada@example.com")
	second.signIn(t, "bob@example.com")
	_, err = second.inst.RetireVersion(ctx, 1, engine.RetireOptions{Drop: true}) // the sessions under version 1
	require.NoError(t, err)

	third, err := bootTwoFactorOn(t, first.db, false, opts, secretsAt(2, 2))
	require.NoError(t, err)
	_, pendingCtx := third.pendingSignIn(t, "ada@example.com")
	challenge, err := third.plugin.Challenge(pendingCtx)
	require.NoError(t, err)
	assert.Equal(t, []twofactor.ChallengeMethod{{Method: twofactor.MethodTOTP}}, challenge.Methods, "no recovery code is left")
	_, err = third.plugin.Verify(pendingCtx, twofactor.VerifyRequest{Method: twofactor.MethodTOTP, Code: nextTOTP(adaSecret)})
	assert.NoError(t, err, "Ada's secret opens without version 1")

	bobAgain := third.signIn(t, "bob@example.com")
	_, err = third.plugin.Confirm(bobAgain, twofactor.ConfirmRequest{Method: twofactor.MethodTOTP, Code: totp.Code(bobSecret, time.Now())})
	assert.NoError(t, err, "Bob's pending secret opens without version 1")
}

// The email and password plugin counts the password hashes under a version,
// and drops them with their credential accounts. Sign-in then answers that
// user as it answers a wrong password. Both need a hasher that names the
// version of its hashes.
func TestEmailPasswordCountsAndDropsTheHashesOfAVersion(t *testing.T) {
	ctx := context.Background()
	opts := twofactor.Options{Issuer: "Example"}
	first := bootTwoFactor(t, opts, nil)
	first.signedIn(t, "ada@example.com") // hashed under version 1
	second, err := bootTwoFactorOn(t, first.db, false, opts, secretsAt(2, 1, 2))
	require.NoError(t, err)
	_, err = second.passwords.SignUp(ctx, behemoth.M{"email": "bob@example.com", "password": password}) // under version 2
	require.NoError(t, err)

	count := func(version int) int {
		t.Helper()
		counts, err := second.passwords.CountHashed(ctx, version)
		require.NoError(t, err)
		require.Len(t, counts, 1)
		assert.Equal(t, models.AccountTable, counts[0].Table)
		assert.Equal(t, models.AccountPasswordHash, counts[0].Column)
		return counts[0].Count
	}
	assert.Equal(t, 1, count(1))
	assert.Equal(t, 1, count(2))

	require.NoError(t, second.passwords.DropHashed(ctx, 1))
	assert.Zero(t, count(1))
	assert.Equal(t, 1, count(2))
	_, err = second.passwords.SignIn(ctx, emailpassword.EmailAndPasswordCredentials{Email: "ada@example.com", Password: password})
	assert.True(t, errs.IsCode(err, emailpassword.ErrorCodeInvalidCredentials), "%v", err)
	second.signIn(t, "bob@example.com")

	second.ac.Crypto.Passwords = struct{ crypto.PasswordHasher }{second.ac.Crypto.Passwords}
	_, err = second.passwords.CountHashed(ctx, 2)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "a hasher that doesn't name its versions: %v", err)
	err = second.passwords.DropHashed(ctx, 2)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
	assert.Equal(t, 1, second.rows(t, models.AccountTable, "provider_id = 'credential'"), "nothing is dropped")
}

// Instance.Reseal moves every owner's values off version 1: the store's
// provider tokens, then the two-factor plugin's TOTP secret. It records
// the counts, and a second run has nothing left to move. An app without
// version 1 then opens both.
func TestInstanceResealMovesEveryOwnersValues(t *testing.T) {
	ctx := context.Background()
	opts := twofactor.Options{Issuer: "Example"}
	first := bootTwoFactor(t, opts, nil)
	ada, adaCtx, _ := first.signedIn(t, "ada@example.com")
	adaSecret, _ := first.enableTOTP(t, adaCtx)
	require.NoError(t, first.ac.Store.CreateAccount(ctx, &models.Account{UserID: ada.ID, ProviderID: "github", AccountID: "gh-ada",
		AccessToken: "access", RefreshToken: "refresh"}))

	second, err := bootTwoFactorOn(t, first.db, false, opts, secretsAt(2, 1, 2))
	require.NoError(t, err)
	dry, err := second.inst.Reseal(ctx, 1, store.ResealOptions{DryRun: true})
	require.NoError(t, err)
	assert.Equal(t, store.ResealReport{Left: 3}, dry)
	report, err := second.inst.Reseal(ctx, 1, store.ResealOptions{})
	require.NoError(t, err)
	assert.Equal(t, store.ResealReport{Resealed: 3}, report, "the two provider tokens and the TOTP secret")
	again, err := second.inst.Reseal(ctx, 1, store.ResealOptions{})
	require.NoError(t, err)
	assert.Equal(t, store.ResealReport{}, again)
	events := second.rec.Audit.OfType(telemetry.AuditSecretResealed)
	require.Len(t, events, 2, "no event for the dry run")
	assert.EqualValues(t, 3, events[0].Metadata["resealed"])
	assert.EqualValues(t, 0, events[1].Metadata["resealed"])
	second.pendingSignIn(t, "ada@example.com")                                   // moves the password to version 2
	_, err = second.inst.RetireVersion(ctx, 1, engine.RetireOptions{Drop: true}) // the sessions under version 1
	require.NoError(t, err)

	third, err := bootTwoFactorOn(t, first.db, false, opts, secretsAt(2, 2))
	require.NoError(t, err)
	account, err := third.ac.Store.FindAccount(ctx, "github", "gh-ada")
	require.NoError(t, err)
	assert.Equal(t, "access", account.AccessToken)
	assert.Equal(t, "refresh", account.RefreshToken)
	_, pendingCtx := third.pendingSignIn(t, "ada@example.com")
	_, err = third.plugin.Verify(pendingCtx, twofactor.VerifyRequest{Method: twofactor.MethodTOTP, Code: nextTOTP(adaSecret)})
	assert.NoError(t, err, "the TOTP secret opens without version 1")
}

// Instance.VersionUsage counts what depends on version 1 in every owner:
// the store's provider tokens, the TOTP secret, the password hash, the
// recovery codes, and the session. After a reseal, only the sealed values
// have moved, and the current version counts them.
func TestInstanceVersionUsageCountsEveryOwner(t *testing.T) {
	ctx := context.Background()
	opts := twofactor.Options{Issuer: "Example"}
	first := bootTwoFactor(t, opts, nil)
	ada, adaCtx, _ := first.signedIn(t, "ada@example.com")
	_, confirmed := first.enableTOTP(t, adaCtx)
	require.NoError(t, first.ac.Store.CreateAccount(ctx, &models.Account{UserID: ada.ID, ProviderID: "github", AccountID: "gh-ada",
		AccessToken: "access", RefreshToken: "refresh"}))

	second, err := bootTwoFactorOn(t, first.db, false, opts, secretsAt(2, 1, 2))
	require.NoError(t, err)
	usage, err := second.inst.VersionUsage(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, 1, usage.Version)
	assert.Equal(t, 2, usage.Current)
	assert.True(t, usage.Held)
	sealed := []engine.OwnerCount{{Owner: "", Count: 2}, {Owner: twofactor.PluginName, Count: 1}}
	assert.Equal(t, sealed, usage.Sealed, "the two provider tokens, then the TOTP secret")
	hashed := []engine.HashedCount{
		{Owner: emailpassword.PluginName, VersionCount: store.VersionCount{Table: models.AccountTable, Column: models.AccountPasswordHash, Count: 1}},
		{Owner: twofactor.PluginName, VersionCount: store.VersionCount{Table: twofactor.RecoveryCodeTable, Column: "code_hash", Count: len(confirmed.RecoveryCodes)}},
	}
	assert.Equal(t, hashed, usage.Hashed, "emailpassword booted first")
	require.Len(t, usage.Rows, 3)
	assert.Equal(t, models.SessionTable, usage.Rows[0].Table)
	assert.Positive(t, usage.Rows[0].Count, "Ada's session")
	assert.False(t, usage.Rows[0].LastExpiresAt.IsZero())

	_, err = second.inst.Reseal(ctx, 1, store.ResealOptions{})
	require.NoError(t, err)
	after, err := second.inst.VersionUsage(ctx, 1)
	require.NoError(t, err)
	assert.Equal(t, []engine.OwnerCount{{Owner: "", Count: 0}, {Owner: twofactor.PluginName, Count: 0}}, after.Sealed)
	assert.Equal(t, hashed, after.Hashed, "a hash doesn't move")
	assert.Equal(t, usage.Rows, after.Rows)
	current, err := second.inst.VersionUsage(ctx, 2)
	require.NoError(t, err)
	assert.Equal(t, sealed, current.Sealed, "the sealed values are under version 2 now")
}

// The OAuth plugin lists the purpose of its PKCE verifiers, and moves
// nothing: a verifier expires with its state token.
func TestOAuthListsItsSealPurpose(t *testing.T) {
	p := oauth.New(oauth.Options{})
	assert.Equal(t, []string{"oauth.pkce_verifier"}, p.SealPurposes())
	report, err := p.Reseal(context.Background(), 1, store.ResealOptions{})
	require.NoError(t, err)
	assert.Equal(t, store.ResealReport{}, report)
}

// The methods that read the plugin's tables refuse before Init.
func TestKeyVersionMethodsNeedABootedPlugin(t *testing.T) {
	ctx := context.Background()
	tf := twofactor.New(twofactor.Options{Issuer: "Example"})
	_, err := tf.Reseal(ctx, 1, store.ResealOptions{})
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
	_, err = tf.CountHashed(ctx, 1)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
	assert.True(t, errs.IsCategory(tf.DropHashed(ctx, 1), errs.CategoryConfiguration))

	ep := emailpassword.New(emailpassword.Options{})
	_, err = ep.CountHashed(ctx, 1)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
	assert.True(t, errs.IsCategory(ep.DropHashed(ctx, 1), errs.CategoryConfiguration))
}
