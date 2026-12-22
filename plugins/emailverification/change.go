package emailverification

import (
	"context"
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
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/utils"
)

// This file is the email change flow: a user's address is replaced only
// once the new one has confirmed, and the old one is told and can undo it.
//
// It is the safe way to change an address. The handlers in Register stay as
// the fallback for a write that changes the email directly: they keep
// EmailVerified honest, and do not make such a write safe.
//
//	request   the user, signed in recently, names a new address. Nothing in
//	          users changes. The current address gets a notice with a link
//	          that undoes the change, the new one a link that confirms it.
//	          The current address is reserved for the user (reserved_values)
//	          for as long as the first link works.
//	confirm   the new address follows its link: email and email_verified are
//	          written together.
//	revert    the old address follows its link, before or after the confirm:
//	          a pending change is dropped, an applied one is put back, and
//	          every session of the user ends.
//
// No table or column holds the pending change. Both addresses travel in the
// metadata of the two tokens. The confirm and the revert write the address
// guarded on the one they read, so that one of them that read the account
// before the other wrote it does not undo the other.

// The token kinds of the flow. Both are single use and kept in the
// database, with the user's id as subject, so Store.DeleteUser removes them
// with the user.
const (
	// TokenKindEmailChange is the link sent to the new address. Its
	// metadata holds the address the user had ("from") and the one asked
	// for ("to").
	TokenKindEmailChange models.TokenKind = "email_change"
	// TokenKindEmailChangeRevert is the link sent to the address the user
	// had when a change was requested. Its metadata holds that address
	// ("restore").
	TokenKindEmailChangeRevert models.TokenKind = "email_change_revert"
)

// Defaults of the flow's lifetimes.
const (
	// DefaultChangeTTL is how long the new address has to confirm.
	DefaultChangeTTL = time.Hour
	// DefaultRevertTTL is how long the old address can undo the change.
	DefaultRevertTTL = 72 * time.Hour
)

// The points of the flow. The after and failed points are audited.
const (
	// HookChangeRequestBefore runs on a change request: "userID", "email"
	// (the new address), "redirect_url" and "metadata". A handler may
	// rewrite the last two or stop the request.
	HookChangeRequestBefore core.HookPoint = "auth.emailChange.beforeRequest"
	// HookChangeRequestAfter runs once both messages are on their way,
	// with a *ChangeResult.
	HookChangeRequestAfter core.HookPoint = "auth.emailChange.afterRequest"
	// HookChangeRequestFailed fires for a request that started no change:
	// codes "issue_failed", "notice_failed", "email_taken", "send_failed" and
	// "rejected_by_hook".
	HookChangeRequestFailed core.HookPoint = "auth.emailChange.requestFailed"

	// HookChangeConfirmBefore runs before a change is applied. Veto only.
	HookChangeConfirmBefore core.HookPoint = "auth.emailChange.beforeConfirm"
	// HookChangeConfirmAfter runs once the address is changed, with the
	// *models.User.
	HookChangeConfirmAfter core.HookPoint = "auth.emailChange.afterConfirm"
	// HookChangeConfirmFailed fires for a confirm that was refused: codes
	// "invalid_link", "user_not_found", "email_changed", "email_taken" and
	// "rejected_by_hook".
	HookChangeConfirmFailed core.HookPoint = "auth.emailChange.confirmFailed"

	// HookChangeRevertBefore runs before a change is undone. Veto only.
	HookChangeRevertBefore core.HookPoint = "auth.emailChange.beforeRevert"
	// HookChangeRevertAfter runs once the change is undone and the user's
	// sessions have ended, with the *models.User.
	HookChangeRevertAfter core.HookPoint = "auth.emailChange.afterRevert"
	// HookChangeRevertFailed fires for a revert that was refused: codes
	// "invalid_link", "user_not_found", "email_taken" and "rejected_by_hook".
	HookChangeRevertFailed core.HookPoint = "auth.emailChange.revertFailed"
)

// PermissionEmailChange is the permission RequestChange requires: changing
// the caller's own email address. It is declared with the change flow.
const PermissionEmailChange core.Permission = "email:change"

// Names of the flow's rate-limit rules.
const (
	RuleChangeAddress        = "emailverification.change.address"         // change requests per client address
	RuleChangeConfirmAddress = "emailverification.change.confirm.address" // confirm attempts per client address
	RuleChangeRevertAddress  = "emailverification.change.revert.address"  // revert attempts per client address
	RuleChangeUser           = "emailverification.change.user"            // change requests per user, from any caller
)

// Paths of the flow's routes, below the router's base path.
const (
	PathChange        = "/email/change"
	PathChangeConfirm = "/email/change/confirm"
	PathChangeRevert  = "/email/change/revert"
)

// Keys of MailMessage.Data on the flow's two messages
// (core.MailEmailChange and core.MailEmailChangeNotice).
const (
	DataOldEmail = "old_email" // the address the account has
	DataNewEmail = "new_email" // the address that was asked for
)

// Keys of the tokens' metadata.
const (
	keyFrom    = "from"
	keyTo      = "to"
	keyRestore = "restore"
	keyUserID  = "userID"
)

// ErrorCodeInvalidChangeLink is the code of the error ConfirmChange and
// RevertChange return for a link they refuse: unknown, expired, already
// used, or overtaken by a later request or a revert.
const ErrorCodeInvalidChangeLink = "invalid_email_change_link"

// ErrorCodeEmailTaken is the code of the conflict error ConfirmChange and
// RevertChange return when the address they would write belongs to another
// account by now.
const ErrorCodeEmailTaken = "email_taken"

// SessionRevokedEmailChangeReverted is the revoke reason of the sessions
// that end when an email change is undone.
const SessionRevokedEmailChangeReverted = "email_change_reverted"

// ErrNoAccount is returned by RequestChange when the user the caller acts
// for does not exist.
var ErrNoAccount = errors.New("emailverification: no account matches")

// ChangeRequest is the input of RequestChange.
//
// It implements [behemoth.Serializable], which is how WithLifecycle turns it
// into the auth.emailChange.beforeRequest payload and back.
type ChangeRequest struct {
	// NewEmail is the address to change to. The address that changes is
	// the one of the user the caller acts for.
	NewEmail string
	// RedirectURL is where the application should send the user after the
	// new address has confirmed. Optional, and checked like
	// SendRequest.RedirectURL. ConfirmChange returns it.
	RedirectURL string
	// Metadata is passed to the mail sender as it is, on both messages.
	// Optional.
	Metadata behemoth.M

	// userID is the user whose address changes: the one the caller acts
	// for, set by RequestChange. It is in the payload as "userID".
	userID string
	// inFlow is set once the request has entered the flow. FromMap then
	// reads a rewritten payload and not a request body.
	inFlow bool
}

// ToMap returns the request as a hook payload.
func (r *ChangeRequest) ToMap() (map[string]any, error) {
	m := map[string]any{keyUserID: r.userID, keyEmail: r.NewEmail, keyRedirectURL: r.RedirectURL}
	if r.Metadata != nil {
		m[keyMetadata] = r.Metadata
	}
	return m, nil
}

// FromMap sets the request from a request body or a rewritten payload. From
// a payload only the redirect URL and the metadata are taken: whose address
// changes, and to what, is not a handler's to decide. From a body the user
// is not read either; it is the caller's.
func (r *ChangeRequest) FromMap(data map[string]any) error {
	email, redirect, metadata, err := requestFields("emailverification.RequestChange", data)
	if err != nil {
		return err
	}
	if !r.inFlow {
		r.NewEmail = email
	}
	r.RedirectURL, r.Metadata = redirect, metadata
	return nil
}

// ChangeResult is what RequestChange returns and what handlers on
// auth.emailChange.afterRequest receive. It does not hold a token.
type ChangeResult struct {
	// Sent says whether the confirmation link was handed to the mail sender.
	// When it is false, Reason says why (ReasonEmailTaken, ReasonIssueFailed
	// or ReasonSendFailed) and the other fields are empty. The current
	// address has been sent its notice either way. Don't pass Sent or Reason
	// on to a client: they tell whether another account has the new address.
	Sent   bool
	Reason string

	UserID    string
	OldEmail  string
	NewEmail  string
	TokenID   string    // the confirmation token's id
	ExpiresAt time.Time // when the confirmation link stops working
}

// AuditSubject implements [core.AuditSubject]: a change is about its user.
func (r *ChangeResult) AuditSubject() (subjectType, subjectID string) {
	if r == nil || r.UserID == "" {
		return "", ""
	}
	return models.UserTable, r.UserID
}

// ConfirmChangeRequest is the input of ConfirmChange.
type ConfirmChangeRequest struct {
	// Token is the "token" query parameter of the link the new address got.
	// Required.
	Token string
}

// FromMap sets the request from a request body. A missing token is left
// empty, for ConfirmChange to refuse. One that is not a string is a
// validation error.
func (r *ConfirmChangeRequest) FromMap(data map[string]any) error {
	token, err := stringField("emailverification.ConfirmChange", data, keyToken)
	if err != nil {
		return err
	}
	r.Token = token
	return nil
}

// RevertChangeRequest is the input of RevertChange.
type RevertChangeRequest struct {
	// Token is the "token" query parameter of the link in the notice the old
	// address got. Required.
	Token string
}

// FromMap sets the request from a request body. A missing token is left
// empty, for RevertChange to refuse. One that is not a string is a
// validation error.
func (r *RevertChangeRequest) FromMap(data map[string]any) error {
	token, err := stringField("emailverification.RevertChange", data, keyToken)
	if err != nil {
		return err
	}
	r.Token = token
	return nil
}

// changeTokenInput is the input of the wrapped confirm and revert flows.
// Its payload is "email", the address the token would write, when the token
// names one. The token is not in the payload and nothing is read back.
type changeTokenInput struct {
	token string
	email string
}

func (v *changeTokenInput) ToMap() (map[string]any, error) {
	m := map[string]any{}
	if v.email != "" {
		m[keyEmail] = v.email
	}
	return m, nil
}

func (v *changeTokenInput) FromMap(map[string]any) error { return nil }

// changeEnabled reports whether the application turned the flow on.
func (p *Plugin) changeEnabled() bool {
	return p.opts.changeEnabled()
}

// changeEnabled reports whether o turns the flow on: it sets ChangeLinkURL,
// RevertLinkURL, or both.
func (o Options) changeEnabled() bool {
	return o.ChangeLinkURL != "" || o.RevertLinkURL != ""
}

// validateChange returns a configuration error, with the operation op, for
// the first option of the flow that is wrong: only one of the two pages, a
// negative ChangeTTL or RevertTTL, a page that isn't an absolute http or
// https URL, or a ChangeLimit whose Max or Window isn't above zero.
// Options.Validate calls it when the flow is on, with the defaults set.
func (o Options) validateChange(op string) error {
	if o.ChangeLinkURL == "" || o.RevertLinkURL == "" {
		return errs.NewConfigurationError(op,
			"Options.ChangeLinkURL and Options.RevertLinkURL go together: the email change flow needs both pages", nil)
	}
	if o.ChangeTTL < 0 || o.RevertTTL < 0 {
		return errs.NewConfigurationError(op,
			fmt.Sprintf("Options.ChangeTTL (%s) and Options.RevertTTL (%s) can't be negative", o.ChangeTTL, o.RevertTTL), nil)
	}
	if _, err := parseLinkURL(op, "ChangeLinkURL", o.ChangeLinkURL); err != nil {
		return err
	}
	if _, err := parseLinkURL(op, "RevertLinkURL", o.RevertLinkURL); err != nil {
		return err
	}
	if l := o.ChangeLimit; l.Max <= 0 || l.Window <= 0 {
		return errs.NewConfigurationError(op,
			fmt.Sprintf("Options.ChangeLimit has Max %d and Window %s: set both above zero, or neither for the default", l.Max, l.Window), nil)
	}
	return nil
}

// declareChange declares what the flow needs: its two token kinds, nine
// points and four rate-limit rules.
func (p *Plugin) declareChange(ic *core.PluginInitContext, perAddress core.Limit) error {
	if err := ic.Permissions.Declare(core.PermissionDef{
		Name: PermissionEmailChange, Kind: core.PermissionSelf, Description: "Change the email address of your account",
	}); err != nil {
		return err
	}
	for _, def := range []core.TokenKindDef{
		{Kind: TokenKindEmailChange, SingleUse: true, DefaultTTL: p.opts.ChangeTTL, Backend: core.TokenBackendDB},
		{Kind: TokenKindEmailChangeRevert, SingleUse: true, DefaultTTL: p.opts.RevertTTL, Backend: core.TokenBackendDB},
	} {
		if err := ic.Tokens.Declare(def); err != nil {
			return err
		}
	}

	for _, flow := range [][3]core.HookPoint{
		{HookChangeRequestBefore, HookChangeRequestAfter, HookChangeRequestFailed},
		{HookChangeConfirmBefore, HookChangeConfirmAfter, HookChangeConfirmFailed},
		{HookChangeRevertBefore, HookChangeRevertAfter, HookChangeRevertFailed},
	} {
		for _, def := range []core.HookPointDef{
			{Point: flow[0], Phase: core.BeforeHookPhase},
			{Point: flow[1], Phase: core.AfterHookPhase, Audit: &core.AuditSpec{}},
			{Point: flow[2], Phase: core.FailedHookPhase, Audit: &core.AuditSpec{}},
		} {
			if err := ic.Hooks.Declare(def); err != nil {
				return err
			}
		}
	}

	// Per client address on each flow's before point. Per user on the
	// request: every request mails the current address, whoever makes it.
	for _, rule := range []core.HookRateLimitRule{
		{Name: RuleChangeAddress, Point: HookChangeRequestBefore, KeyFunc: core.KeyByClientIP(), Limit: perAddress},
		{Name: RuleChangeConfirmAddress, Point: HookChangeConfirmBefore, KeyFunc: core.KeyByClientIP(), Limit: perAddress},
		{Name: RuleChangeRevertAddress, Point: HookChangeRevertBefore, KeyFunc: core.KeyByClientIP(), Limit: perAddress},
		{Name: RuleChangeUser, Point: HookChangeRequestBefore, KeyFunc: core.KeyByValues(hooks.HookValueUserID), Limit: p.opts.ChangeLimit},
	} {
		if err := ic.RateLimits.DeclareHookRateLimitRule(rule); err != nil {
			return err
		}
	}
	return nil
}

// initChange keeps the flow's two pages and wraps its three flows. Init
// calls it when the flow is on, after Options.Validate has checked the
// flow's options.
func (p *Plugin) initChange(ac *core.AuthContext) error {
	p.changeURL, _ = url.Parse(p.opts.ChangeLinkURL)
	p.revertURL, _ = url.Parse(p.opts.RevertLinkURL)
	p.changeRequest = core.WithLifecycle(ac.Dispatcher, HookChangeRequestBefore, HookChangeRequestAfter, HookChangeRequestFailed, p.changeRequestBody)
	p.changeConfirm = core.WithLifecycle(ac.Dispatcher, HookChangeConfirmBefore, HookChangeConfirmAfter, HookChangeConfirmFailed, p.changeConfirmBody)
	p.changeRevert = core.WithLifecycle(ac.Dispatcher, HookChangeRevertBefore, HookChangeRevertAfter, HookChangeRevertFailed, p.changeRevertBody)
	return nil
}

// changeRoutes returns the flow's routes. A request needs a fresh session:
// a stolen session that is hours old can't start a change. The other two
// are opened from a mailbox, by whoever holds the link, and need none.
func (p *Plugin) changeRoutes() []httpapi.Route {
	return []httpapi.Route{
		// No session middleware: RequestChange requires a fresh caller itself.
		{Method: http.MethodPost, Path: PathChange, Handler: p.handleChange},
		{Method: http.MethodPost, Path: PathChangeConfirm, Handler: p.handleChangeConfirm},
		{Method: http.MethodPost, Path: PathChangeRevert, Handler: p.handleChangeRevert},
	}
}

// changeOperation is operation for the change flow: it also refuses when
// the flow is off.
func (p *Plugin) changeOperation(ctx context.Context, op string) (*core.HookContext, error) {
	hctx, err := p.operation(ctx, op)
	if err != nil {
		return nil, err
	}
	if p.changeURL == nil {
		return nil, errs.NewConfigurationError(op,
			"the email change flow is off; set Options.ChangeLinkURL and Options.RevertLinkURL", nil)
	}
	return hctx, nil
}

// RequestChange starts a change of the caller's email to req.NewEmail. The
// user's address does not change yet. Two messages go out:
//
//   - to the current address, a notice (core.MailEmailChangeNotice) with a
//     link that undoes the change for Options.RevertTTL. The call waits for
//     the mail sender to take it: without the notice there is no change.
//   - to the new address, a link that confirms it (core.MailEmailChange),
//     in the background.
//
// A new request replaces the user's pending one. It fires
// auth.emailChange.beforeRequest, .afterRequest and .requestFailed.
//
// A nil error means that the notice went out, and not that the confirmation
// did: check Sent in the result. When it is false, Reason is one of these:
//
//   - ReasonEmailTaken: the address belongs to another account, or is
//     reserved for one.
//   - ReasonIssueFailed: the confirmation token could not be issued.
//   - ReasonSendFailed: the confirmation could not be queued.
//
// The cause of a failure is logged, and handlers on
// auth.emailChange.requestFailed receive it.
//
// The errors do not depend on whether another account has the address, so a
// route can return them to a client. They include ErrNoAccount for an
// unknown user, and a notice that could not be sent. An address of the wrong
// shape, the address the account already has, and a redirect URL outside the
// trusted origins are validation errors. The result does depend on it, so a
// route must answer the same for every result.
//
// The caller needs PermissionEmailChange, with a fresh session
// (Access.RequireFreshUser): a stolen long-lived session is not enough to
// move the account to another address. A caller that is not signed in gets
// the reason as a session error, and a session that is too old
// errs.CodeSessionNotFresh. Code in the process acts for a user with
// identity.System(name).For(userID), which passes without a session.
//
// It is the flow behind POST /email/change.
func (p *Plugin) RequestChange(ctx context.Context, req ChangeRequest) (*ChangeResult, error) {
	const op = "emailverification.RequestChange"
	hctx, err := p.changeOperation(ctx, op)
	if err != nil {
		return nil, err
	}
	userID, err := p.authContext.Access.RequireFreshUser(ctx, PermissionEmailChange)
	if err != nil {
		return nil, err
	}
	req.userID = userID
	// Published for the rule per user, and for the audit events' subject.
	hctx.Values[hooks.HookValueUserID] = userID
	req.NewEmail = store.NormalizeEmail(req.NewEmail)
	req.inFlow = true
	result, err := p.changeRequest(hctx, req)
	if notSent, ok := errors.AsType[*notSentError](err); ok {
		if notSent.cause != nil {
			// The result does not carry the cause, so this line reports it.
			p.log.Error(ctx, "the confirmation of an email change was not sent", telemetry.ErrorFields(notSent.cause))
		}
		return &ChangeResult{Reason: notSent.reason}, nil
	}
	return result, err
}

// changeRequestBody returns a *notSentError for every outcome that depends
// on whether another account has the new address.
func (p *Plugin) changeRequestBody(hctx *core.HookContext, req ChangeRequest) (*ChangeResult, error) {
	const op = "emailverification.RequestChange"
	ac := hctx.Auth

	newEmail := req.NewEmail
	if !utils.IsValidEmail(newEmail) {
		return nil, errs.NewInvalidInputError(op, keyEmail, "invalid email", nil)
	}
	if req.RedirectURL != "" && !core.TrustedRedirect(ac.Origins, req.RedirectURL) {
		return nil, errs.NewInvalidInputError(op, "redirect_url", "redirect URL is not allowed", nil)
	}
	user, err := ac.Store.FindUserByID(hctx.Ctx, req.userID)
	if err != nil {
		if errs.IsNotFound(err) {
			return nil, ErrNoAccount
		}
		return nil, err
	}
	current := store.NormalizeEmail(user.Email)
	if newEmail == current {
		return nil, errs.NewInvalidInputError(op, keyEmail, "this is already the account's email", nil)
	}

	fail := func(code string, cause error) error {
		return ac.Dispatcher.Fail(hctx, HookChangeRequestFailed, core.FailureReason{
			Code: code, Cause: cause, SubjectType: models.UserTable, SubjectID: user.ID,
		})
	}
	// failed is for what goes wrong before the new address is looked up. It
	// can go wrong for any address, so it is an error of the flow.
	failed := func(code string, cause error) error {
		if err := fail(code, cause); err != nil {
			return err
		}
		return cause
	}
	// notSent is for an address that is taken, and for what can only go
	// wrong for one that is free.
	notSent := func(reason string, cause error) error {
		if err := fail(reason, cause); err != nil {
			return err
		}
		return &notSentError{reason: reason, cause: cause}
	}
	revoke := func(token *models.Token) {
		if err := ac.TokenManager.Revoke(hctx.Ctx, token.ID); err != nil {
			p.log.Warn(hctx.Ctx, "a link of a failed email change request was not revoked", telemetry.ErrorFields(err))
		}
	}
	data := behemoth.M{DataOldEmail: current, DataNewEmail: newEmail}

	// One pending change per user: a new request replaces the earlier one.
	// Revert links are never replaced. Each belongs to the request that
	// issued it, and an older one has to outlive every newer request (see
	// changeRevertBody).
	if err := ac.TokenManager.RevokeAllForSubject(hctx.Ctx, TokenKindEmailChange, user.ID); err != nil {
		return nil, failed("issue_failed", err)
	}

	// The notice comes first, and the request waits for it. It is what
	// lets the owner of the account stop a change they did not ask for, so
	// a change whose notice could not be handed over does not start.
	revert, rawRevert, err := ac.TokenManager.Issue(hctx.Ctx, TokenKindEmailChangeRevert, user.ID, behemoth.M{keyRestore: current})
	if err != nil {
		return nil, failed("issue_failed", err)
	}
	// The address is kept for the account for as long as this link can put
	// it back, so that no other account takes it in the meantime. The
	// account holds it until the confirm, so reserving it now leaves no
	// moment in which it is free and not reserved. A request that fails
	// later leaves the reservation to expire: an earlier request's link may
	// need it.
	if err := ac.Store.ReserveValue(hctx.Ctx, models.UserEmail, current, user.ID, revert.ExpiresAt); err != nil {
		revoke(revert)
		return nil, failed("issue_failed", err)
	}
	err = ac.Mailer.Send(hctx.Ctx, core.MailMessage{
		Kind: core.MailEmailChangeNotice, To: current, URL: withToken(p.revertURL, rawRevert), Token: rawRevert,
		ExpiresAt: revert.ExpiresAt, User: user, Data: data, Metadata: req.Metadata,
	})
	if err != nil {
		revoke(revert)
		return nil, failed("notice_failed", fmt.Errorf("emailverification: send change notice: %w", err))
	}

	// Checked after the notice, so that a request for an address that is
	// taken does the same work as one for a free address up to here. The
	// new address is not reserved: the confirm checks again, by writing it.
	// An address reserved for another account, which changed away from it
	// and can still take it back, is taken too. Both lookups run for every
	// address: if the second ran only for one that no user has, an error
	// from it would tell that the address is free.
	_, holderErr := ac.Store.FindUserByEmail(hctx.Ctx, newEmail)
	if holderErr != nil && !errs.IsNotFound(holderErr) {
		return nil, holderErr
	}
	reservedErr := ac.Store.CheckReservedValue(hctx.Ctx, models.UserEmail, newEmail, user.ID)
	if reservedErr != nil && !errs.IsDuplicateKey(reservedErr) {
		return nil, reservedErr
	}
	if holderErr == nil || reservedErr != nil {
		return nil, notSent(ReasonEmailTaken, nil)
	}

	meta := behemoth.M{keyFrom: current, keyTo: newEmail}
	if req.RedirectURL != "" {
		meta[keyRedirectURL] = req.RedirectURL
	}
	token, rawToken, err := ac.TokenManager.Issue(hctx.Ctx, TokenKindEmailChange, user.ID, meta)
	if err != nil {
		return nil, notSent(ReasonIssueFailed, err)
	}
	// In the background, like a verification link: if it is lost, the user
	// asks again. An error here means the message was not queued.
	err = ac.Mailer.SendAsync(hctx.Ctx, core.MailMessage{
		Kind: core.MailEmailChange, To: newEmail, URL: withToken(p.changeURL, rawToken), Token: rawToken,
		ExpiresAt: token.ExpiresAt, User: user, Data: data, Metadata: req.Metadata,
	})
	if err != nil {
		revoke(token)
		return nil, notSent(ReasonSendFailed, fmt.Errorf("emailverification: queue change link: %w", err))
	}

	return &ChangeResult{Sent: true, UserID: user.ID, OldEmail: current, NewEmail: newEmail, TokenID: token.ID, ExpiresAt: token.ExpiresAt}, nil
}

// errInvalidChangeLink is the one answer to every confirm or revert link
// that is refused. It is typed (unauthorized, 401).
func errInvalidChangeLink(op string) error {
	return errs.NewUnauthorized(op, ErrorCodeInvalidChangeLink, "invalid or expired link")
}

// errEmailTaken is the typed conflict (409) of a confirm or a revert whose
// address another account holds by now. Whoever sees it holds a link that
// was mailed to that address, so it tells them nothing new about it.
func errEmailTaken(op string) error {
	return &errs.DomainError{
		Category: errs.CategoryConflict, Op: op, Code: ErrorCodeEmailTaken,
		PublicMessage:   "this email address is not available",
		InternalMessage: op + ": the address belongs to another account",
	}
}

// readChangeToken reads a confirm or revert token without consuming it, for
// what the before point needs: the user in Values (the audit events'
// subject), and the address the token would write in the payload. A token
// that does not check out still goes through the flow, which refuses it and
// fires the failed point.
func (p *Plugin) readChangeToken(hctx *core.HookContext, kind models.TokenKind, rawToken, emailKey string) (*models.Token, changeTokenInput, error) {
	in := changeTokenInput{token: rawToken}
	token, err := p.authContext.TokenManager.Verify(hctx.Ctx, kind, rawToken)
	if err != nil {
		if !isTokenRejection(err) {
			return nil, in, err
		}
		return nil, in, nil
	}
	in.email, _ = token.MetadataJSON[emailKey].(string)
	hctx.Values[hooks.HookValueUserID] = fmt.Sprint(token.Subject)
	return token, in, nil
}

// ConfirmChange applies the change a link sent to the new address stands
// for. The user's email becomes the new address, marked verified: following
// the link shows who controls it. It fires auth.emailChange.beforeConfirm,
// .afterConfirm and .confirmFailed.
//
// A link that is unknown, expired, used, or replaced by a later request
// gets one error, with the code ErrorCodeInvalidChangeLink. So does one
// whose user is gone or no longer has the address the request started from
// (a revert, or another change, came first). When another account took the
// new address in the meantime, the error is a conflict with the code
// ErrorCodeEmailTaken. A request without a token is a validation error, and
// fires no hook point.
//
// The user's sessions are left as they are. It is the flow behind
// POST /email/change/confirm.
func (p *Plugin) ConfirmChange(ctx context.Context, req ConfirmChangeRequest) (*VerifyResult, error) {
	const op = "emailverification.ConfirmChange"
	hctx, err := p.changeOperation(ctx, op)
	if err != nil {
		return nil, err
	}
	if req.Token == "" {
		return nil, errs.NewInvalidInputError(op, keyToken, "token is required", nil)
	}
	token, in, err := p.readChangeToken(hctx, TokenKindEmailChange, req.Token, keyTo)
	if err != nil {
		return nil, err
	}
	var redirect string
	if token != nil {
		redirect, _ = token.MetadataJSON[keyRedirectURL].(string)
	}
	user, err := p.changeConfirm(hctx, in)
	if err != nil {
		return nil, err
	}
	return &VerifyResult{User: user, RedirectURL: redirect}, nil
}

// refuseChange fires point for a confirm or a revert that is refused, and
// returns result, the error the caller is given. userID is the audit
// event's subject, when the token named a user.
func refuseChange(hctx *core.HookContext, point core.HookPoint, code string, cause error, userID string, result error) error {
	reason := core.FailureReason{Code: code, Cause: cause}
	if userID != "" {
		reason.SubjectType, reason.SubjectID = models.UserTable, userID
	}
	if failErr := hctx.Auth.Dispatcher.Fail(hctx, point, reason); failErr != nil {
		return failErr
	}
	return result
}

func (p *Plugin) changeConfirmBody(hctx *core.HookContext, in changeTokenInput) (*models.User, error) {
	const op = "emailverification.ConfirmChange"
	ac := hctx.Auth
	refuse := func(code string, cause error, userID string, result error) error {
		return refuseChange(hctx, HookChangeConfirmFailed, code, cause, userID, result)
	}

	token, err := ac.TokenManager.Consume(hctx.Ctx, TokenKindEmailChange, in.token)
	if err != nil {
		if !isTokenRejection(err) {
			return nil, err // infra error: not a bad link
		}
		return nil, refuse("invalid_link", err, "", errInvalidChangeLink(op))
	}
	userID := fmt.Sprint(token.Subject)
	user, err := ac.Store.FindUserByID(hctx.Ctx, userID)
	if err != nil {
		if !errs.IsNotFound(err) {
			return nil, err
		}
		return nil, refuse("user_not_found", nil, userID, errInvalidChangeLink(op))
	}

	// The request was made for the address the user had then. If the
	// account has another one by now, a revert or another change came
	// first, and this link no longer says what the user wants.
	from, _ := token.MetadataJSON[keyFrom].(string)
	to, _ := token.MetadataJSON[keyTo].(string)
	if to == "" || from != store.NormalizeEmail(user.Email) {
		return nil, refuse("email_changed", nil, userID, errInvalidChangeLink(op))
	}

	// Both columns in one write. The plugin's own data.user.beforeUpdate
	// handler leaves an update that sets the flag alone, and its
	// data.user.updated handler sends nothing to a verified user.
	//
	// The write is guarded on the address that was read. A revert or another
	// change that wrote the account since then gets this confirm the answer
	// it would have got had it come after them.
	//
	// Deferred: a revert that finds the account at the address it restores
	// writes nothing, so it does not change what the guard checks. A confirm
	// of a change from that address, whose link was used before the revert
	// revoked it, still writes after the revert. See docs/ongoing.md, "A
	// confirm can still land after a revert that had nothing to write".
	updated, err := ac.Store.UpdateUserIfEmail(hctx.Ctx, user.ID, user.Email, behemoth.M{models.UserEmail: to, models.UserEmailVerified: true})
	switch {
	case err == nil:
		return updated, nil
	case errs.IsDuplicateKey(err):
		return nil, refuse("email_taken", err, userID, errEmailTaken(op))
	case errs.IsNotFound(err): // the address changed since the read, or the user is gone
		return nil, refuse("email_changed", nil, userID, errInvalidChangeLink(op))
	}
	return nil, err
}

// RevertChange undoes an email change, with the link in the notice the old
// address got. It works before the new address has confirmed and after, for
// Options.RevertTTL:
//
//   - the user's pending change is dropped;
//   - if the address was changed, the old one is put back, marked verified:
//     following the link shows who controls it;
//   - revert links issued after this one stop working, so that whoever made
//     the later requests can't undo this;
//   - every session of the user ends (SessionRevokedEmailChangeReverted).
//     The change was asked for from one of them.
//
// It fires auth.emailChange.beforeRevert, .afterRevert and .revertFailed.
// A link that is unknown, expired or used gets the error with the code
// ErrorCodeInvalidChangeLink, and so does one that a revert by an older link
// stops while it runs. The old address is reserved for the user while the
// link works. When a write that bypassed the reservation gave it to another
// account, it can't be put back: the sessions still end, and the error is a
// conflict with the code ErrorCodeEmailTaken. A request without a token is a
// validation error, and fires no hook point.
//
// It is the flow behind POST /email/change/revert.
func (p *Plugin) RevertChange(ctx context.Context, req RevertChangeRequest) (*models.User, error) {
	const op = "emailverification.RevertChange"
	hctx, err := p.changeOperation(ctx, op)
	if err != nil {
		return nil, err
	}
	if req.Token == "" {
		return nil, errs.NewInvalidInputError(op, keyToken, "token is required", nil)
	}
	_, in, err := p.readChangeToken(hctx, TokenKindEmailChangeRevert, req.Token, keyRestore)
	if err != nil {
		return nil, err
	}
	return p.changeRevert(hctx, in)
}

func (p *Plugin) changeRevertBody(hctx *core.HookContext, in changeTokenInput) (*models.User, error) {
	const op = "emailverification.RevertChange"
	ac := hctx.Auth
	refuse := func(code string, cause error, userID string, result error) error {
		return refuseChange(hctx, HookChangeRevertFailed, code, cause, userID, result)
	}

	token, err := ac.TokenManager.Consume(hctx.Ctx, TokenKindEmailChangeRevert, in.token)
	if err != nil {
		if !isTokenRejection(err) {
			return nil, err // infra error: not a bad link
		}
		return nil, refuse("invalid_link", err, "", errInvalidChangeLink(op))
	}
	userID := fmt.Sprint(token.Subject)
	restore, _ := token.MetadataJSON[keyRestore].(string)
	if _, err := ac.Store.FindUserByID(hctx.Ctx, userID); err != nil {
		if !errs.IsNotFound(err) {
			return nil, err
		}
		return nil, refuse("user_not_found", nil, userID, errInvalidChangeLink(op))
	}
	if restore == "" {
		return nil, refuse("invalid_link", nil, userID, errInvalidChangeLink(op))
	}

	// A change that has not been confirmed yet is dropped.
	if err := ac.TokenManager.RevokeAllForSubject(hctx.Ctx, TokenKindEmailChange, userID); err != nil {
		return nil, err
	}
	released, err := p.revokeLaterReverts(hctx, token)
	if err != nil {
		return nil, err
	}

	user, outcome, err := p.restoreAddress(hctx, token, restore)
	if err != nil {
		return nil, err
	}
	if outcome == restoreOvertaken {
		// An older link ran while this one did, and revoked it. That revert
		// put its own address back and ended the sessions.
		return nil, refuse("invalid_link", nil, userID, errInvalidChangeLink(op))
	}
	if outcome == restoreGone {
		return nil, refuse("user_not_found", nil, userID, errInvalidChangeLink(op))
	}

	// The account holds the address again, so its reservation is not
	// needed, and neither are those of the links this revert revoked.
	if outcome == restored {
		released = append(released, restore)
	}
	for _, address := range released {
		if err := ac.Store.ReleaseReservedValue(hctx.Ctx, models.UserEmail, address, userID); err != nil {
			return nil, err
		}
	}

	// Whoever asked for the change had a session. All of them end, also
	// when the address could not be put back.
	if err := ac.SessionManager.RevokeAllForUser(hctx.Ctx, userID, SessionRevokedEmailChangeReverted, ""); err != nil {
		return nil, err
	}
	if outcome == restoreTaken {
		return nil, refuse("email_taken", nil, userID, errEmailTaken(op))
	}
	return user, nil
}

// revokeLaterReverts revokes the revert links of token's user that were
// issued after token. Left alive, the one sent to the address this revert
// removes would put that address back. Older links are kept: their
// addresses held the account before this one did, and a later link must not
// be able to cancel them. "Not before" and not "after", because some
// databases keep the creation time to the second.
//
// A link that was used is revoked too: its revert may be running right now,
// and restoreAddress has it check, before each write, that its link was not
// revoked. It returns the addresses that only the revoked links could have
// put back, whose reservations can go.
func (p *Plugin) revokeLaterReverts(hctx *core.HookContext, token *models.Token) ([]string, error) {
	ac := hctx.Auth
	userID := fmt.Sprint(token.Subject)
	// From the store: the token manager lists the usable links only. The
	// kind is kept in the database.
	links, err := ac.Store.ListUnrevokedTokensForSubject(hctx.Ctx, TokenKindEmailChangeRevert, userID)
	if err != nil {
		return nil, err
	}
	kept := map[string]bool{}
	var revoked []string
	for _, link := range links {
		if link.ID == token.ID {
			continue
		}
		address, _ := link.MetadataJSON[keyRestore].(string)
		if link.CreatedAt.Before(token.CreatedAt) {
			if link.ConsumedAt == nil {
				kept[address] = true
			}
			continue
		}
		if err := ac.TokenManager.Revoke(hctx.Ctx, link.ID); err != nil {
			return nil, err
		}
		if link.ConsumedAt == nil { // a used link's address was released when it was used
			revoked = append(revoked, address)
		}
	}
	released := revoked[:0]
	for _, address := range revoked {
		if !kept[address] {
			released = append(released, address)
		}
	}
	return released, nil
}

// restoreOutcome is how restoreAddress ended.
type restoreOutcome int

const (
	restored         restoreOutcome = iota // the account has the address, written now or already
	restoreTaken                           // another account holds the address
	restoreOvertaken                       // an older link revoked this one while it ran
	restoreGone                            // the user was deleted while it ran
)

// restoreAttempts bounds the writes restoreAddress retries. Each retry means
// another write to the account's address landed between a read and a write
// of this revert; after the revert has revoked the pending changes and the
// later links, only operations already running can do that.
const restoreAttempts = 8

// restoreAddress puts restore back on the account token's user, with
// email_verified set: following the link shows who controls the address.
//
// Each attempt reads the user, checks that token has not been revoked, and
// writes guarded on the address it read, so that a write made in between,
// by a confirm or a revert that started before this one, is not
// overwritten by a decision made without it. The check comes after the read:
// an older revert revokes this link before it writes, so a read that sees
// that write is followed by a check that sees the revocation.
func (p *Plugin) restoreAddress(hctx *core.HookContext, token *models.Token, restore string) (*models.User, restoreOutcome, error) {
	ac := hctx.Auth
	userID := fmt.Sprint(token.Subject)
	for range restoreAttempts {
		user, err := ac.Store.FindUserByID(hctx.Ctx, userID)
		if errs.IsNotFound(err) {
			return nil, restoreGone, nil
		}
		if err != nil {
			return nil, 0, err
		}
		own, err := ac.Store.FindTokenByID(hctx.Ctx, token.ID)
		if err != nil {
			return nil, 0, err
		}
		if own.RevokedAt != nil {
			return nil, restoreOvertaken, nil
		}
		if store.NormalizeEmail(user.Email) == restore {
			// Nothing to write. Deferred: so nothing trips the guard of a
			// confirm of a change from this address that is still running;
			// see changeConfirmBody.
			return user, restored, nil
		}
		updated, err := ac.Store.UpdateUserIfEmail(hctx.Ctx, user.ID, user.Email, behemoth.M{models.UserEmail: restore, models.UserEmailVerified: true})
		switch {
		case err == nil:
			return updated, restored, nil
		case errs.IsDuplicateKey(err):
			// The address was reserved for this account, so only a write
			// that bypassed the reservation, or one made after it expired,
			// took it.
			return user, restoreTaken, nil
		case !errs.IsNotFound(err):
			return nil, 0, err
		}
		// The address changed since the read: read again.
	}
	return nil, 0, fmt.Errorf("emailverification: the address of user %s still changed under the revert after %d attempts", userID, restoreAttempts)
}

// handleChange decodes the request and calls RequestChange, which takes the
// user from the caller and requires a fresh session. It answers every result
// of the flow with the same 200, so a signed-in user can't use it to learn
// which addresses have an account.
func (p *Plugin) handleChange(rctx *httpapi.RequestContext) error {
	var req ChangeRequest
	if err := decode(rctx, "emailverification.RequestChange", &req); err != nil {
		return err
	}
	if _, err := p.RequestChange(rctx.Ctx, req); err != nil {
		return err
	}
	return rctx.Response.JSON(http.StatusOK, behemoth.M{"status": "ok"})
}

func (p *Plugin) handleChangeConfirm(rctx *httpapi.RequestContext) error {
	var req ConfirmChangeRequest
	if err := decode(rctx, "emailverification.ConfirmChange", &req); err != nil {
		return err
	}
	result, err := p.ConfirmChange(rctx.Ctx, req)
	if err != nil {
		return err
	}
	user, err := rctx.Auth.Public.Of(result.User) // the public columns, not the model
	if err != nil {
		return err
	}
	return rctx.Response.JSON(http.StatusOK, behemoth.M{httpapi.SignInUserKey: user, keyRedirectURL: result.RedirectURL})
}

// handleChangeRevert answers without the user: the caller holds a link from
// a mailbox and no session, and every session has just ended.
func (p *Plugin) handleChangeRevert(rctx *httpapi.RequestContext) error {
	var req RevertChangeRequest
	if err := decode(rctx, "emailverification.RevertChange", &req); err != nil {
		return err
	}
	if _, err := p.RevertChange(rctx.Ctx, req); err != nil {
		return err
	}
	return rctx.Response.JSON(http.StatusOK, behemoth.M{"status": "reverted"})
}
