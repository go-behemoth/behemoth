package lab_test

import (
	"testing"
	"time"

	"github.com/go-behemoth/behemoth/tests/lab"
)

// repeated is a request that reaches Behemoth twice, with the client it is from.
type repeated struct {
	name   string
	client *lab.Client
	send   func(c *lab.Client) *lab.Answer
	again  string // the code of the refusal once the request has been done, or empty when it works each time
	check  func() // ends the test unless the change is there, or is nil

	// other is another sign-in of the same user, in which the same code must not
	// work either, or nil.
	other *lab.Client
}

// repeats prepares one request of each kind that uses something up or creates a
// user, and some that work each time.
func repeats(l *lab.Lab) []repeated {
	l.Helper()
	in, _ := l.SignedIn()
	out, _ := l.SignedIn()
	fresh, returning := l.NewUser(), l.SignUp()

	magic := l.SignUp()
	l.Client().RequestMagicLink(magic).MustBeDone()
	magicLink := l.Client().Mail(magic, lab.MailMagicLink)

	verified := l.SignUp() // which sends the link
	verification := l.Client().Mail(verified, lab.MailVerification)

	forgetful := l.SignUp()
	l.Client().RequestPasswordReset(forgetful).MustBeDone()
	resetLink, password := l.Client().Mail(forgetful, lab.MailPasswordReset), lab.NewPassword()

	calling, caller := l.SignedIn()
	phone := l.NewPhone()
	calling.SendPhoneCode(phone).MustBeDone()
	phoneCode := calling.MessageTo(phone, lab.SMSVerification)

	texting, texter := l.SignedIn()
	number := l.NewPhone()
	texting.SendPhoneCode(number).MustBeDone()
	texting.ConfirmPhone(texter, texting.MessageTo(number, lab.SMSVerification)).MustBeDone()
	l.Client().SendPhoneCode(number).MustBeDone()
	signInCode := l.Client().MessageTo(number, lab.SMSSignIn)

	mailed, one := withTwoFactors(l)
	mailed.SignIn(one).MustBeDone()
	mailed.SendTwoFactorCode(lab.EmailCode).MustBeDone()
	factorCode := mailed.Mail(one, lab.MailTwoFactorCode).Code
	app, two := withTwoFactors(l)
	app.SignIn(two).MustBeDone()
	appCode, app2 := two.TOTPCode(), l.Client()
	app2.SignIn(two).MustBeDone()
	locked, three := withTwoFactors(l)
	locked.SignIn(three).MustBeDone()
	recoveryCode, locked2 := three.RecoveryCode(), l.Client()
	locked2.SignIn(three).MustBeDone()

	acme, member := l.Client(), l.NewUser()
	member.Password = ""
	who := lab.Identity{Subject: member.Email, Email: member.Email}
	callback := acme.Approve(lab.Acme, acme.BeginOAuth(lab.Acme).MustBeDone(), who)

	// refused checks that a new sign-in of u can't be finished with a used code.
	refused := func(u *lab.User, method, code string) func() {
		return func() {
			c := l.Client()
			c.SignIn(u).MustBeDone()
			c.FinishSignIn(method, code).MustBeRefused("invalid_two_factor_code")
		}
	}

	return []repeated{
		{
			name: "sign up", client: l.Client(), send: func(c *lab.Client) *lab.Answer { return c.SignUp(fresh) },
			again: "email_taken", check: func() { l.Client().SignIn(fresh).MustBeDone() },
		},
		{
			name: "follow a magic link", client: l.Client(), send: func(c *lab.Client) *lab.Answer { return c.FollowMagicLink(magic, magicLink) },
			again: "invalid_magic_link",
		},
		{
			name: "verify an address", client: l.Client(), send: func(c *lab.Client) *lab.Answer { return c.VerifyEmail(verification) },
			again: "invalid_verification_link",
		},
		{
			name: "reset a password", client: l.Client(), send: func(c *lab.Client) *lab.Answer { return c.ResetPassword(forgetful, resetLink, password) },
			again: "invalid_reset_token", check: func() { l.Client().SignInWith(forgetful, password).MustBeDone() },
		},
		{
			name: "confirm a number", client: calling, send: func(c *lab.Client) *lab.Answer { return c.ConfirmPhone(caller, phoneCode) },
			again: "invalid_phone_code", check: func() { caller.Phone = phone; l.Client().SignInByPhone(caller).MustBeDone() },
		},
		{
			name: "sign in with a phone code", client: l.Client(), send: func(c *lab.Client) *lab.Answer { return c.SignInByPhoneCode(texter, signInCode) },
			again: "invalid_phone_code",
		},
		{
			name: "finish a sign-in with a mailed code", client: mailed, send: func(c *lab.Client) *lab.Answer { return c.FinishSignIn(lab.EmailCode, factorCode) },
			again: "session_invalid", check: refused(one, lab.EmailCode, factorCode),
		},
		{
			name: "finish a sign-in with an app", client: app, send: func(c *lab.Client) *lab.Answer { return c.FinishSignIn(lab.TOTP, appCode) },
			again: "session_invalid", check: refused(two, lab.TOTP, appCode), other: app2,
		},
		{
			name: "finish a sign-in with a recovery code", client: locked, send: func(c *lab.Client) *lab.Answer { return c.FinishSignIn(lab.RecoveryCode, recoveryCode) },
			again: "session_invalid", check: refused(three, lab.RecoveryCode, recoveryCode), other: locked2,
		},
		{
			name: "sign in with OAuth", client: acme, send: func(c *lab.Client) *lab.Answer { return c.CompleteOAuth(member, lab.Acme, callback) },
			again: "invalid_oauth_callback",
		},
		{name: "sign out", client: out, send: (*lab.Client).SignOut, again: "session_revoked"},
		{name: "sign in", client: l.Client(), send: func(c *lab.Client) *lab.Answer { return c.SignIn(returning) }},
		{name: "read the session", client: in, send: (*lab.Client).Session},
	}
}

// TestReplicaDiesUnanswered kills a replica that has handled one request of each
// kind and answered none. nginx and HAProxy then send the requests to the other
// replica, and so does the lab without a gateway. Traefik answers 502, and the
// clients repeat the requests themselves. What the first replica did must be
// there, and must not happen a second time.
func TestReplicaDiesUnanswered(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		l = l.Failover()
		all := repeats(l)
		answers, send := make([]*lab.Answer, len(all)), make([]func(), len(all))
		for i, r := range all {
			send[i] = func() { answers[i] = r.send(r.client) }
		}
		l.KillUnanswered(send...)
		l.Restore()
		for i, r := range all {
			a := answers[i]
			if a.Unknown() {
				l.Logf("%s: %v", r.name, a)
				a = r.send(r.client)
			}
			if a.Code != r.again || a.Unknown() {
				l.Errorf("%s, after a replica had done it: %v, want the code %q", r.name, a, r.again)
			}
			if r.check != nil {
				r.check()
			}
		}
	}, lab.NeedsReplicas(2))
}

// TestRequestsSentTwice sends a request to two replicas at the same time, as a
// gateway does that no longer waits for the first one. In the second round, a code
// that finishes a sign-in goes to two sign-ins. Only one request of the two may do
// what works once.
//
// SQLite runs one transaction after the other, so only a database server shows a
// race. Redis counts the attempts here, because counters in the database would
// keep the two requests apart.
func TestRequestsSentTwice(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		for round := range 2 {
			all := repeats(l)
			l.Database().Delay(3 * time.Millisecond) // so that the two overlap
			for _, r := range all {
				if r.again == "" || r.name == "sign out" { // the session ends, and both may say so
					continue
				}
				first, second := r.client.On(1), r.other
				if round == 0 || second == nil {
					second = r.client.Twin()
				}
				second.On(2)
				var one, two *lab.Answer
				atOnce(
					func() { one = r.send(first) },
					func() { two = r.send(second) },
				)
				if one.Done() == two.Done() {
					l.Errorf("%s, sent twice at once: %v, and %v", r.name, one, two)
				}
			}
			l.Restore()
			for _, r := range all {
				if r.check != nil {
					r.check()
				}
			}
		}
	}, lab.NeedsReplicas(2), lab.NeedsRedis)
}
