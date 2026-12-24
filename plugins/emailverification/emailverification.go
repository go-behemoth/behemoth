// Package emailverification is the email verification plugin: it sends a
// user a link that confirms they control their address, and sets
// EmailVerified on the user when the link is followed.
//
// It does not depend on how the user signed up. It listens to the store's
// data points for users, so a user created by the email/password plugin, by
// another sign-in plugin or from a CLI is sent a link the same way. The
// magic link plugin needs nothing from it: following a sign-in link
// verifies the address already.
//
// It also has the flow for changing an address (change.go, off unless
// Options.ChangeLinkURL and RevertLinkURL are set): the address is replaced
// once the new one has confirmed, and the old one is told and can undo it.
package emailverification

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/internal/weburl"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/utils"
)

// PluginName is the name the plugin registers under (PluginMeta.Name). It
// owns the plugin's routes, hook points, handlers and rate-limit rules.
const PluginName = "emailverification"

// pluginVersion is what Version reports.
const pluginVersion = "0.1.0"

// DefaultTTL is how long a link works when Options.TTL is zero. It is
// longer than a sign-in link's: the link grants nothing but the verified
// flag, and people confirm an address hours after signing up.
const DefaultTTL = 24 * time.Hour

// The points the plugin declares and fires.
const (
	// HookSendBefore runs before a link is sent, on "email", "redirect_url"
	// and "metadata". A handler may rewrite the last two or stop the send.
	HookSendBefore core.HookPoint = "auth.emailVerification.beforeSend"
	// HookSendAfter runs once the message has been queued, with a
	// *SendResult.
	HookSendAfter core.HookPoint = "auth.emailVerification.afterSend"
	// HookSendFailed fires for a send that queued nothing: codes
	// "user_not_found", "issue_failed", "send_failed" and "rejected_by_hook".
	HookSendFailed core.HookPoint = "auth.emailVerification.sendFailed"

	// HookVerifyBefore runs before a link is verified. Veto only.
	HookVerifyBefore core.HookPoint = "auth.emailVerification.beforeVerify"
	// HookVerifyAfter runs once the user is marked verified, with the
	// *models.User.
	HookVerifyAfter core.HookPoint = "auth.emailVerification.afterVerify"
	// HookVerifyFailed fires for a link that was refused: codes
	// "invalid_link", "user_not_found", "email_changed" and "rejected_by_hook".
	HookVerifyFailed core.HookPoint = "auth.emailVerification.verifyFailed"
)

// Names of the rate-limit rules the plugin declares.
const (
	RuleSendAddress   = "emailverification.send.address"   // sends a caller asked for, per client address
	RuleVerifyAddress = "emailverification.verify.address" // verify attempts per client address
	RuleSendEmail     = "emailverification.send.email"     // links sent per email, from any caller
)

// Paths of the plugin's routes, below the router's base path.
const (
	PathSend   = "/email/send-verification"
	PathVerify = "/email/verify"
)

// Keys of the hook payloads and request bodies.
const (
	keyEmail       = "email"
	keyRedirectURL = "redirect_url"
	keyMetadata    = "metadata"
	keyToken       = "token"
)

// valueEmailChanged is the note the plugin's data.user.beforeUpdate handler
// leaves in the update's Values for its data.user.updated handler: this
// update changed the address, so a new link is due once it has committed.
const valueEmailChanged = PluginName + ".emailChanged"

// valueRequested marks a send that a caller asked for (SendVerification),
// in the send's Values, for the rate-limit rule per client address. The
// plugin's own sends, for a new user and after a change of address, carry
// no mark.
const valueRequested = PluginName + ".requested"

// requestedByAddress is the KeyFunc of RuleSendAddress: the caller's
// address, for a send a caller asked for. The plugin's own sends are not
// counted: what causes them is limited already (a sign-up per address, a
// change per user), and a refusal there would leave a new user without a
// link.
func requestedByAddress(hctx *core.HookContext) (string, bool) {
	if requested, _ := hctx.Values[valueRequested].(bool); !requested {
		return "", false
	}
	return core.KeyByClientIP()(hctx)
}

// ErrorCodeInvalidLink is the code of the error Verify returns for a link
// it refuses: unknown, expired, already used, replaced by a newer link, or
// for a user who is gone or has changed email since.
const ErrorCodeInvalidLink = "invalid_verification_link"

// ErrorCodeEmailNotVerified is the code of the error a sign-in gets when
// Options.RequireVerified is set and the user's email is not verified.
const ErrorCodeEmailNotVerified = "email_not_verified"

// Reasons a SendResult or a ChangeResult gives for a link that was not sent.
const (
	ReasonNoAccount       = "no_account"       // SendVerification: no user matches
	ReasonAlreadyVerified = "already_verified" // SendVerification: there is nothing to verify
	ReasonEmailTaken      = "email_taken"      // RequestChange: another account has the new address
	ReasonIssueFailed     = "issue_failed"     // the token could not be issued
	ReasonSendFailed      = "send_failed"      // the message could not be queued
)

// notSentError says that sendBody or changeRequestBody sent no link, and
// why. SendVerification and RequestChange turn it into a result. It is an
// error inside the flow because WithLifecycle would otherwise fire the after
// point, which is for a link that went out.
type notSentError struct {
	reason string // one of the Reason constants
	cause  error  // what failed; nil when nothing did
}

func (e *notSentError) Error() string { return "emailverification: link not sent: " + e.reason }
func (e *notSentError) Unwrap() error { return e.cause }

// SendRequest is the input of SendVerification. Set UserID or Email.
//
// It implements [behemoth.Serializable], which is how WithLifecycle turns it
// into the auth.emailVerification.beforeSend payload and back.
type SendRequest struct {
	// UserID names the user to send to. It takes precedence over Email.
	UserID string
	// Email names the user by address, for a caller that has no user yet:
	// the route.
	Email string
	// RedirectURL is where the application should send the user after the
	// link is verified. Optional. It has to be a path on the application's
	// own site or a URL on one of RouterConfig.TrustedOrigins. Verify
	// returns it.
	RedirectURL string
	// Metadata is passed to the mail sender as it is, in
	// MailMessage.Metadata. Optional. The plugin does not read or store it.
	Metadata behemoth.M

	// user is the user UserID named, looked up before the flow so that its
	// email can be published for rate-limit rules.
	user *models.User
	// inFlow is set once the request has entered the flow. FromMap then
	// reads a rewritten payload and not a request body.
	inFlow bool
}

// ToMap returns the request as a hook payload.
func (r *SendRequest) ToMap() (map[string]any, error) {
	m := map[string]any{keyEmail: r.Email, keyRedirectURL: r.RedirectURL}
	if r.Metadata != nil {
		m[keyMetadata] = r.Metadata
	}
	return m, nil
}

// FromMap sets the request from a request body or a rewritten payload. From
// a payload only the redirect URL and the metadata are taken: who the link
// goes to is not a handler's to change. A value of the wrong type is a
// validation error.
func (r *SendRequest) FromMap(data map[string]any) error {
	email, redirect, metadata, err := requestFields("emailverification.SendVerification", data)
	if err != nil {
		return err
	}
	if !r.inFlow {
		r.Email = email
	}
	r.RedirectURL, r.Metadata = redirect, metadata
	return nil
}

// requestFields reads the three fields a request body and a before payload
// share: "email", "redirect_url" and "metadata". A missing key is empty; a
// value of the wrong type is a validation error.
func requestFields(op string, data map[string]any) (email, redirect string, metadata behemoth.M, err error) {
	if email, err = stringField(op, data, keyEmail); err != nil {
		return "", "", nil, err
	}
	if redirect, err = stringField(op, data, keyRedirectURL); err != nil {
		return "", "", nil, err
	}
	switch v := data[keyMetadata].(type) {
	case nil:
	case behemoth.M: // a payload a handler built, or a caller's request
		metadata = v
	case map[string]any: // a decoded request body
		metadata = v
	default:
		return "", "", nil, errs.NewInvalidInputError(op, keyMetadata, keyMetadata+" must be an object", nil)
	}
	return email, redirect, metadata, nil
}

// stringField reads a string from a request body or a payload. A missing or
// null key is empty; a value of another type is a validation error named
// after the key.
func stringField(op string, data map[string]any, key string) (string, error) {
	switch v := data[key].(type) {
	case nil:
		return "", nil
	case string:
		return v, nil
	default:
		return "", errs.NewInvalidInputError(op, key, key+" must be a string", nil)
	}
}

// SendResult is what SendVerification returns and what handlers on
// auth.emailVerification.afterSend receive. It does not hold the token.
type SendResult struct {
	// Sent says whether a link was handed to the mail sender. When it is
	// false, Reason says why (the Reason constants) and the other fields are
	// empty. Don't pass Sent or Reason on to a client that named the user by
	// email: they show whether the email has an account.
	Sent   bool
	Reason string

	UserID    string
	Email     string
	TokenID   string
	ExpiresAt time.Time
}

// AuditSubject implements [core.AuditSubject]: a verification is about the
// user whose address it confirms.
func (r *SendResult) AuditSubject() (subjectType, subjectID string) {
	if r == nil || r.UserID == "" {
		return "", ""
	}
	return models.UserTable, r.UserID
}

// VerifyRequest is the input of Verify.
type VerifyRequest struct {
	// Token is the "token" query parameter of the link. Required.
	Token string
}

// FromMap sets the request from a request body. A missing token is left
// empty, for Verify to refuse. One that is not a string is a validation
// error.
func (r *VerifyRequest) FromMap(data map[string]any) error {
	token, err := stringField("emailverification.Verify", data, keyToken)
	if err != nil {
		return err
	}
	r.Token = token
	return nil
}

// VerifyResult is what Verify returns.
type VerifyResult struct {
	// User is the user, with EmailVerified set.
	User *models.User
	// RedirectURL is SendRequest.RedirectURL, checked against the trusted
	// origins when the link was sent. Empty when none was given.
	RedirectURL string
}

// verifyInput is the input of the wrapped verify flow. Its payload on
// auth.emailVerification.beforeVerify is "email", when the token names one.
// The token is not in the payload and nothing is read back.
type verifyInput struct {
	token string
	email string
}

func (v *verifyInput) ToMap() (map[string]any, error) {
	m := map[string]any{}
	if v.email != "" {
		m[keyEmail] = v.email
	}
	return m, nil
}

func (v *verifyInput) FromMap(map[string]any) error { return nil }

// Options configures the plugin. LinkURL is required, and so is a mail
// sender in BootConfig.Mail: the plugin sends nothing itself. The link goes
// out as a core.MailMessage of kind core.MailEmailVerification.
type Options struct {
	// LinkURL is the page of the application the link points to, such as
	// "https://app.example.com/auth/verify-email". Required, absolute, and
	// https; see AllowInsecureURL for plain http. The plugin adds the token
	// as the "token" query parameter. The page posts that token to the
	// verify route; a link that verified on a GET would be used up by mail
	// scanners that open links.
	LinkURL string `config:"link_url"`

	// TTL is how long a link works. Zero means DefaultTTL.
	// TokenConfig.TTLOverrides for core.TokenKindEmailVerification takes
	// precedence.
	TTL time.Duration `config:"ttl"`

	// SendLimit bounds the links sent per email, from any caller: the
	// route, the automatic send for a new user, a CLI. Zero means 5 per 15
	// minutes.
	SendLimit core.Limit `config:"send_limit"`

	// RequireVerified refuses the sign-in of a user whose email is not
	// verified, with a forbidden error (ErrorCodeEmailNotVerified). It
	// applies to every sign-in that fires auth.signIn.credentialsVerified.
	// The user asks for a new link through the send route, which needs no
	// session.
	RequireVerified bool `config:"require_verified"`

	// ChangeLinkURL and RevertLinkURL turn the email change flow on (see
	// RequestChange). Set both or neither. Like LinkURL they are pages of
	// the application, absolute and https, and get the token as the
	// "token" query parameter. The page at ChangeLinkURL posts it to the
	// confirm route, the one at RevertLinkURL to the revert route.
	ChangeLinkURL string `config:"change_link_url"`
	RevertLinkURL string `config:"revert_link_url"`

	// AllowInsecureURL accepts a LinkURL, a ChangeLinkURL, and a
	// RevertLinkURL that are plain http on any host. The token in such a
	// link crosses the network in clear text, and anyone on the path can use
	// it to verify an address, or to confirm or undo a change of address. It
	// is meant for development, such as a page opened from a phone, and for
	// a network without TLS. Init logs a warning while it is set. localhost
	// and the loopback addresses (127.0.0.0/8, ::1) don't need it.
	AllowInsecureURL bool `config:"allow_insecure_url"`

	// ChangeTTL is how long the link that confirms a new address works.
	// Zero means DefaultChangeTTL.
	ChangeTTL time.Duration `config:"change_ttl"`

	// RevertTTL is how long the link sent to the old address can undo the
	// change. Zero means DefaultRevertTTL. For that long the old mailbox
	// keeps a say over the account, which is the point of it and also its
	// cost: see docs/api/emailverification.md.
	RevertTTL time.Duration `config:"revert_ttl"`

	// ChangeLimit bounds change requests per user, from any caller. Each
	// request sends a notice to the current address. Zero means 3 an hour.
	ChangeLimit core.Limit `config:"change_limit"`
}

// Plugin is the email verification plugin. It adds the send and verify
// routes, declares the email_verification token kind, the
// auth.emailVerification.* points and its rate-limit rules, and registers
// handlers on the user data points that send a link when a user is created
// unverified or changes address. With the email change flow on it adds that
// flow's routes, token kinds, points and rules too. It needs no table of its
// own.
type Plugin struct {
	opts        Options
	linkURL     *url.URL
	changeURL   *url.URL // nil when the change flow is off
	revertURL   *url.URL
	authContext *core.AuthContext
	log         telemetry.Logger
	send        func(hctx *core.HookContext, in SendRequest) (*SendResult, error)
	verify      func(hctx *core.HookContext, in verifyInput) (*models.User, error)

	// the email change flow (change.go)
	changeRequest func(hctx *core.HookContext, in ChangeRequest) (*ChangeResult, error)
	changeConfirm func(hctx *core.HookContext, in changeTokenInput) (*models.User, error)
	changeRevert  func(hctx *core.HookContext, in changeTokenInput) (*models.User, error)
}

// New returns the plugin configured with opts. Values left at zero take
// their defaults. Missing or invalid options are reported by
// [Options.Validate], which Init calls, as a configuration error from Boot.
func New(opts Options) *Plugin {
	return &Plugin{opts: opts.withDefaults()}
}

// withDefaults returns o with each option left at zero set to its default.
func (o Options) withDefaults() Options {
	if o.TTL == 0 {
		o.TTL = DefaultTTL
	}
	if o.SendLimit == (core.Limit{}) {
		o.SendLimit = core.Limit{Max: 5, Window: 15 * time.Minute}
	}
	if o.ChangeTTL == 0 {
		o.ChangeTTL = DefaultChangeTTL
	}
	if o.RevertTTL == 0 {
		o.RevertTTL = DefaultRevertTTL
	}
	if o.ChangeLimit == (core.Limit{}) {
		o.ChangeLimit = core.Limit{Max: 3, Window: time.Hour}
	}
	return o
}

// Validate returns a configuration error for the first option that is
// wrong:
//
//   - a negative TTL
//   - a LinkURL that is missing or isn't an absolute http or https URL
//   - a LinkURL that is plain http, except on localhost and the loopback
//     addresses, without AllowInsecureURL
//   - a SendLimit whose Max or Window isn't above zero
//   - with the email change flow on, only one of ChangeLinkURL and
//     RevertLinkURL, a negative ChangeTTL or RevertTTL, either URL wrong
//     in one of the ways named for LinkURL, or a ChangeLimit whose Max or
//     Window isn't above zero
//
// It reads an option left at zero as its default, as New does, so a limit
// with neither field set takes the default limit. It needs no AuthContext
// and does no I/O, so it can check options before Boot, such as options
// read from a configuration file. Init calls it first, and checks what the
// AuthContext provides after it.
func (o Options) Validate() error {
	const op = "emailverification.Options.Validate"
	o = o.withDefaults()
	if o.TTL < 0 {
		return errs.NewConfigurationError(op, fmt.Sprintf("Options.TTL is negative: %s", o.TTL), nil)
	}
	if err := o.checkLinkURL(op, "LinkURL", o.LinkURL); err != nil {
		return err
	}
	if l := o.SendLimit; l.Max <= 0 || l.Window <= 0 {
		return errs.NewConfigurationError(op,
			fmt.Sprintf("Options.SendLimit has Max %d and Window %s: set both above zero, or neither for the default", l.Max, l.Window), nil)
	}
	if o.changeEnabled() {
		return o.validateChange(op)
	}
	return nil
}

// Meta implements [core.Plugin]. The plugin depends on no other plugin: it
// works with any plugin that creates users, and without one.
func (p *Plugin) Meta() core.PluginMeta {
	return core.PluginMeta{Name: PluginName}
}

// Version implements [core.Plugin].
func (p *Plugin) Version() string {
	return pluginVersion
}

// Declare implements [core.Plugin]. The plugin declares:
//   - the token kind core.TokenKindEmailVerification: single use, kept in
//     the database, so that a new link can revoke the user's earlier ones
//     and a deleted user's links go with the user;
//   - the auth.emailVerification.* points around a send and a verify;
//   - three rate-limit rules: send requests and verify attempts per client
//     address, and links sent per email.
func (p *Plugin) Declare(ic *core.PluginInitContext) error {
	if err := ic.Tokens.Declare(core.TokenKindDef{
		Kind: core.TokenKindEmailVerification, SingleUse: true, DefaultTTL: p.opts.TTL, Backend: core.TokenBackendDB,
	}); err != nil {
		return err
	}

	for _, def := range []core.HookPointDef{
		{Point: HookSendBefore, Phase: core.BeforeHookPhase},
		{Point: HookSendAfter, Phase: core.AfterHookPhase, Audit: &core.AuditSpec{}},
		{Point: HookSendFailed, Phase: core.FailedHookPhase, Audit: &core.AuditSpec{}},
		{Point: HookVerifyBefore, Phase: core.BeforeHookPhase},
		{Point: HookVerifyAfter, Phase: core.AfterHookPhase, Audit: &core.AuditSpec{}},
		{Point: HookVerifyFailed, Phase: core.FailedHookPhase, Audit: &core.AuditSpec{}},
	} {
		if err := ic.Hooks.Declare(def); err != nil {
			return err
		}
	}

	// Per client address on the flows' before points, like core's sign-in
	// rule, so they hold for every transport. Per email on the send itself,
	// so it also bounds the automatic sends; from the route it counts
	// requests for unknown emails too, and so answers the same for both.
	perAddress := core.Limit{Max: 10, Window: time.Minute}
	for _, rule := range []core.HookRateLimitRule{
		{Name: RuleSendAddress, Point: HookSendBefore, KeyFunc: requestedByAddress, Limit: perAddress},
		{Name: RuleVerifyAddress, Point: HookVerifyBefore, KeyFunc: core.KeyByClientIP(), Limit: perAddress},
		{Name: RuleSendEmail, Point: HookSendBefore, KeyFunc: core.KeyByValues(hooks.HookValueEmail), Limit: p.opts.SendLimit},
	} {
		if err := ic.RateLimits.DeclareHookRateLimitRule(rule); err != nil {
			return err
		}
	}
	if p.changeEnabled() {
		return p.declareChange(ic, perAddress)
	}
	return nil
}

// Register implements [core.Plugin]. This is how the plugin serves every
// way of creating a user without knowing any of them:
//   - data.user.created: a user who was created unverified is sent a link;
//   - data.user.beforeUpdate: an update that changes the address clears
//     EmailVerified, unless the update sets it itself;
//   - data.user.updated: after such an update, the new address is sent a
//     link;
//   - auth.signIn.credentialsVerified, with Options.RequireVerified: an
//     unverified user's sign-in is refused.
//
// With the email change flow on, two more rules hold for every write: on
// data.user.beforeCreate and in the data.user.beforeUpdate handler, an
// address reserved for another user, which changed away from it and can
// still take it back, is refused as a taken one (email_taken).
//
// The two sends run after the write has committed, and a failure there is
// logged by the dispatcher: the user was created either way, and asks for a
// link through the send route.
//
// The two update handlers are a fallback, for a write that changes the
// address directly. They keep EmailVerified true to its name; they do not
// keep the old address until the new one confirms. RequestChange does that,
// and its own writes pass these handlers untouched, because they set the
// address and the flag together.
func (p *Plugin) Register(reg core.HookRegistry) error {
	if err := reg.OnAfter(hooks.HookUserCreated, func(hctx *core.HookContext, result any) error {
		user, _ := result.(*models.User)
		return p.sendTo(hctx.Ctx, user)
	}, nil); err != nil {
		return err
	}

	if err := reg.OnBefore(hooks.HookUserBeforeUpdate, func(hctx *core.HookContext, changes behemoth.M) (behemoth.M, error) {
		newEmail, ok := changes[models.UserEmail].(string)
		if !ok {
			return nil, nil // the address is not being changed
		}
		id, _ := hctx.Values[hooks.HookValueUserID].(string)
		current, err := hctx.Tx.FindUserByID(hctx.Ctx, id)
		if err != nil {
			return nil, err
		}
		if store.NormalizeEmail(newEmail) == store.NormalizeEmail(current.Email) {
			return nil, nil
		}
		if p.changeEnabled() {
			if err := hctx.Tx.CheckReservedValue(hctx.Ctx, models.UserEmail, store.NormalizeEmail(newEmail), id); err != nil {
				return nil, err
			}
		}
		// An update that sets the flag itself is left alone: an admin
		// screen that changes an address it has checked, for example.
		if _, set := changes[models.UserEmailVerified]; !set {
			changes[models.UserEmailVerified] = false
		}
		hctx.Values[valueEmailChanged] = true
		return changes, nil
	}, nil); err != nil {
		return err
	}

	if p.changeEnabled() {
		if err := reg.OnBefore(hooks.HookUserBeforeCreate, func(hctx *core.HookContext, row behemoth.M) (behemoth.M, error) {
			email, ok := row[models.UserEmail].(string)
			if !ok {
				return nil, nil
			}
			return nil, hctx.Tx.CheckReservedValue(hctx.Ctx, models.UserEmail, store.NormalizeEmail(email), "")
		}, nil); err != nil {
			return err
		}
	}

	if err := reg.OnAfter(hooks.HookUserUpdated, func(hctx *core.HookContext, result any) error {
		if changed, _ := hctx.Values[valueEmailChanged].(bool); !changed {
			return nil
		}
		user, _ := result.(*models.User)
		return p.sendTo(hctx.Ctx, user)
	}, nil); err != nil {
		return err
	}

	if !p.opts.RequireVerified {
		return nil
	}
	return reg.OnBefore(hooks.HookSignInCredentialsVerified, func(hctx *core.HookContext, payload behemoth.M) (behemoth.M, error) {
		id, _ := payload[hooks.HookValueUserID].(string)
		user, err := hctx.Auth.Store.FindUserByID(hctx.Ctx, id)
		if err != nil {
			return nil, err
		}
		if !user.EmailVerified {
			return nil, &errs.DomainError{
				Category: errs.CategoryForbidden, Op: "emailverification.RequireVerified",
				Code: ErrorCodeEmailNotVerified, PublicMessage: "email address is not verified",
				InternalMessage: "emailverification.RequireVerified: email address is not verified",
			}
		}
		return nil, nil
	}, nil)
}

// sendTo sends a link to user from one of the plugin's data hook handlers.
// It returns nil when there is no user or the email is verified already.
// sendVerification logs a link that could not be sent.
func (p *Plugin) sendTo(ctx context.Context, user *models.User) error {
	if user == nil || user.EmailVerified || user.Email == "" {
		return nil
	}
	_, err := p.sendVerification(ctx, SendRequest{user: user}, false)
	return err
}

// Middlewares implements [httpapi.Plugin]. The plugin has no middleware.
func (p *Plugin) Middlewares() []httpapi.Middleware {
	return nil
}

// Init implements [core.Plugin]. It checks the options with
// [Options.Validate], then that the AuthContext has a mail sender. It keeps
// the AuthContext and wraps the two flows with their hook points.
func (p *Plugin) Init(ac *core.AuthContext) error {
	if err := p.opts.Validate(); err != nil {
		return err
	}
	if ac.Mailer == nil || !ac.Mailer.Configured() {
		return errs.NewConfigurationError("emailverification.Init", "no mail sender is configured; set BootConfig.Mail.Sender: the plugin does not send email itself", nil)
	}
	p.linkURL, _ = url.Parse(p.opts.LinkURL) // Validate has checked it
	p.authContext = ac
	p.log = telemetry.NoOpLogger{}
	if ac.Telemetry != nil {
		p.log = telemetry.Named(ac.Telemetry.Logger, PluginName)
	}
	if p.opts.AllowInsecureURL {
		p.log.Warn(context.Background(), "Options.AllowInsecureURL is set; a link over plain HTTP carries its token in clear text, and anyone on the network path can read it and verify an address, or confirm or undo a change of address", nil)
	}
	p.send = core.WithLifecycle(ac.Dispatcher, HookSendBefore, HookSendAfter, HookSendFailed, p.sendBody)
	p.verify = core.WithLifecycle(ac.Dispatcher, HookVerifyBefore, HookVerifyAfter, HookVerifyFailed, p.verifyBody)
	if p.changeEnabled() {
		return p.initChange(ac)
	}
	return nil
}

// checkLinkURL returns a configuration error, with the operation op, when
// raw is not a URL a link may point to (weburl.ParsePage). option is the name
// of the field of o that holds raw, one of the pages of the application.
func (o Options) checkLinkURL(op, option, raw string) error {
	if _, err := weburl.ParsePage(raw, o.AllowInsecureURL); err != nil {
		return errs.NewConfigurationError(op, fmt.Sprintf("Options.%s %v", option, err), nil)
	}
	return nil
}

// withToken returns page with rawToken added as the "token" query
// parameter, keeping any query page already has.
func withToken(page *url.URL, rawToken string) string {
	link := *page
	query := link.Query()
	query.Set(keyToken, rawToken)
	link.RawQuery = query.Encode()
	return link.String()
}

// Routes implements [httpapi.Plugin]. The send and verify routes need no
// session: with Options.RequireVerified a user who has to verify can't sign
// in to get one. With the email change flow on, its three routes are added
// (changeRoutes).
func (p *Plugin) Routes() []httpapi.Route {
	routes := []httpapi.Route{
		{Method: http.MethodPost, Path: PathSend, Handler: p.handleSend},
		{Method: http.MethodPost, Path: PathVerify, Handler: p.handleVerify},
	}
	if p.changeEnabled() {
		routes = append(routes, p.changeRoutes()...)
	}
	return routes
}

// SendVerification sends a verification link to the user req names, by
// UserID or by Email. It replaces the user's earlier links. The message is
// handed to the mail sender in the background (Mailer.SendAsync), so the
// call does not wait for it: a send that fails later is logged by the
// mailer, and the user asks again. It fires
// auth.emailVerification.beforeSend, .afterSend and .sendFailed.
//
// A nil error does not mean that a link went out: check Sent in the result.
// When it is false, Reason is one of these:
//
//   - ReasonNoAccount: no user matches.
//   - ReasonAlreadyVerified: there is nothing to verify.
//   - ReasonIssueFailed: the token could not be issued.
//   - ReasonSendFailed: the message could not be queued.
//
// The cause of a failure is logged, and handlers on
// auth.emailVerification.sendFailed receive it.
//
// The errors are a validation error for an email of the wrong shape or a
// redirect URL outside the trusted origins, a rate-limit error, a hook's
// rejection, and a failed lookup of the user. A route can return them to a
// client, because none of them depends on whether the email has an account.
// The result does, so a route has to answer the same for every result.
//
// The plugin runs the same flow itself for a new user and after a change of
// address. It is also the flow behind POST /email/send-verification. The
// plugin must have been initialized by Boot.
func (p *Plugin) SendVerification(ctx context.Context, req SendRequest) (*SendResult, error) {
	return p.sendVerification(ctx, req, true)
}

// sendVerification is SendVerification. requested says that a caller asked
// for the send, and not the plugin itself (see valueRequested).
func (p *Plugin) sendVerification(ctx context.Context, req SendRequest, requested bool) (*SendResult, error) {
	hctx, err := p.operation(ctx, "emailverification.SendVerification")
	if err != nil {
		return nil, err
	}
	if requested {
		hctx.Values[valueRequested] = true
	} else {
		delete(hctx.Values, valueRequested) // an enclosing operation's
	}
	// A request by id is resolved here, before the flow: the email has to
	// be in Values when the before point's rate limit runs.
	if req.user == nil && req.UserID != "" {
		req.user, err = p.authContext.Store.FindUserByID(ctx, req.UserID)
		if err != nil {
			if errs.IsNotFound(err) {
				return &SendResult{Reason: ReasonNoAccount}, nil
			}
			return nil, err
		}
	}
	if req.user != nil {
		req.UserID, req.Email = req.user.ID, req.user.Email
	}
	req.Email = store.NormalizeEmail(req.Email)
	publishEmail(hctx, req.Email)
	req.inFlow = true
	result, err := p.send(hctx, req)
	if notSent, ok := errors.AsType[*notSentError](err); ok {
		if notSent.cause != nil {
			// The result does not carry the cause, so this line reports it.
			p.log.Error(ctx, "verification link was not sent", telemetry.ErrorFields(notSent.cause))
		}
		return &SendResult{Reason: notSent.reason}, nil
	}
	return result, err
}

// sendBody returns a *notSentError for every outcome that depends on
// whether the email has an account.
func (p *Plugin) sendBody(hctx *core.HookContext, req SendRequest) (*SendResult, error) {
	const op = "emailverification.SendVerification"
	ac := hctx.Auth

	// Both checks come before the lookup, so their answer does not depend
	// on whether the email has an account.
	email := req.Email
	if !utils.IsValidEmail(email) {
		return nil, errs.NewInvalidInputError(op, keyEmail, "invalid email", nil)
	}
	if req.RedirectURL != "" && !core.TrustedRedirect(ac.Origins, req.RedirectURL) {
		return nil, errs.NewInvalidInputError(op, "redirect_url", "redirect URL is not allowed", nil)
	}

	user := req.user
	if user == nil {
		found, err := ac.Store.FindUserByEmail(hctx.Ctx, email)
		if err != nil {
			if !errs.IsNotFound(err) {
				return nil, err // infra error (DB down): not "no such user"
			}
			if failErr := ac.Dispatcher.Fail(hctx, HookSendFailed, core.FailureReason{
				Code: "user_not_found", Metadata: behemoth.M{hooks.HookValueEmail: email},
			}); failErr != nil {
				return nil, failErr
			}
			return nil, &notSentError{reason: ReasonNoAccount}
		}
		user = found
	}
	// Sending to a verified user does nothing, which is what makes a
	// repeated request harmless.
	if user.EmailVerified {
		return nil, &notSentError{reason: ReasonAlreadyVerified}
	}

	failed := func(reason string, cause error) error {
		if failErr := ac.Dispatcher.Fail(hctx, HookSendFailed, core.FailureReason{
			Code: reason, Cause: cause, SubjectType: models.UserTable, SubjectID: user.ID,
		}); failErr != nil {
			return failErr
		}
		return &notSentError{reason: reason, cause: cause}
	}

	// One live link per user. The subject is the user's id, so
	// Store.DeleteUser removes the links with the user. The address the
	// link was sent to is kept next to it and checked at verify.
	if err := ac.TokenManager.RevokeAllForSubject(hctx.Ctx, core.TokenKindEmailVerification, user.ID); err != nil {
		return nil, failed(ReasonIssueFailed, err)
	}
	meta := behemoth.M{keyEmail: email}
	if req.RedirectURL != "" {
		meta[keyRedirectURL] = req.RedirectURL
	}
	token, rawToken, err := ac.TokenManager.Issue(hctx.Ctx, core.TokenKindEmailVerification, user.ID, meta)
	if err != nil {
		return nil, failed(ReasonIssueFailed, err)
	}

	// In the background: the request, often a sign-up, does not wait for
	// the mail provider. An error here means the message was not queued.
	err = ac.Mailer.SendAsync(hctx.Ctx, core.MailMessage{
		Kind: core.MailEmailVerification, To: email, URL: withToken(p.linkURL, rawToken), Token: rawToken,
		ExpiresAt: token.ExpiresAt, User: user, Metadata: req.Metadata,
	})
	if err != nil {
		if revokeErr := ac.TokenManager.Revoke(hctx.Ctx, token.ID); revokeErr != nil {
			p.log.Warn(hctx.Ctx, "the link that could not be queued was not revoked", telemetry.ErrorFields(revokeErr))
		}
		return nil, failed(ReasonSendFailed, fmt.Errorf("emailverification: queue link: %w", err))
	}

	return &SendResult{Sent: true, UserID: user.ID, Email: email, TokenID: token.ID, ExpiresAt: token.ExpiresAt}, nil
}

// errInvalidLink is Verify's one answer to every link it refuses. It is
// typed (unauthorized, 401).
func errInvalidLink() error {
	return errs.NewUnauthorized("emailverification.Verify", ErrorCodeInvalidLink, "invalid or expired link")
}

// isTokenRejection reports whether err says the token is not usable (not
// found, expired, consumed, revoked), as opposed to a failure of the system.
func isTokenRejection(err error) bool {
	return errs.IsCategory(err, errs.CategoryToken) || errs.IsNotFound(err)
}

// Verify marks the email of the user a link was sent to as verified. A link
// works once. It fires auth.emailVerification.beforeVerify, .afterVerify and
// .verifyFailed.
//
// A link that is unknown, expired, used or replaced by a newer one gets one
// error, with the code ErrorCodeInvalidLink. So does a link of a user who
// was deleted or whose email changed after it was sent. A request without a
// token is a validation error, and fires no hook point.
//
// It does not sign the user in: no session is created. It is the flow
// behind POST /email/verify.
func (p *Plugin) Verify(ctx context.Context, req VerifyRequest) (*VerifyResult, error) {
	const op = "emailverification.Verify"
	hctx, err := p.operation(ctx, op)
	if err != nil {
		return nil, err
	}
	if req.Token == "" {
		return nil, errs.NewInvalidInputError(op, keyToken, "token is required", nil)
	}

	// Read the token without consuming it, for the redirect URL and for
	// the email the before point gets. A token that does not check out
	// still goes through the flow, which refuses it and fires the failed
	// point.
	in := verifyInput{token: req.Token}
	var redirect string
	token, err := p.authContext.TokenManager.Verify(ctx, core.TokenKindEmailVerification, req.Token)
	switch {
	case err == nil:
		in.email, _ = token.MetadataJSON[keyEmail].(string)
		redirect, _ = token.MetadataJSON[keyRedirectURL].(string)
	case !isTokenRejection(err):
		return nil, err
	}
	publishEmail(hctx, in.email)

	user, err := p.verify(hctx, in)
	if err != nil {
		return nil, err
	}
	return &VerifyResult{User: user, RedirectURL: redirect}, nil
}

func (p *Plugin) verifyBody(hctx *core.HookContext, in verifyInput) (*models.User, error) {
	ac := hctx.Auth
	dispatcher := ac.Dispatcher

	token, err := ac.TokenManager.Consume(hctx.Ctx, core.TokenKindEmailVerification, in.token)
	if err != nil {
		if !isTokenRejection(err) {
			return nil, err // infra error: not a bad link
		}
		if failErr := dispatcher.Fail(hctx, HookVerifyFailed, core.FailureReason{Code: "invalid_link", Cause: err}); failErr != nil {
			return nil, failErr
		}
		return nil, errInvalidLink()
	}

	userID := fmt.Sprint(token.Subject)
	refuse := func(code string) error {
		if failErr := dispatcher.Fail(hctx, HookVerifyFailed, core.FailureReason{
			Code: code, SubjectType: models.UserTable, SubjectID: userID,
		}); failErr != nil {
			return failErr
		}
		return errInvalidLink()
	}

	user, err := ac.Store.FindUserByID(hctx.Ctx, userID)
	if err != nil {
		if !errs.IsNotFound(err) {
			return nil, err
		}
		return nil, refuse("user_not_found")
	}

	// The link confirms the address it was sent to. If the user's email
	// has changed since, that address is no longer the account's.
	sentTo, _ := token.MetadataJSON[keyEmail].(string)
	if sentTo == "" || sentTo != store.NormalizeEmail(user.Email) {
		return nil, refuse("email_changed")
	}

	if user.EmailVerified {
		return user, nil // verified some other way since the link was sent
	}
	return ac.Store.UpdateUser(hctx.Ctx, user.ID, behemoth.M{models.UserEmailVerified: true})
}

// operation builds the HookContext one flow call runs with. Its Values start
// as a copy of the operation ctx already belongs to, if any, and Request is
// the request ctx carries, or nil.
func (p *Plugin) operation(ctx context.Context, op string) (*core.HookContext, error) {
	if p.authContext == nil {
		return nil, errs.NewConfigurationError(op, "the plugin is not initialized; pass it to Prepare and Boot first", nil)
	}
	return &core.HookContext{
		Ctx:    ctx,
		Auth:   p.authContext,
		Values: core.NestedHookValues(ctx),
	}, nil
}

// publishEmail puts the normalized email of a flow in the operation's
// Values, under hooks.HookValueEmail, where a rate-limit rule on the flow's
// before point keys on it. A call without an email leaves no entry and
// removes an inherited one, so a rule per email does not apply to it.
func publishEmail(hctx *core.HookContext, email string) {
	if email = store.NormalizeEmail(email); email == "" {
		delete(hctx.Values, hooks.HookValueEmail)
		return
	}
	hctx.Values[hooks.HookValueEmail] = email
}

// decode reads the request's JSON body into in. A body that is not a JSON
// object is a validation error.
func decode(rctx *httpapi.RequestContext, op string, in interface{ FromMap(map[string]any) error }) error {
	var body behemoth.M
	if err := json.NewDecoder(rctx.Request.Body).Decode(&body); err != nil {
		return errs.NewValidationError(op, "request", err)
	}
	return in.FromMap(body)
}

// handleSend answers every result of the flow with the same 200, so a client
// can't tell whether a link went out. The flow's errors do not depend on
// whether the email has an account, so they are returned.
func (p *Plugin) handleSend(rctx *httpapi.RequestContext) error {
	var req SendRequest
	if err := decode(rctx, "emailverification.SendVerification", &req); err != nil {
		return err
	}
	if _, err := p.SendVerification(rctx.Ctx, req); err != nil {
		return err
	}
	return rctx.Response.JSON(http.StatusOK, behemoth.M{"status": "ok"})
}

// handleVerify returns Verify's error unchanged, and the router maps it: a
// refused link is a typed unauthorized error (401).
func (p *Plugin) handleVerify(rctx *httpapi.RequestContext) error {
	var req VerifyRequest
	if err := decode(rctx, "emailverification.Verify", &req); err != nil {
		return err
	}

	result, err := p.Verify(rctx.Ctx, req)
	if err != nil {
		return err
	}
	user, err := rctx.Auth.Public.Of(result.User) // the public columns, not the model
	if err != nil {
		return err
	}
	return rctx.Response.JSON(http.StatusOK, behemoth.M{httpapi.SignInUserKey: user, keyRedirectURL: result.RedirectURL})
}

var _ httpapi.Plugin = (*Plugin)(nil)
