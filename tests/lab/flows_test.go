package lab_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/tests/lab"
)

// TestFlows runs every flow of every plugin without a fault, to check that they
// work on every database and behind every router. Each part has users of its
// own. The plugins' own tests cover what each flow refuses, so the parts have
// only the refusals that depend on what the database stored.
func TestFlows(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		l.Part("password", passwordFlows)
		l.Part("password reset", passwordResetFlows)
		l.Part("username", usernameFlows)
		l.Part("magic link", magicLinkFlows)
		l.Part("email verification", emailVerificationFlows)
		l.Part("email change", emailChangeFlows)
		l.Part("phone number", phoneNumberFlows)
		l.Part("TOTP", totpFlows)
		l.Part("recovery codes", recoveryCodeFlows)
		l.Part("codes as second factor", codeFactorFlows)
		l.Part("OAuth", oauthFlows)
		l.Part("OAuth links", oauthLinkFlows)
		l.Part("sessions", sessionFlows)
		l.Part("deletion", deletionFlows)
		l.Part("webhooks", webhookFlows)
	})
}

func passwordFlows(l *lab.Lab) {
	c, u := l.SignedIn()
	c.MustBe(u)
	l.Client().SignUp(u).MustBeRefused("email_taken")
	l.Client().SignInWith(u, lab.NewPassword()).MustBeRefused("invalid_credentials")
	c.SignOut().MustBeDone()
	c.Session().MustBeRefused("session_missing") // the answer removed the cookie
	c.SignIn(u).MustBeDone()
	c.MustBe(u)
}

func passwordResetFlows(l *lab.Lab) {
	u := l.SignUp()
	phone, laptop := l.Client(), l.Client()
	phone.SignIn(u).MustBeDone()
	laptop.SignIn(u).MustBeDone()
	phone.RequestPasswordReset(u).MustBeDone()
	link := phone.Mail(u, lab.MailPasswordReset)
	before := u.Password
	phone.ResetPassword(u, link, lab.NewPassword()).MustBeDone()
	phone.Mail(u, lab.MailPasswordChanged)
	laptop.Session().MustBeRefused("session_revoked")
	laptop.SignInWith(u, before).MustBeRefused("invalid_credentials")
	laptop.SignIn(u).MustBeDone()

	// An address without an account gets the same answer, and no mail.
	phone.RequestPasswordReset(l.NewUser()).MustBeDone()
}

func usernameFlows(l *lab.Lab) {
	u := l.NewUser()
	u.Username = "ada_" + u.Email[:6]
	c := l.Client()
	assert.Equal(l, true, c.UsernameAvailable(u.Username).MustBeDone().Body["available"])
	c.SignUp(u).MustBeDone()
	assert.Equal(l, false, c.UsernameAvailable(u.Username).MustBeDone().Body["available"])
	c.SignInByUsername(u, "ADA_"+u.Username[4:]).MustBeDone()
	c.MustBe(u)

	other := l.NewUser()
	other.Username = u.Username
	l.Client().SignUp(other).MustBeRefused("username_taken")
}

func magicLinkFlows(l *lab.Lab) {
	u, c := l.SignUp(), l.Client()
	c.RequestMagicLink(u).MustBeDone()
	first := c.Mail(u, lab.MailMagicLink)
	c.RequestMagicLink(u).MustBeDone()
	second := c.Mail(u, lab.MailMagicLink)
	l.Client().FollowMagicLink(u, first).MustBeRefused("invalid_magic_link") // the second replaced it
	c.FollowMagicLink(u, second).MustBeDone()
	c.MustBe(u)
	l.Client().FollowMagicLink(u, second).MustBeRefused("invalid_magic_link")
}

func emailVerificationFlows(l *lab.Lab) {
	c, u := l.SignedIn()
	atSignUp := c.Mail(u, lab.MailVerification)
	c.SendVerification(u).MustBeDone()
	asked := c.Mail(u, lab.MailVerification)
	c.VerifyEmail(atSignUp).MustBeRefused("invalid_verification_link")
	c.VerifyEmail(asked).MustBeDone()
	user, _ := c.Session().MustBeDone().Body["user"].(map[string]any)
	assert.Equal(l, true, user["email_verified"])
}

func emailChangeFlows(l *lab.Lab) {
	c, u := l.SignedIn()
	old, wanted := u.Email, "new-"+u.Email
	c.RequestEmailChange(wanted).MustBeDone()
	notice := c.MessageTo(old, lab.MailChangeNotice)
	c.ConfirmEmailChange(u, c.MessageTo(wanted, lab.MailEmailChange)).MustBeDone()
	require.Equal(l, wanted, u.Email)
	c.MustBe(u) // a confirmed change leaves the sessions alone
	l.Client().SignIn(u).MustBeDone()

	// Nobody else can take the old address while the notice's link works.
	thief := l.NewUser()
	address := thief.Email
	thief.Email = old
	l.Client().SignUp(thief).MustBeRefused("email_taken")
	thief.Email = address

	c.RevertEmailChange(u, notice).MustBeDone()
	require.Equal(l, old, u.Email)
	c.Session().MustBeRefused("session_revoked")
	l.Client().SignIn(u).MustBeDone()
}

func phoneNumberFlows(l *lab.Lab) {
	c, u := l.SignedIn()
	number := l.NewPhone()
	c.SendPhoneCode(number).MustBeDone()
	c.ConfirmPhone(u, c.MessageTo(number, lab.SMSVerification)).MustBeDone()

	byCode := l.Client()
	byCode.SendPhoneCode(number).MustBeDone()
	code := byCode.MessageTo(number, lab.SMSSignIn)
	byCode.SignInByPhoneCode(u, code).MustBeDone()
	byCode.MustBe(u)
	l.Client().SignInByPhoneCode(u, code).MustBeRefused("invalid_phone_code")
	byPassword := l.Client()
	byPassword.SignInByPhone(u).MustBeDone()

	byPassword.RequestPhoneReset(u).MustBeDone()
	reset := byPassword.MessageTo(number, lab.SMSPasswordReset)
	byPassword.ResetPasswordByPhone(u, reset, lab.NewPassword()).MustBeDone()
	byCode.Session().MustBeRefused("session_revoked")
	l.Client().SignInByPhone(u).MustBeDone()
}

func totpFlows(l *lab.Lab) {
	c, u := l.SignedIn()
	other := l.Client()
	other.SignIn(u).MustBeDone()
	c.EnrollTwoFactor(u, lab.TOTP, "").MustBeDone()
	c.ConfirmTwoFactor(u, lab.TOTP, u.TOTPCode()).MustBeDone()
	c.MustBe(u)
	other.Session().MustBeRefused("session_revoked") // it began without the second factor

	c = l.Client()
	c.SignIn(u).MustBeDone()
	c.Challenge().MustBeDone()
	code := u.TOTPCode()
	c.FinishSignIn(lab.TOTP, code).MustBeDone()
	c.MustBe(u)

	replay := l.Client()
	replay.SignIn(u).MustBeDone()
	replay.FinishSignIn(lab.TOTP, code).MustBeRefused("invalid_two_factor_code")
	recovery := u.RecoveryCode()
	replay.FinishSignIn(lab.RecoveryCode, recovery).MustBeDone()

	again := l.Client()
	again.SignIn(u).MustBeDone()
	again.FinishSignIn(lab.RecoveryCode, recovery).MustBeRefused("invalid_two_factor_code")
	again.SignOut().MustBeDone() // cancels the sign-in

	c.DisableTwoFactor(u, lab.TOTP).MustBeDone()
	one := l.Client()
	one.SignIn(u).MustBeDone()
	one.MustBe(u)
}

// recoveryCodeFlows has a user of its own, since a user may try five second
// factors in 15 minutes.
func recoveryCodeFlows(l *lab.Lab) {
	c, u := l.SignedIn()
	c.EnrollTwoFactor(u, lab.TOTP, "").MustBeDone()
	c.ConfirmTwoFactor(u, lab.TOTP, u.TOTPCode()).MustBeDone()
	replaced := u.RecoveryCode()
	c.NewRecoveryCodes(u).MustBeDone()

	c = l.Client()
	c.SignIn(u).MustBeDone()
	c.FinishSignIn(lab.RecoveryCode, replaced).MustBeRefused("invalid_two_factor_code")
	c.FinishSignIn(lab.RecoveryCode, u.RecoveryCode()).MustBeDone()
	assert.EqualValues(l, 9, c.TwoFactor().MustBeDone().Body["recovery_codes_left"])
}

func codeFactorFlows(l *lab.Lab) {
	c, u := l.SignedIn()
	c.EnrollTwoFactor(u, lab.EmailCode, "").MustBeDone()
	c.ConfirmTwoFactor(u, lab.EmailCode, c.Mail(u, lab.MailTwoFactorSetup).Code).MustBeDone()
	c = l.Client()
	c.SignIn(u).MustBeDone()
	c.SendTwoFactorCode(lab.EmailCode).MustBeDone()
	c.FinishSignIn(lab.EmailCode, c.Mail(u, lab.MailTwoFactorCode).Code).MustBeDone()
	c.MustBe(u)
	require.NoError(l, l.ResetTwoFactor(u))
	c = l.Client()
	c.SignIn(u).MustBeDone()
	c.MustBe(u)

	// A magic link proves the mailbox, so a code to it proves nothing more. This
	// user is another one, since a user gets three codes in 15 minutes.
	c, u = l.SignedIn()
	number := l.NewPhone()
	c.EnrollTwoFactor(u, lab.SMSCode, number).MustBeDone()
	c.ConfirmTwoFactor(u, lab.SMSCode, c.MessageTo(number, lab.SMSTwoFactorSetup).Code).MustBeDone()
	c.EnrollTwoFactor(u, lab.EmailCode, "").MustBeDone()
	c.ConfirmTwoFactor(u, lab.EmailCode, c.Mail(u, lab.MailTwoFactorSetup).Code).MustBeDone()
	c = l.Client()
	c.RequestMagicLink(u).MustBeDone()
	c.FollowMagicLink(u, c.Mail(u, lab.MailMagicLink)).MustBeDone()
	c.SendTwoFactorCode(lab.EmailCode).MustBeRefused("two_factor_method_unavailable")
	c.SendTwoFactorCode(lab.SMSCode).MustBeDone()
	c.FinishSignIn(lab.SMSCode, c.MessageTo(number, lab.SMSTwoFactorCode).Code).MustBeDone()
	c.MustBe(u)
}

func oauthFlows(l *lab.Lab) {
	// A sign-in at a provider creates the user, and the next one finds them.
	u := l.NewUser()
	u.Password = ""
	who := lab.Identity{Subject: "acme-" + u.Email, Email: u.Email}
	l.Client().SignInAt(u, lab.Acme, who).MustBeDone()
	c := l.Client()
	begun := c.BeginOAuth(lab.Acme).MustBeDone()
	callback := c.Approve(lab.Acme, begun, who)
	l.Client().CompleteOAuth(u, lab.Acme, callback).MustBeRefused("invalid_oauth_callback") // another browser
	c.CompleteOAuth(u, lab.Acme, callback).MustBeDone()
	c.MustBe(u)
	assert.Equal(l, lab.Acme, c.OAuthAccounts())

	// Acme's tokens expire within a minute, so each call refreshes them.
	first, err := l.AccessToken(u, lab.Acme, who)
	require.NoError(l, err)
	second, err := l.AccessToken(u, lab.Acme, who)
	require.NoError(l, err)
	assert.NotEqual(l, first, second)

	// The user has no password: the account at Acme is their only way in.
	c.UnlinkOAuth(lab.Acme).MustBeRefused("last_sign_in_method")
	c.RequestPasswordReset(u).MustBeDone()
	c.ResetPassword(u, c.Mail(u, lab.MailPasswordReset), lab.NewPassword()).MustBeDone()
	c.SignIn(u).MustBeDone()
	revoked := l.Revocations(lab.Acme)
	c.UnlinkOAuth(lab.Acme).MustBeDone()
	assert.Equal(l, revoked+1, l.Revocations(lab.Acme))
	assert.Empty(l, c.OAuthAccounts())
}

func oauthLinkFlows(l *lab.Lab) {
	c, u := l.SignedIn()
	atAcme := lab.Identity{Subject: "acme-" + u.Email, Email: u.Email}
	atGlobex := lab.Identity{Subject: "globex-" + u.Email, Email: u.Email}

	// The user has not verified the address, so Globex can't link by it. Acme never may.
	l.Client().SignInAt(u, lab.Globex, atGlobex).MustBeRefused("account_not_linked")
	l.Client().SignInAt(u, lab.Acme, atAcme).MustBeRefused("account_not_linked")
	c.LinkAt(lab.Acme, atAcme).MustBeDone()
	c.VerifyEmail(c.Mail(u, lab.MailVerification)).MustBeDone()
	l.Client().SignInAt(u, lab.Globex, atGlobex).MustBeDone() // both sides verified it now
	assert.Equal(l, lab.Acme+","+lab.Globex, c.OAuthAccounts())
	token, err := l.AccessToken(u, lab.Globex, atGlobex)
	require.NoError(l, err)
	again, err := l.AccessToken(u, lab.Globex, atGlobex)
	require.NoError(l, err)
	assert.Equal(l, token, again, "Globex's token is valid for an hour")

	// An account at a provider belongs to one user.
	other, _ := l.SignedIn()
	other.LinkAt(lab.Acme, atAcme).MustBeRefused("provider_account_taken")
}

func sessionFlows(l *lab.Lab) {
	c, u := l.SignedIn()
	jwt := c.SessionToken().MustBeDone()
	assert.NotEmpty(l, jwt.Text("token"))
	assert.NotEmpty(l, c.KeySet().MustBeDone().Body["keys"])

	service := l.Service()
	assert.Equal(l, true, service.Introspect(c).MustBeDone().Body["active"])
	gone := l.Client()
	gone.SignIn(u).MustBeDone()
	assert.Equal(l, true, service.Introspect(gone).MustBeDone().Body["active"])
}

func deletionFlows(l *lab.Lab) {
	// A user with a row in as many tables as there are.
	c, u := l.SignedIn()
	number := l.NewPhone()
	c.SendPhoneCode(number).MustBeDone()
	c.ConfirmPhone(u, c.MessageTo(number, lab.SMSVerification)).MustBeDone()
	who := lab.Identity{Subject: "acme-" + u.Email, Email: u.Email}
	c.LinkAt(lab.Acme, who).MustBeDone()
	c.EnrollTwoFactor(u, lab.TOTP, "").MustBeDone()
	c.ConfirmTwoFactor(u, lab.TOTP, u.TOTPCode()).MustBeDone()
	c.RequestPasswordReset(u).MustBeDone()
	link := c.Mail(u, lab.MailPasswordReset)

	require.NoError(l, l.DeleteUser(u))
	c.Session().MustBeRefused("session_invalid")
	c.ResetPassword(u, link, lab.NewPassword()).MustBeRefused("invalid_reset_token")

	// Everything that was theirs is free again.
	again := l.NewUser()
	again.Email, again.Password = u.Email, lab.NewPassword()
	u.Email = "deleted-" + u.Email
	l.Client().SignUp(again).MustBeDone()
	c = l.Client()
	c.SignIn(again).MustBeDone()
	c.MustBe(again)
	c.SendPhoneCode(number).MustBeDone()
	c.ConfirmPhone(again, c.MessageTo(number, lab.SMSVerification)).MustBeDone()
	c.LinkAt(lab.Acme, who).MustBeDone()
}

func webhookFlows(l *lab.Lab) {
	u := l.SignUp()
	created := l.Event(hooks.HookUserCreated, u)
	assert.Equal(l, u.Email, created.Data["user"].(map[string]any)["email"])
	l.Client().SignInWith(u, lab.NewPassword()).MustBeRefused("invalid_credentials")
	l.Event(hooks.HookSignInFailed, u)
	require.NoError(l, l.DeleteUser(u))
	l.Event(hooks.HookUserDeleted, u)

	// The receiver of the callout decides who may sign up.
	blocked := l.NewUser()
	blocked.Email = blocked.Email[:10] + "@" + lab.BlockedDomain
	l.Client().SignUp(blocked).MustBeRefused(lab.BlockedCode)
}
