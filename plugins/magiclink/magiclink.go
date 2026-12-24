// Package magiclink is the magic link authentication plugin: a user asks for
// a link by email and signs in by following it, without a password.
//
// It has two flows. RequestLink issues a single-use token for the user and
// hands the link to the application's mail sender (AuthContext.Mailer). Verify consumes the
// token and creates a session. Tokens come from the token manager, sessions
// from the session manager, and the sign-in itself fires core's auth.signIn.*
// points, so a handler written for the email/password plugin's sign-ins sees
// these too.
package magiclink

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
// owns the plugin's routes, hook points and rate-limit rules, and is the
// Method of the sign-ins it makes.
const PluginName = "magiclink"

// pluginVersion is what Version reports.
const pluginVersion = "0.1.0"

// DefaultTTL is how long a link works when Options.TTL is zero.
const DefaultTTL = 15 * time.Minute

// The points the plugin declares and fires around a link request. Verifying
// a link is a sign-in and fires core's auth.signIn.* points instead.
const (
	// HookRequestBefore runs on a link request's input: "email",
	// "redirect_url" and "metadata". A handler may rewrite them or stop the
	// request.
	HookRequestBefore core.HookPoint = "auth.magicLink.beforeRequest"
	// HookRequestAfter runs once the link has been handed to the mail
	// sender, with a *LinkResult.
	HookRequestAfter core.HookPoint = "auth.magicLink.afterRequest"
	// HookRequestFailed fires for a request that sent no link: codes
	// "user_not_found", "issue_failed", "send_failed" and "rejected_by_hook".
	HookRequestFailed core.HookPoint = "auth.magicLink.requestFailed"
)

// Names of the rate-limit rules the plugin declares. RateLimitConfig.Rules
// changes them by name. Verify attempts are sign-ins, which core's
// core.signin.address counts per client address and method.
const (
	RuleRequestAddress = "magiclink.request.address" // link requests per client address
	RuleRequestEmail   = "magiclink.request.email"   // link requests per email, from any caller
)

// Paths of the plugin's routes, below the router's base path.
const (
	PathRequest = "/sign-in/magic-link"
	PathVerify  = "/magic-link/verify"
)

// Keys of a link request's hook payload and request body.
const (
	keyEmail       = "email"
	keyRedirectURL = "redirect_url"
	keyMetadata    = "metadata"
	keyToken       = "token"
)

// ErrorCodeInvalidLink is the code of the error Verify returns for a link it
// refuses: unknown, expired, already used, replaced by a newer link, or for
// a user who is gone or has changed email since.
const ErrorCodeInvalidLink = "invalid_magic_link"

// Reasons a LinkResult gives for a link that was not sent.
const (
	ReasonNoAccount   = "no_account"   // no user has the email
	ReasonIssueFailed = "issue_failed" // the token could not be issued
	ReasonSendFailed  = "send_failed"  // the mail sender or its queue refused the message
)

// LinkRequest is the input of RequestLink.
//
// It implements [behemoth.Serializable], which is how WithLifecycle turns it
// into the auth.magicLink.beforeRequest payload and back.
type LinkRequest struct {
	// Email is the address of the account to sign in.
	Email string
	// RedirectURL is where the application should send the user after the
	// sign-in. Optional. It has to be a path on the application's own site
	// or a URL on one of RouterConfig.TrustedOrigins. Verify returns it.
	RedirectURL string
	// Metadata is passed to the mail sender as it is, in
	// MailMessage.Metadata: a locale, a template name, a device label.
	// Optional. The plugin does not read or store it.
	Metadata behemoth.M
}

// ToMap returns the request as a hook payload.
func (r *LinkRequest) ToMap() (map[string]any, error) {
	m := map[string]any{keyEmail: r.Email, keyRedirectURL: r.RedirectURL}
	if r.Metadata != nil {
		m[keyMetadata] = r.Metadata
	}
	return m, nil
}

// FromMap sets the request from a request body or a rewritten payload. A
// missing key leaves its field empty. A value of the wrong type is a
// validation error.
func (r *LinkRequest) FromMap(data map[string]any) error {
	const op = "magiclink.RequestLink"
	email, err := stringField(op, data, keyEmail)
	if err != nil {
		return err
	}
	redirect, err := stringField(op, data, keyRedirectURL)
	if err != nil {
		return err
	}
	var metadata behemoth.M
	switch v := data[keyMetadata].(type) {
	case nil:
	case behemoth.M: // a payload a handler built, or a caller's request
		metadata = v
	case map[string]any: // a decoded request body
		metadata = v
	default:
		return errs.NewInvalidInputError(op, keyMetadata, keyMetadata+" must be an object", nil)
	}
	r.Email, r.RedirectURL, r.Metadata = email, redirect, metadata
	return nil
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

// LinkResult is what RequestLink returns and what handlers on
// auth.magicLink.afterRequest receive. It does not hold the token.
type LinkResult struct {
	// Sent says whether a link was handed to the mail sender. When it is
	// false, Reason says why (the Reason constants) and the other fields are
	// empty. Don't pass Sent or Reason on to a client: they show whether the
	// email has an account.
	Sent   bool
	Reason string

	UserID    string
	Email     string
	TokenID   string
	ExpiresAt time.Time
}

// AuditSubject implements [core.AuditSubject]: a link request is about the
// user the link signs in.
func (r *LinkResult) AuditSubject() (subjectType, subjectID string) {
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
	token, err := stringField("magiclink.Verify", data, keyToken)
	if err != nil {
		return err
	}
	r.Token = token
	return nil
}

// VerifyResult is what Verify returns: the sign-in, and where the request
// for the link asked to go afterwards.
type VerifyResult struct {
	*core.SignInResult
	// RedirectURL is LinkRequest.RedirectURL, checked against the trusted
	// origins when the link was requested. Empty when none was given.
	RedirectURL string
}

// verifyInput is the input of the wrapped verify flow. Its payload on
// auth.signIn.before is "method" and, when the token names one, "email".
// The token is not in the payload, and nothing is read back from it: a
// handler can stop the sign-in, but it can't point it at another link.
type verifyInput struct {
	token string
	email string
}

func (v *verifyInput) ToMap() (map[string]any, error) {
	m := map[string]any{"method": PluginName}
	if v.email != "" {
		m[keyEmail] = v.email
	}
	return m, nil
}

func (v *verifyInput) FromMap(map[string]any) error { return nil }

// Options configures the plugin. LinkURL is required, and so is a mail
// sender in BootConfig.Mail: the plugin sends nothing itself. The link goes
// out as a core.MailMessage of kind core.MailMagicLink.
type Options struct {
	// WaitForSend chooses how the link is handed to the mail sender.
	//
	// false (the default): the request returns once the message is queued
	// (Mailer.SendAsync). A failed send is logged by the mailer. The link
	// stays valid until it expires or the user's next request replaces it.
	// The sender's speed then does not show in the response time, which
	// would tell a known email from an unknown one.
	//
	// true: the request waits for the sender (Mailer.Send). A failed send
	// revokes the link and fires auth.magicLink.requestFailed. Choose it
	// when the sender only enqueues, so waiting costs nothing.
	WaitForSend bool `config:"wait_for_send"`

	// LinkURL is the page of the application the link points to, such as
	// "https://app.example.com/auth/magic". Required, absolute, and https;
	// see AllowInsecureURL for plain http. The plugin adds the token as the
	// "token" query parameter. The page posts that token to the verify
	// route; a link that verified on a GET would be used up by mail scanners
	// that open links.
	LinkURL string `config:"link_url"`

	// AllowInsecureURL accepts a LinkURL that is plain http on any host.
	// The token in such a link crosses the network in clear text, and anyone
	// on the path can sign in with it. It is meant for development, such as
	// a page opened from a phone, and for a network without TLS. Init logs a
	// warning while it is set. localhost and the loopback addresses
	// (127.0.0.0/8, ::1) don't need it.
	AllowInsecureURL bool `config:"allow_insecure_url"`

	// TTL is how long a link works. Zero means DefaultTTL.
	// TokenConfig.TTLOverrides for core.TokenKindMagicLink takes precedence.
	TTL time.Duration `config:"ttl"`

	// RequestLimit bounds link requests per email, from any caller: the
	// route, a CLI, another plugin. It keeps one address from being sent
	// link after link. Zero means 5 per 15 minutes.
	RequestLimit core.Limit `config:"request_limit"`

	// LeaveEmailUnverified turns off marking the address as verified. By
	// default a verified link sets EmailVerified on a user who did not have
	// it: the link was sent to the address, so following it shows the user
	// controls it. Set it when verified should only ever mean "went through
	// the application's own verification". A handler that refuses sign-ins
	// of unverified users (emailverification's RequireVerified) then also
	// refuses these.
	LeaveEmailUnverified bool `config:"leave_email_unverified"`
}

// Plugin is the magic link plugin. It adds the request and verify routes,
// declares the magic_link token kind, the auth.magicLink.* points and its
// rate-limit rules, and fires core's auth.signIn.* points when a link is
// verified. It needs no table of its own.
type Plugin struct {
	opts        Options
	linkURL     *url.URL
	authContext *core.AuthContext
	log         telemetry.Logger
	request     func(hctx *core.HookContext, in LinkRequest) (*LinkResult, error)
	verify      func(hctx *core.HookContext, in verifyInput) (*core.SignInResult, error)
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
	if o.RequestLimit == (core.Limit{}) {
		o.RequestLimit = core.Limit{Max: 5, Window: 15 * time.Minute}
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
//   - a RequestLimit whose Max or Window isn't above zero
//
// It reads an option left at zero as its default, as New does, so a
// RequestLimit with neither field set takes the default limit. It needs no
// AuthContext and does no I/O, so it can check options before Boot, such
// as options read from a configuration file. Init calls it first, and
// checks what the AuthContext provides after it.
func (o Options) Validate() error {
	const op = "magiclink.Options.Validate"
	o = o.withDefaults()
	if o.TTL < 0 {
		return errs.NewConfigurationError(op, fmt.Sprintf("Options.TTL is negative: %s", o.TTL), nil)
	}
	if _, err := weburl.ParsePage(o.LinkURL, o.AllowInsecureURL); err != nil {
		return errs.NewConfigurationError(op, fmt.Sprintf("Options.LinkURL %v", err), nil)
	}
	if l := o.RequestLimit; l.Max <= 0 || l.Window <= 0 {
		return errs.NewConfigurationError(op,
			fmt.Sprintf("Options.RequestLimit has Max %d and Window %s: set both above zero, or neither for the default", l.Max, l.Window), nil)
	}
	return nil
}

// Meta implements [core.Plugin]. The plugin depends on no other plugin and
// has no mount path, so its routes sit directly under the router's base path
// (for example /api/auth/sign-in/magic-link).
func (p *Plugin) Meta() core.PluginMeta {
	return core.PluginMeta{Name: PluginName}
}

// Version implements [core.Plugin].
func (p *Plugin) Version() string {
	return pluginVersion
}

// Declare implements [core.Plugin]. The plugin declares:
//   - the token kind core.TokenKindMagicLink: single use, kept in the
//     database, so that a new link can revoke the user's earlier ones and a
//     deleted user's links go with the user;
//   - the auth.magicLink.* points around a link request;
//   - three rate-limit rules: link requests and verify attempts per client
//     address, and link requests per email.
//
// It declares no table and no sign-in points: core declares auth.signIn.*.
func (p *Plugin) Declare(ic *core.PluginInitContext) error {
	if err := ic.Tokens.Declare(core.TokenKindDef{
		Kind: core.TokenKindMagicLink, SingleUse: true, DefaultTTL: p.opts.TTL, Backend: core.TokenBackendDB,
	}); err != nil {
		return err
	}

	for _, def := range []core.HookPointDef{
		{Point: HookRequestBefore, Phase: core.BeforeHookPhase},
		{Point: HookRequestAfter, Phase: core.AfterHookPhase, Audit: &core.AuditSpec{}},
		{Point: HookRequestFailed, Phase: core.FailedHookPhase, Audit: &core.AuditSpec{}},
	} {
		if err := ic.Hooks.Declare(def); err != nil {
			return err
		}
	}

	// Per client address, like core's sign-in rule: it slows one client
	// down and can't be used to keep another one out. Per email, so that a
	// mailbox is not flooded; it counts requests for unknown emails too, and
	// so answers the same for both. Both are on the request's before point,
	// so they hold for RequestLink called from any transport.
	for _, rule := range []core.HookRateLimitRule{
		{Name: RuleRequestAddress, Point: HookRequestBefore, KeyFunc: core.KeyByClientIP(), Limit: core.Limit{Max: 10, Window: time.Minute}},
		{Name: RuleRequestEmail, Point: HookRequestBefore, KeyFunc: core.KeyByValues(hooks.HookValueEmail), Limit: p.opts.RequestLimit},
	} {
		if err := ic.RateLimits.DeclareHookRateLimitRule(rule); err != nil {
			return err
		}
	}
	return nil
}

// Register implements [core.Plugin]. The plugin attaches no handlers to
// other points.
func (p *Plugin) Register(reg core.HookRegistry) error {
	return nil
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
		return errs.NewConfigurationError("magiclink.Init", "no mail sender is configured; set BootConfig.Mail.Sender: the plugin does not send email itself", nil)
	}
	p.linkURL, _ = url.Parse(p.opts.LinkURL) // Validate has checked it
	p.authContext = ac
	p.log = telemetry.NoOpLogger{}
	if ac.Telemetry != nil {
		p.log = telemetry.Named(ac.Telemetry.Logger, PluginName)
	}
	if p.opts.AllowInsecureURL {
		p.log.Warn(context.Background(), "Options.AllowInsecureURL is set; a sign-in link over plain HTTP carries its token in clear text, and anyone on the network path can read it and sign in as the user", nil)
	}
	p.request = core.WithLifecycle(ac.Dispatcher, HookRequestBefore, HookRequestAfter, HookRequestFailed, p.requestBody)
	p.verify = core.WithLifecycle(ac.Dispatcher, hooks.HookSignInBefore, hooks.HookSignInAfter, hooks.HookSignInFailed, p.verifyBody)
	return nil
}

// Routes implements [httpapi.Plugin].
func (p *Plugin) Routes() []httpapi.Route {
	return []httpapi.Route{
		{Method: http.MethodPost, Path: PathRequest, Handler: p.handleRequest},
		{Method: http.MethodPost, Path: PathVerify, Handler: p.handleVerify},
	}
}

// notSentError says that requestBody sent no link, and why. RequestLink turns
// it into a LinkResult. It is an error inside the flow because WithLifecycle
// would otherwise fire auth.magicLink.afterRequest, which is for a link that
// went out.
type notSentError struct {
	reason string // one of the Reason constants
	cause  error  // what failed; nil when no user has the email
}

func (e *notSentError) Error() string { return "magiclink: link not sent: " + e.reason }
func (e *notSentError) Unwrap() error { return e.cause }

// RequestLink sends a sign-in link to the user with req.Email. It replaces
// the user's earlier links: they stop working once the new one is issued.
// It fires auth.magicLink.beforeRequest, .afterRequest and .requestFailed.
//
// A nil error does not mean that a link went out: check Sent in the result.
// When it is false, Reason is one of these:
//
//   - ReasonNoAccount: no user has the email. The plugin does not sign users
//     up.
//   - ReasonIssueFailed: the token could not be issued.
//   - ReasonSendFailed: the message could not be sent or queued.
//
// The cause of a failure is logged, and handlers on
// auth.magicLink.requestFailed receive it.
//
// The errors are a validation error for an email of the wrong shape or a
// redirect URL outside the trusted origins, a rate-limit error, a hook's
// rejection, and a failed lookup of the user. A route can return them to a
// client, because none of them depends on whether the email has an account.
// The result does, so a route has to answer the same for every result.
//
// It is the flow behind POST /sign-in/magic-link. Pass the context of the
// request being handled when there is one. The plugin must have been
// initialized by Boot.
func (p *Plugin) RequestLink(ctx context.Context, req LinkRequest) (*LinkResult, error) {
	hctx, err := p.operation(ctx, "magiclink.RequestLink")
	if err != nil {
		return nil, err
	}
	publishEmail(hctx, req.Email)
	result, err := p.request(hctx, req)
	if notSent, ok := errors.AsType[*notSentError](err); ok {
		if notSent.cause != nil {
			// The result does not carry the cause, so this line reports it.
			p.log.Error(ctx, "magic link was not sent", telemetry.ErrorFields(notSent.cause))
		}
		return &LinkResult{Reason: notSent.reason}, nil
	}
	return result, err
}

// requestBody returns a *notSentError for every outcome that depends on
// whether the email has an account.

func (p *Plugin) requestBody(hctx *core.HookContext, req LinkRequest) (*LinkResult, error) {
	const op = "magiclink.RequestLink"
	ac := hctx.Auth

	// Both checks come before the lookup, so their answer does not depend
	// on whether the email has an account.
	email := store.NormalizeEmail(req.Email)
	if !utils.IsValidEmail(email) {
		return nil, errs.NewInvalidInputError(op, keyEmail, "invalid email", nil)
	}
	if req.RedirectURL != "" && !core.TrustedRedirect(ac.Origins, req.RedirectURL) {
		return nil, errs.NewInvalidInputError(op, "redirect_url", "redirect URL is not allowed", nil)
	}

	user, err := ac.Store.FindUserByEmail(hctx.Ctx, email)
	if err != nil {
		if !errs.IsNotFound(err) {
			return nil, err // infra error (DB down): not "no such user"
		}
		// Sign-up by link is not built: an unknown email gets no link.
		if failErr := ac.Dispatcher.Fail(hctx, HookRequestFailed, core.FailureReason{
			Code: "user_not_found", Metadata: behemoth.M{hooks.HookValueEmail: email},
		}); failErr != nil {
			return nil, failErr
		}
		return nil, &notSentError{reason: ReasonNoAccount}
	}

	// From here on a failure is one of a known account, and its audit event
	// says which.
	failed := func(reason string, cause error) error {
		if failErr := ac.Dispatcher.Fail(hctx, HookRequestFailed, core.FailureReason{
			Code: reason, Cause: cause, SubjectType: models.UserTable, SubjectID: user.ID,
		}); failErr != nil {
			return failErr
		}
		return &notSentError{reason: reason, cause: cause}
	}

	// One live link per user. The subject is the user's id and not the
	// email, so Store.DeleteUser removes the links with the user. The email
	// the link was sent to is kept next to it and checked at verify.
	if err := ac.TokenManager.RevokeAllForSubject(hctx.Ctx, core.TokenKindMagicLink, user.ID); err != nil {
		return nil, failed(ReasonIssueFailed, err)
	}
	meta := behemoth.M{keyEmail: email}
	if req.RedirectURL != "" {
		meta[keyRedirectURL] = req.RedirectURL
	}
	token, rawToken, err := ac.TokenManager.Issue(hctx.Ctx, core.TokenKindMagicLink, user.ID, meta)
	if err != nil {
		return nil, failed(ReasonIssueFailed, err)
	}

	link := *p.linkURL
	query := link.Query()
	query.Set(keyToken, rawToken)
	link.RawQuery = query.Encode()

	msg := core.MailMessage{
		Kind: core.MailMagicLink, To: email, URL: link.String(), Token: rawToken,
		ExpiresAt: token.ExpiresAt, User: user, Metadata: req.Metadata,
	}
	if p.opts.WaitForSend {
		err = ac.Mailer.Send(hctx.Ctx, msg)
	} else {
		err = ac.Mailer.SendAsync(hctx.Ctx, msg) // an error here means it was not queued
	}
	if err != nil {
		// A link nobody received should not stay valid.
		if revokeErr := ac.TokenManager.Revoke(hctx.Ctx, token.ID); revokeErr != nil {
			p.log.Warn(hctx.Ctx, "the link that could not be sent was not revoked", telemetry.ErrorFields(revokeErr))
		}
		return nil, failed(ReasonSendFailed, fmt.Errorf("magiclink: send link: %w", err))
	}

	return &LinkResult{Sent: true, UserID: user.ID, Email: email, TokenID: token.ID, ExpiresAt: token.ExpiresAt}, nil
}

// errInvalidLink is Verify's one answer to every link it refuses, so the
// response does not tell an expired link from one that never existed. It is
// typed (unauthorized, 401).
func errInvalidLink() error {
	return errs.NewUnauthorized("magiclink.Verify", ErrorCodeInvalidLink, "invalid or expired link")
}

// isTokenRejection reports whether err says the token is not usable (not
// found, expired, consumed, revoked), as opposed to a failure of the system.
func isTokenRejection(err error) bool {
	return errs.IsCategory(err, errs.CategoryToken) || errs.IsNotFound(err)
}

// Verify signs in the user a link was sent to. A link works once: the token
// is consumed here, also when a later step refuses the sign-in.
//
// The sign-in fires core's auth.signIn.before, .credentialsVerified, .after
// and .failed, like the email/password plugin's, with Method "magiclink".
// The session is pending instead of active when a handler on
// auth.signIn.credentialsVerified asked for a second factor. Following the
// link shows the user controls the address, so a user whose email was not
// verified is marked verified, unless Options.LeaveEmailUnverified is set.
//
// A link that is unknown, expired, used or replaced by a newer one gets one
// error, with the code ErrorCodeInvalidLink. So does a link of a user who
// was deleted or whose email changed after it was sent. A request without a
// token is a validation error, and fires no hook point.
//
// It is the flow behind POST /magic-link/verify. The raw session token is
// in the result and is the caller's to deliver.
func (p *Plugin) Verify(ctx context.Context, req VerifyRequest) (*VerifyResult, error) {
	const op = "magiclink.Verify"
	hctx, err := p.operation(ctx, op)
	if err != nil {
		return nil, err
	}
	if req.Token == "" {
		return nil, errs.NewInvalidInputError(op, keyToken, "token is required", nil)
	}

	// Read the token without consuming it, for what the before point needs:
	// the email, in the payload and published for rate-limit rules. A token
	// that does not check out still goes through the flow, which refuses it
	// and fires auth.signIn.failed.
	in := verifyInput{token: req.Token}
	var redirect string
	token, err := p.authContext.TokenManager.Verify(ctx, core.TokenKindMagicLink, req.Token)
	switch {
	case err == nil:
		in.email, _ = token.MetadataJSON[keyEmail].(string)
		redirect, _ = token.MetadataJSON[keyRedirectURL].(string)
	case !isTokenRejection(err):
		return nil, err
	}
	publishEmail(hctx, in.email)
	hctx.Values[hooks.HookValueMethod] = PluginName // core's per-address limit counts each method apart

	result, err := p.verify(hctx, in)
	if err != nil {
		return nil, err
	}
	return &VerifyResult{SignInResult: result, RedirectURL: redirect}, nil
}

func (p *Plugin) verifyBody(hctx *core.HookContext, in verifyInput) (*core.SignInResult, error) {
	ac := hctx.Auth
	dispatcher := ac.Dispatcher

	token, err := ac.TokenManager.Consume(hctx.Ctx, core.TokenKindMagicLink, in.token)
	if err != nil {
		if !isTokenRejection(err) {
			return nil, err // infra error: not a bad link
		}
		if failErr := dispatcher.Fail(hctx, hooks.HookSignInFailed, core.FailureReason{Code: "invalid_magic_link", Cause: err}); failErr != nil {
			return nil, failErr
		}
		return nil, errInvalidLink()
	}

	userID := fmt.Sprint(token.Subject)
	rejected := func(code string, cause error) core.FailureReason {
		return core.FailureReason{Code: code, Cause: cause, SubjectType: models.UserTable, SubjectID: userID}
	}

	user, err := ac.Store.FindUserByID(hctx.Ctx, userID)
	if err != nil {
		if !errs.IsNotFound(err) {
			return nil, err
		}
		if failErr := dispatcher.Fail(hctx, hooks.HookSignInFailed, rejected("user_not_found", nil)); failErr != nil {
			return nil, failErr
		}
		return nil, errInvalidLink()
	}

	// The link proves control of the address it was sent to. If the user's
	// email has changed since, that is no longer the account's address.
	sentTo, _ := token.MetadataJSON[keyEmail].(string)
	if sentTo == "" || sentTo != store.NormalizeEmail(user.Email) {
		if failErr := dispatcher.Fail(hctx, hooks.HookSignInFailed, rejected("email_changed", nil)); failErr != nil {
			return nil, failErr
		}
		return nil, errInvalidLink()
	}

	if !user.EmailVerified && !p.opts.LeaveEmailUnverified {
		user, err = ac.Store.UpdateUser(hctx.Ctx, user.ID, behemoth.M{models.UserEmailVerified: true})
		if err != nil {
			return nil, err
		}
	}

	// The seam a 2FA plugin hooks, as in the email/password sign-in. The
	// payload names the factor this sign-in checked. See ADR-0009.
	checkpoint, err := dispatcher.RunBefore(hctx, hooks.HookSignInCredentialsVerified,
		behemoth.M{hooks.HookValueUserID: user.ID, hooks.HookValueFactor: core.FactorEmail})
	if err != nil {
		return nil, core.FailIfRejected(dispatcher, hctx, hooks.HookSignInFailed, err,
			core.FailureReason{SubjectType: models.UserTable, SubjectID: userID})
	}
	state := models.SessionActive
	if requireStepUp, _ := checkpoint[hooks.HookValueRequireStepUp].(bool); requireStepUp {
		state = models.SessionPending
	}

	session, rawToken, err := ac.SessionManager.Create(hctx.Ctx, user.ID, core.SessionMeta{State: state, Factor: core.FactorEmail})
	if err != nil {
		return nil, err
	}
	return &core.SignInResult{User: user, Session: session, RawToken: rawToken, Method: PluginName}, nil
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

// handleRequest answers every result of the flow with the same 200, so a
// client can't tell whether a link went out. The flow's errors do not depend
// on whether the email has an account, so they are returned.
func (p *Plugin) handleRequest(rctx *httpapi.RequestContext) error {
	var body behemoth.M
	if err := json.NewDecoder(rctx.Request.Body).Decode(&body); err != nil {
		return errs.NewValidationError("magiclink.RequestLink", "request", err)
	}
	var req LinkRequest
	if err := req.FromMap(body); err != nil {
		return err
	}

	if _, err := p.RequestLink(rctx.Ctx, req); err != nil {
		return err
	}
	return rctx.Response.JSON(http.StatusOK, behemoth.M{"status": "ok"})
}

// handleVerify returns Verify's error unchanged, and the router maps it: a
// refused link is a typed unauthorized error (401), and a hook handler's
// typed rejection keeps its own status.
func (p *Plugin) handleVerify(rctx *httpapi.RequestContext) error {
	var body behemoth.M
	if err := json.NewDecoder(rctx.Request.Body).Decode(&body); err != nil {
		return errs.NewValidationError("magiclink.Verify", "request", err)
	}
	var req VerifyRequest
	if err := req.FromMap(body); err != nil {
		return err
	}

	result, err := p.Verify(rctx.Ctx, req)
	if err != nil {
		return err
	}

	// The body every sign-in route answers with, plus the redirect, and
	// the session token the way RouterConfig.Carrier says.
	return httpapi.WriteSignIn(rctx, result.SignInResult, behemoth.M{keyRedirectURL: result.RedirectURL})
}

var _ httpapi.Plugin = (*Plugin)(nil)
