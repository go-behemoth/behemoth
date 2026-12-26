package lab

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/keysource"
)

// The kinds of the messages that Behemoth sends.
const (
	MailMagicLink       = "magic_link"
	MailVerification    = "email_verification"
	MailEmailChange     = "email_change"
	MailChangeNotice    = "email_change_notice"
	MailPasswordReset   = "password_reset"
	MailPasswordChanged = "password_changed"
	MailTwoFactorSetup  = "two_factor_setup"
	MailTwoFactorCode   = "two_factor_code"
	SMSVerification     = "phone_verification"
	SMSSignIn           = "sign_in"
	SMSPasswordReset    = "password_reset"
	SMSTwoFactorSetup   = "two_factor_setup"
	SMSTwoFactorCode    = "two_factor_code"
)

// The methods of the second factor.
const (
	TOTP         = "totp"
	EmailCode    = "email"
	SMSCode      = "sms"
	RecoveryCode = "recovery_code"
)

// Mail waits for the user's next mail of kind.
func (c *Client) Mail(u *User, kind string) Message {
	c.lab.Helper()
	return c.message(u.Email, kind)
}

// MessageTo waits for the next message of kind to an address or a number.
func (c *Client) MessageTo(to, kind string) Message {
	c.lab.Helper()
	return c.message(to, kind)
}

// Mails returns how many mails of kind the user has got so far.
func (l *Lab) Mails(u *User, kind string) int { return l.fakes().inbox.count(u.Email, kind) }

// SignUp creates u with their email and password, and their username when they
// have one.
func (c *Client) SignUp(u *User) *Answer {
	body := fields{"email": u.Email, "password": u.Password, "firstname": "Ada"}
	if u.Username != "" {
		body["username"] = u.Username
	}
	c.lab.record.signUp(u.Email, c.address)
	a := c.post("/sign-up/email", body)
	switch {
	case a.Done():
		u.created(a.userID())
	case a.unsure():
		u.mayExist()
	}
	return a
}

// signIn signs u in with the request that send sends, and records the session.
// For a user with a second factor, it checks that the session waits for it.
func (c *Client) signIn(u *User, send func() *Answer) *Answer {
	c.lab.Helper()
	twoFactors := u.hasSecondFactor() // before the request: it may change during it
	start := time.Now()
	a := send()
	if !a.Done() {
		return a
	}
	if a.token == "" {
		c.lab.Errorf("%s: a sign-in without a session token", a)
		return a
	}
	u.signedIn(a.userID())
	c.user = u
	pending := a.Text("status") == "requires_second_factor"
	c.began(a.token, u, pending, start)
	if twoFactors {
		c.mustWaitForSecondFactor(a, pending)
	}
	return a
}

// began records a session that a request gave to u. start is when the request
// was sent. When an operation that ends the user's sessions overlapped the
// request, the session may have ended or not. After a deletion, it has ended.
func (c *Client) began(token string, u *User, pending bool, start time.Time) {
	c.lab.record.began(token, u, pending)
	switch deleted, ended := u.sessionsEnded(); {
	case deleted:
		c.lab.record.end(token, "the user's deletion")
	case ended.After(start):
		c.lab.record.mayEnd(token)
	}
}

// mustWaitForSecondFactor checks the invariant that one factor never gives a
// full session to a user with a second one.
func (c *Client) mustWaitForSecondFactor(signedIn *Answer, pending bool) {
	c.lab.Helper()
	if !pending {
		c.lab.Errorf("%s: the user has a second factor, and the sign-in was finished without it", signedIn)
	}
	if a := c.Session(); a.Code != "session_pending" && !a.Unknown() {
		c.lab.Errorf("%s: with the token of a sign-in that waits for the second factor, want session_pending", a)
	}
}

// SignIn signs u in with their email and password.
func (c *Client) SignIn(u *User) *Answer { return c.SignInWith(u, u.Password) }

// SignInWith signs u in with their email and another password.
func (c *Client) SignInWith(u *User, password string) *Answer {
	c.lab.Helper()
	a := c.signIn(u, func() *Answer { return c.post("/sign-in/email", fields{"email": u.Email, "password": password}) })
	if a.Done() && u.mayHave(password) {
		u.setPassword(password) // so the change without a clear answer was made
	}
	return a
}

// SignInByUsername signs u in with their username, as they typed it.
func (c *Client) SignInByUsername(u *User, typed string) *Answer {
	c.lab.Helper()
	return c.signIn(u, func() *Answer {
		return c.post("/sign-in/username", fields{"username": typed, "password": u.Password})
	})
}

// UsernameAvailable asks whether a username is free.
func (c *Client) UsernameAvailable(name string) *Answer {
	return c.post("/username/available", fields{"username": name})
}

// Session reads the client's session.
func (c *Client) Session() *Answer { return c.get("/session") }

// MustBe ends the test unless the client is signed in as u.
func (c *Client) MustBe(u *User) {
	c.lab.Helper()
	if a := c.Session().MustBeDone(); a.userID() != u.ID {
		c.lab.Fatalf("%s: signed in as %s, want %s (%s)", a, a.userID(), u.ID, u.Email)
	}
}

// SignOut ends the client's session.
func (c *Client) SignOut() *Answer {
	token := c.token()
	a := c.post("/sign-out", nil)
	switch {
	case a.Done():
		c.lab.record.end(token, "a sign-out")
	case a.unsure():
		c.lab.record.mayEnd(token)
	}
	return a
}

// SessionToken exchanges the session for a JWT.
func (c *Client) SessionToken() *Answer { return c.post("/session/token", nil) }

// VerifyJWT checks a JWT of SessionToken as another service does, with the code
// of docs/api/session-tokens.md, and returns the user's ID.
func (l *Lab) VerifyJWT(token string) (userID string, err error) {
	l.Helper()
	l.needsOwn("the audience of the JWTs")
	source, err := keysource.NewJWKSet(&http.Client{Transport: toReplica{l.Client()}}, authURL+"/.well-known/jwks.json")
	if err != nil {
		return "", err
	}
	keys, err := crypto.NewCachedKeySet(source, crypto.CacheOptions{})
	if err != nil {
		return "", err
	}
	verified, err := crypto.VerifyJWT(l.Context(), token, keys, crypto.VerifyOptions{
		Issuers: []string{authURL}, Audiences: []string{jwtAudience}, Algorithms: []string{"EdDSA"},
	})
	if err != nil {
		return "", err
	}
	return verified.Subject, nil
}

// KeySet reads the public keys of the JWTs.
func (c *Client) KeySet() *Answer { return c.send("GET", "/.well-known/jwks.json", nil) }

// Introspect asks, as a service, about the session that other holds.
func (c *Client) Introspect(other *Client) *Answer {
	return c.post("/session/introspect", fields{"token": other.token()})
}

// endsSessions sends a request that ends the user's sessions when it is done.
// keep is the token of a session that stays, or empty.
func (c *Client) endsSessions(u *User, operation, keep string, send func() *Answer) *Answer {
	before := c.lab.record.tokensOf(u)
	a := send()
	if a.Done() || a.unsure() {
		c.lab.endedSessions(u, operation, keep, before, a.Done())
	}
	return a
}

// endedSessions records an operation that ends the user's sessions, once it was
// answered. before holds the tokens of the sessions that were there before it.
// If it was done, they have ended. If it had no clear answer, they may have, and
// so may a session that began during the operation.
func (l *Lab) endedSessions(u *User, operation, keep string, before []string, done bool) {
	u.endedSessions()
	for _, token := range l.record.tokensOf(u) {
		switch {
		case token == keep:
		case done && slices.Contains(before, token):
			l.record.end(token, operation)
		default:
			l.record.mayEnd(token)
		}
	}
}

// useLink posts the token of a link. A link that was done must not work again.
func (c *Client) useLink(path, token string, more fields) *Answer {
	body := fields{"token": token}
	for key, value := range more {
		body[key] = value
	}
	a := c.post(path, body)
	if a.Done() {
		c.lab.record.used(path, token)
	}
	return a
}

// setsPassword records what the answer to a password change means for the
// password of u.
func (a *Answer) setsPassword(u *User, password string) *Answer {
	switch {
	case a.Done():
		u.setPassword(password)
	case a.unsure():
		u.maySetPassword(password)
	}
	return a
}

// setsEmail does the same for a change of u's email address.
func (a *Answer) setsEmail(u *User, email string) *Answer {
	switch {
	case a.Done():
		u.Email = email
	case a.unsure():
		u.mayChangeEmail()
	}
	return a
}

// RequestPasswordReset asks for a link that resets the password of u.
func (c *Client) RequestPasswordReset(u *User) *Answer {
	return c.post("/password-reset/request", fields{"email": u.Email})
}

// ResetPassword sets a new password with the link of a message.
func (c *Client) ResetPassword(u *User, link Message, password string) *Answer {
	a := c.endsSessions(u, "a password reset", "", func() *Answer {
		return c.useLink("/password-reset/confirm", link.Token, fields{"password": password})
	})
	return a.setsPassword(u, password)
}

// RequestMagicLink asks for a link that signs u in.
func (c *Client) RequestMagicLink(u *User) *Answer {
	return c.post("/sign-in/magic-link", fields{"email": u.Email, "redirect_url": appURL + "/welcome"})
}

// FollowMagicLink signs u in with the link of a message.
func (c *Client) FollowMagicLink(u *User, link Message) *Answer {
	c.lab.Helper()
	return c.signIn(u, func() *Answer { return c.useLink("/magic-link/verify", link.Token, nil) })
}

// SendVerification asks for a link that confirms the address of u.
func (c *Client) SendVerification(u *User) *Answer {
	return c.post("/email/send-verification", fields{"email": u.Email})
}

// VerifyEmail confirms an address with the link of a message.
func (c *Client) VerifyEmail(link Message) *Answer {
	return c.useLink("/email/verify", link.Token, nil)
}

// RequestEmailChange asks to move the signed-in user to another address.
func (c *Client) RequestEmailChange(email string) *Answer {
	return c.post("/email/change", fields{"email": email})
}

// ConfirmEmailChange moves u to the address that the message went to.
func (c *Client) ConfirmEmailChange(u *User, link Message) *Answer {
	return c.useLink("/email/change/confirm", link.Token, nil).setsEmail(u, link.To)
}

// RevertEmailChange puts back the address that the notice went to.
func (c *Client) RevertEmailChange(u *User, notice Message) *Answer {
	a := c.endsSessions(u, "a reverted email change", "", func() *Answer {
		return c.useLink("/email/change/revert", notice.Token, nil)
	})
	return a.setsEmail(u, notice.To)
}

// SendPhoneCode asks for a code to a number: one that adds the number to the
// signed-in user, or that signs in the user who has it.
func (c *Client) SendPhoneCode(phone string) *Answer {
	return c.post("/phone-number/send-otp", fields{"phone_number": phone})
}

// ConfirmPhone adds the number that the message went to to the signed-in user.
func (c *Client) ConfirmPhone(u *User, code Message) *Answer {
	a := c.post("/phone-number/verify", fields{"phone_number": code.To, "code": code.Code})
	if a.Done() {
		u.Phone = code.To
	}
	return a
}

// SignInByPhoneCode signs u in with the code of a message.
func (c *Client) SignInByPhoneCode(u *User, code Message) *Answer {
	c.lab.Helper()
	return c.signIn(u, func() *Answer {
		return c.post("/phone-number/verify", fields{"phone_number": code.To, "code": code.Code})
	})
}

// SignInByPhone signs u in with their number and password.
func (c *Client) SignInByPhone(u *User) *Answer {
	c.lab.Helper()
	return c.signIn(u, func() *Answer {
		return c.post("/sign-in/phone-number", fields{"phone_number": u.Phone, "password": u.Password})
	})
}

// RequestPhoneReset asks for a code that resets the password of u.
func (c *Client) RequestPhoneReset(u *User) *Answer {
	return c.post("/phone-number/request-password-reset", fields{"phone_number": u.Phone})
}

// ResetPasswordByPhone sets a new password with the code of a message.
func (c *Client) ResetPasswordByPhone(u *User, code Message, password string) *Answer {
	a := c.endsSessions(u, "a password reset by phone", "", func() *Answer {
		return c.post("/phone-number/reset-password", fields{"phone_number": code.To, "code": code.Code, "password": password})
	})
	return a.setsPassword(u, password)
}

// TwoFactor reads the signed-in user's methods.
func (c *Client) TwoFactor() *Answer { return c.get("/two-factor") }

// EnrollTwoFactor starts to turn a method on. phone is the number for SMSCode.
func (c *Client) EnrollTwoFactor(u *User, method, phone string) *Answer {
	body := fields{"method": method}
	if method == SMSCode {
		body["phone_number"] = phone
	}
	a := c.post("/two-factor/enroll", body)
	if a.Done() && method == TOTP {
		u.mu.Lock()
		u.totpSecret, u.totpStep = a.Text("secret"), 0
		u.mu.Unlock()
	}
	return a
}

// ConfirmTwoFactor turns a method on with a code. The first method ends the
// user's other sessions, and comes with recovery codes.
func (c *Client) ConfirmTwoFactor(u *User, method, code string) *Answer {
	send := func() *Answer { return c.post("/two-factor/confirm", fields{"method": method, "code": code}) }
	var a *Answer
	if u.hasSecondFactor() {
		a = send()
	} else {
		a = c.endsSessions(u, "the first second factor", c.token(), send)
	}
	if a.Done() {
		u.setFactor(method, true)
		u.keepRecoveryCodes(a)
	}
	return a
}

// DisableTwoFactor turns a method off.
func (c *Client) DisableTwoFactor(u *User, method string) *Answer {
	a := c.post("/two-factor/disable", fields{"method": method})
	if a.Done() || a.unsure() {
		u.setFactor(method, false) // without a clear answer, the method may be off
	}
	return a
}

// NewRecoveryCodes replaces the user's recovery codes.
func (c *Client) NewRecoveryCodes(u *User) *Answer {
	a := c.post("/two-factor/recovery-codes", nil)
	if a.Done() {
		u.keepRecoveryCodes(a)
	}
	return a
}

func (u *User) keepRecoveryCodes(a *Answer) {
	codes, ok := a.Body["recovery_codes"].([]any)
	if !ok {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.recovery = nil
	for _, code := range codes {
		text, _ := code.(string)
		u.recovery = append(u.recovery, text)
	}
}

// Challenge reads which methods can finish the client's sign-in.
func (c *Client) Challenge() *Answer { return c.get("/two-factor/challenge") }

// SendTwoFactorCode asks for the code of a sign-in, by EmailCode or SMSCode.
func (c *Client) SendTwoFactorCode(method string) *Answer {
	return c.post("/two-factor/send-otp", fields{"method": method})
}

// FinishSignIn passes the second factor. It ends the session that waited, and
// gives the client a full one.
func (c *Client) FinishSignIn(method, code string) *Answer {
	waiting, start := c.token(), time.Now()
	a := c.post("/two-factor/verify", fields{"method": method, "code": code})
	switch {
	case a.Done():
		c.lab.record.end(waiting, "the second factor")
		c.began(a.token, c.user, false, start)
	case a.unsure():
		c.lab.record.mayEnd(waiting)
	}
	return a
}

// BeginOAuth starts a sign-in at a provider.
func (c *Client) BeginOAuth(provider string) *Answer {
	return c.post("/sign-in/oauth", fields{"provider": provider, "redirect_url": appURL + "/welcome"})
}

// BeginOAuthLink starts to link an account at a provider to the signed-in user.
func (c *Client) BeginOAuthLink(provider string) *Answer {
	return c.post("/oauth/link", fields{"provider": provider})
}

// Approve signs who in at the provider's page, and returns the parameters of the
// callback that the browser is sent to. begun is the answer of BeginOAuth or
// BeginOAuthLink, which has the page's URL.
func (c *Client) Approve(provider string, begun *Answer, who Identity) url.Values {
	c.lab.Helper()
	callback, err := c.lab.outside.provider(provider).authorize(begun.Text("authorization_url"), who)
	if err != nil {
		c.lab.Fatalf("%s refused the authorization URL: %v", provider, err)
	}
	return callback
}

func (c *Client) completeOAuth(provider string, callback url.Values) *Answer {
	body := fields{"provider": provider}
	for key := range callback {
		body[key] = callback.Get(key)
	}
	return c.post("/oauth/complete", body)
}

// CompleteOAuth finishes the sign-in of u with a callback.
func (c *Client) CompleteOAuth(u *User, provider string, callback url.Values) *Answer {
	c.lab.Helper()
	return c.signIn(u, func() *Answer { return c.completeOAuth(provider, callback) })
}

// CompleteOAuthLink finishes a link with a callback.
func (c *Client) CompleteOAuthLink(provider string, callback url.Values) *Answer {
	return c.completeOAuth(provider, callback)
}

// SignInAt signs u in at a provider, from the start to the end.
func (c *Client) SignInAt(u *User, provider string, who Identity) *Answer {
	c.lab.Helper()
	return c.CompleteOAuth(u, provider, c.Approve(provider, c.BeginOAuth(provider).MustBeDone(), who))
}

// LinkAt links an account at a provider to the signed-in user, from the start
// to the end.
func (c *Client) LinkAt(provider string, who Identity) *Answer {
	c.lab.Helper()
	return c.CompleteOAuthLink(provider, c.Approve(provider, c.BeginOAuthLink(provider).MustBeDone(), who))
}

// UnlinkOAuth removes the user's account at a provider.
func (c *Client) UnlinkOAuth(provider string) *Answer {
	return c.post("/oauth/unlink", fields{"provider": provider})
}

// OAuthAccounts returns the providers that the signed-in user has an account
// at, with commas between them.
func (c *Client) OAuthAccounts() string {
	c.lab.Helper()
	var ids []string
	accounts, _ := c.get("/oauth/accounts").MustBeDone().Body["accounts"].([]any)
	for _, account := range accounts {
		account, _ := account.(map[string]any)
		id, _ := account["provider"].(string)
		ids = append(ids, id)
	}
	return strings.Join(ids, ",")
}
