package lab_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/tests/lab"
)

const day = 24 * time.Hour

// TestSixWeeks follows two users for six weeks. One uses the application every
// day and stays signed in. The other doesn't come back: the session expires
// after 7 days, and its row is purged 30 days later.
func TestSixWeeks(t *testing.T) {
	lab.Bubble(t, func(l *lab.Lab) {
		daily, ada := l.SignedIn()
		away, bob := l.SignedIn()
		kept := away.Copy() // the token, which the browser drops when it expires
		service := l.Service()
		active := func() any { return service.Introspect(kept).MustBeDone().Body["active"] }

		for range 6 {
			l.Pass(day)
			daily.MustBe(ada)
		}
		l.Pass(day - time.Second)
		assert.Equal(l, true, active(), "a second before its 7 days are over")
		l.Pass(2 * time.Second)
		assert.Equal(l, false, active(), "a second after")
		away.Session().MustBeRefused("session_missing")
		kept.Session().MustBeRefused("session_expired")

		for range 29 {
			l.Pass(day)
			daily.MustBe(ada)
		}
		kept.Session().MustBeRefused("session_expired")
		l.Pass(day + time.Hour) // the purge runs every hour
		kept.Session().MustBeRefused("session_invalid")

		for range 5 {
			l.Pass(day)
			daily.MustBe(ada)
		}
		away.SignIn(bob).MustBeDone()
		away.MustBe(bob)
	})
}

// TestLifetimes uses everything that expires a second before its end, when it
// has to work, and a second after, when it has to be refused. The lifetimes are
// the defaults that docs/api names.
func TestLifetimes(t *testing.T) {
	lab.Bubble(t, func(l *lab.Lab) {
		checkLifetimes(l)
		checkJWTLifetime(l)
		checkReservedAddress(l)
	})
}

// use uses something that a case of checkLifetimes was given.
type use = func() *lab.Answer

func checkLifetimes(l *lab.Lab) {
	for _, tc := range []struct {
		name     string
		lifetime time.Duration
		refused  string
		give     func() use
	}{
		{"a session", 7 * day, "session_expired", func() use {
			c, _ := l.SignedIn()
			return c.Copy().Session
		}},
		{"a session that waits for the second factor", 10 * time.Minute, "session_expired", func() use {
			u := withTOTP(l)
			c := l.Client()
			c.SignIn(u).MustBeDone()
			c = c.Copy()
			return func() *lab.Answer { return c.FinishSignIn(lab.TOTP, u.TOTPCode()) }
		}},
		{"a fresh session", 15 * time.Minute, "session_not_fresh", func() use {
			c, _ := l.SignedIn()
			return func() *lab.Answer { return c.BeginOAuthLink(lab.Acme) }
		}},
		{"a password reset link", time.Hour, "invalid_reset_token", func() use {
			c, u := l.Client(), l.SignUp()
			c.RequestPasswordReset(u).MustBeDone()
			link := lasting(l, c.Mail(u, lab.MailPasswordReset), time.Hour)
			return func() *lab.Answer { return c.ResetPassword(u, link, lab.NewPassword()) }
		}},
		{"a magic link", 15 * time.Minute, "invalid_magic_link", func() use {
			c, u := l.Client(), l.SignUp()
			c.RequestMagicLink(u).MustBeDone()
			link := lasting(l, c.Mail(u, lab.MailMagicLink), 15*time.Minute)
			return func() *lab.Answer { return c.FollowMagicLink(u, link) }
		}},
		{"a verification link", day, "invalid_verification_link", func() use {
			c, u := l.Client(), l.SignUp()
			link := lasting(l, c.Mail(u, lab.MailVerification), day)
			return func() *lab.Answer { return c.VerifyEmail(link) }
		}},
		{"the link that confirms an email change", time.Hour, "invalid_email_change_link", func() use {
			c, u := l.SignedIn()
			wanted := "new-" + u.Email
			c.RequestEmailChange(wanted).MustBeDone()
			link := lasting(l, c.MessageTo(wanted, lab.MailEmailChange), time.Hour)
			return func() *lab.Answer { return c.ConfirmEmailChange(u, link) }
		}},
		{"the link that reverts an email change", 3 * day, "invalid_email_change_link", func() use {
			c, u := l.SignedIn()
			old, wanted := u.Email, "new-"+u.Email
			c.RequestEmailChange(wanted).MustBeDone()
			notice := lasting(l, c.MessageTo(old, lab.MailChangeNotice), 3*day)
			c.ConfirmEmailChange(u, c.MessageTo(wanted, lab.MailEmailChange)).MustBeDone()
			return func() *lab.Answer { return c.RevertEmailChange(u, notice) }
		}},
		{"a code that adds a number", 5 * time.Minute, "invalid_phone_code", func() use {
			c, u := l.SignedIn()
			number := l.NewPhone()
			c.SendPhoneCode(number).MustBeDone()
			code := lasting(l, c.MessageTo(number, lab.SMSVerification), 5*time.Minute)
			return func() *lab.Answer { return c.ConfirmPhone(u, code) }
		}},
		{"a code that signs in", 5 * time.Minute, "invalid_phone_code", func() use {
			c, u := l.Client(), withPhone(l)
			c.SendPhoneCode(u.Phone).MustBeDone()
			code := lasting(l, c.MessageTo(u.Phone, lab.SMSSignIn), 5*time.Minute)
			return func() *lab.Answer { return c.SignInByPhoneCode(u, code) }
		}},
		{"a code that resets a password", 5 * time.Minute, "invalid_phone_code", func() use {
			c, u := l.Client(), withPhone(l)
			c.RequestPhoneReset(u).MustBeDone()
			code := lasting(l, c.MessageTo(u.Phone, lab.SMSPasswordReset), 5*time.Minute)
			return func() *lab.Answer { return c.ResetPasswordByPhone(u, code, lab.NewPassword()) }
		}},
		{"a code that turns a second factor on", 5 * time.Minute, "invalid_two_factor_code", func() use {
			c, u := l.SignedIn()
			number := l.NewPhone()
			c.EnrollTwoFactor(u, lab.SMSCode, number).MustBeDone()
			code := lasting(l, c.MessageTo(number, lab.SMSTwoFactorSetup), 5*time.Minute)
			return func() *lab.Answer { return c.ConfirmTwoFactor(u, lab.SMSCode, code.Code) }
		}},
		{"a code of the second factor", 5 * time.Minute, "invalid_two_factor_code", func() use {
			c, u := l.SignedIn()
			c.EnrollTwoFactor(u, lab.EmailCode, "").MustBeDone()
			c.ConfirmTwoFactor(u, lab.EmailCode, c.Mail(u, lab.MailTwoFactorSetup).Code).MustBeDone()
			c = l.Client()
			c.SignIn(u).MustBeDone()
			c.SendTwoFactorCode(lab.EmailCode).MustBeDone()
			code := lasting(l, c.Mail(u, lab.MailTwoFactorCode), 5*time.Minute)
			return func() *lab.Answer { return c.FinishSignIn(lab.EmailCode, code.Code) }
		}},
		{"a sign-in at a provider", 10 * time.Minute, "invalid_oauth_callback", func() use {
			c, u := l.Client(), l.NewUser()
			u.Password = ""
			callback := c.Approve(lab.Acme, c.BeginOAuth(lab.Acme).MustBeDone(), lab.Identity{Subject: u.Email, Email: u.Email})
			return func() *lab.Answer { return c.CompleteOAuth(u, lab.Acme, callback) }
		}},
	} {
		l.Logf("%s, at %s", tc.name, time.Now().Format(time.DateTime)) // names the case when a step fails
		early, late := tc.give(), tc.give()
		l.Pass(tc.lifetime - time.Second)
		if a := early(); !a.Done() {
			l.Errorf("%s, a second before its end: %s", tc.name, a)
		}
		l.Pass(2 * time.Second)
		if a := late(); a.Code != tc.refused {
			l.Errorf("%s, a second after its end: %s, want %s", tc.name, a, tc.refused)
		}
	}
}

// checkJWTLifetime checks that a service which verifies a JWT accepts it for 15
// minutes.
func checkJWTLifetime(l *lab.Lab) {
	c, u := l.SignedIn()
	token := c.SessionToken().MustBeDone().Text("token")
	l.Pass(15*time.Minute - time.Second)
	id, err := l.VerifyJWT(token)
	require.NoError(l, err)
	assert.Equal(l, u.ID, id)
	l.Pass(2 * time.Second)
	_, err = l.VerifyJWT(token)
	assert.ErrorContains(l, err, "expired")
}

// checkReservedAddress checks that nobody can take the old address of a changed
// account while its owner can still revert the change, and that it is free
// after that.
func checkReservedAddress(l *lab.Lab) {
	c, u := l.SignedIn()
	old, wanted := u.Email, "new-"+u.Email
	c.RequestEmailChange(wanted).MustBeDone()
	c.ConfirmEmailChange(u, c.MessageTo(wanted, lab.MailEmailChange)).MustBeDone()

	other := l.NewUser()
	other.Email = old
	l.Pass(3*day - time.Second)
	l.Client().SignUp(other).MustBeRefused("email_taken")
	l.Pass(2 * time.Second)
	l.Client().SignUp(other).MustBeDone()
}

// TestProviderTimes checks how long Behemoth relies on what it read from a
// provider.
func TestProviderTimes(t *testing.T) {
	lab.Bubble(t, func(l *lab.Lab) {
		checkProviderKeys(l)
		checkDiscovery(l)
		checkRefresh(l)
	})
}

// checkProviderKeys checks how long Behemoth trusts a key that a provider has
// withdrawn: until the hour of its cached key set is over. A new key works at
// once, because the token that names it makes Behemoth fetch the set again.
func checkProviderKeys(l *lab.Lab) {
	signIn := func() *lab.Answer {
		u := l.NewUser()
		u.Password = ""
		return l.Client().SignInAt(u, lab.Acme, lab.Identity{Subject: u.Email, Email: u.Email})
	}
	signIn().MustBeDone()
	require.Equal(l, 1, l.Asked(lab.Acme, "/jwks"))
	l.PublishNewKey(lab.Acme)
	l.Pass(time.Hour - time.Second)
	signIn().MustBeDone()
	require.Equal(l, 1, l.Asked(lab.Acme, "/jwks"))
	l.Pass(2 * time.Second)
	signIn().MustBeRefused("invalid_oauth_callback")

	l.UseNewKey(lab.Acme)
	signIn().MustBeDone()
	l.Pass(10 * time.Minute)
	l.PublishNewKey(lab.Acme)
	l.UseNewKey(lab.Acme)
	signIn().MustBeDone()
}

// checkDiscovery checks that Behemoth reads a provider's discovery document
// again after a day.
func checkDiscovery(l *lab.Lab) {
	begin := func() (asked int) {
		l.Client().BeginOAuth(lab.Globex).MustBeDone()
		return l.Asked(lab.Globex, "/.well-known/openid-configuration")
	}
	assert.Equal(l, 1, begin())
	l.Pass(day - time.Second)
	assert.Equal(l, 1, begin())
	l.Pass(2 * time.Second)
	assert.Equal(l, 2, begin())
}

// checkRefresh checks that the application gets the stored access token of a
// provider until the last minute of its hour, and a new one from then on.
func checkRefresh(l *lab.Lab) {
	c, u := l.SignedIn()
	who := lab.Identity{Subject: u.Email, Email: u.Email}
	c.LinkAt(lab.Globex, who).MustBeDone()
	get := func() string {
		token, err := l.AccessToken(u, lab.Globex, who)
		require.NoError(l, err)
		return token
	}
	first := get()
	l.Pass(59*time.Minute - time.Second)
	assert.Equal(l, first, get())
	l.Pass(2 * time.Second)
	assert.NotEqual(l, first, get())
}

// lasting checks that a message names the lifetime that the docs do, and
// returns it.
func lasting(l *lab.Lab, message lab.Message, lifetime time.Duration) lab.Message {
	l.Helper()
	assert.WithinDuration(l, time.Now().Add(lifetime), message.ExpiresAt, time.Second)
	return message
}

// withPhone returns a new user with a phone number.
func withPhone(l *lab.Lab) *lab.User {
	l.Helper()
	c, u := l.SignedIn()
	number := l.NewPhone()
	c.SendPhoneCode(number).MustBeDone()
	c.ConfirmPhone(u, c.MessageTo(number, lab.SMSVerification)).MustBeDone()
	return u
}

// withTOTP returns a new user with an authenticator app.
func withTOTP(l *lab.Lab) *lab.User {
	l.Helper()
	c, u := l.SignedIn()
	c.EnrollTwoFactor(u, lab.TOTP, "").MustBeDone()
	c.ConfirmTwoFactor(u, lab.TOTP, u.TOTPCode()).MustBeDone()
	return u
}
