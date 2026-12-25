// Package auth implements Behemoth's credential services: the session manager,
// the token and code managers with the token catalog, session tokens for
// other services, the authenticator, and Access. The contracts it implements
// are in package core, and their HTTP routes in package httpapi.
package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/identity"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/utils"
)

type DefaultSessionManager struct {
	st     *store.Store
	kv     behemoth.KeyValueStorage
	vc     core.VersionedCache // kv's capability, nil without it: see cacheSet
	crypto crypto.Services
	cfg    core.SessionConfig
	disp   core.Dispatcher
	tel    *telemetry.Telemetry
	auth   *core.AuthContext
}

func cacheKey(lookupHash string) string { return "session:" + lookupHash }

// goneValue is what the session cache holds under the key of a session that
// no longer has that key: one deleted with its user, or the pending token of
// a promoted session. A lookup reads it as NotFound. See ADR-0011.
const goneValue = "gone"

// deletedVersion is the version of the gone value of a deleted session.
// Deletion is final, so no copy of the session can replace it.
const deletedVersion = math.MaxInt64

// maxWriteAttempts bounds the guarded writes of a revoke or a promotion that
// lose to a concurrent update of the session and retry.
const maxWriteAttempts = 5

// NewSessionManager builds the default SessionManager. auth is the
// AuthContext the manager belongs to; it is only handed to hook handlers as
// HookContext.Auth and is not read during construction, so Boot may pass it
// before all of its fields are set.
//
// A new session's IP address and user agent come from the caller on the
// context Create is given (see requestMeta), so a session records the
// address the transport resolved.
//
// The manager takes every session time from the store's clock (st.Now), in
// UTC, both what it writes and what it compares. The session limit compares
// expires_at in the database, and SQLite stores a time as text with its zone:
// expiries stamped in local time would compare wrongly with the store's
// clock there.
func NewSessionManager(
	st *store.Store,
	kv behemoth.KeyValueStorage,
	crypto crypto.Services,
	cfg core.SessionConfig,
	disp core.Dispatcher,
	tel *telemetry.Telemetry,
	auth *core.AuthContext,
) core.SessionManager {
	vc, _ := kv.(core.VersionedCache)
	return &DefaultSessionManager{
		st:     st,
		kv:     kv,
		vc:     vc,
		crypto: crypto,
		cfg:    cfg.WithDefaults(), // a zero field means its default, here and nowhere else
		disp:   disp,
		tel:    telemetry.OrDefault(tel).Named("session"),
		auth:   auth,
	}
}

// requestMeta returns the IP address and user agent a new session records.
// A value set in meta is used as it is. An empty one is taken from the
// caller on ctx, which the transport filled (identity.Peer), and stays empty
// for a caller no transport authenticated: a CLI, a job, or code that did
// not pass on the request's context.
func (sm *DefaultSessionManager) requestMeta(ctx context.Context, meta core.SessionMeta) (ip, ua string) {
	peer := identity.CallerFrom(ctx).Peer()
	ip, ua = meta.IPAddress, meta.UserAgent
	if ip == "" {
		ip = peer.IPAddress
	}
	if ua == "" {
		ua = peer.UserAgent
	}
	return ip, ua
}

func (sm *DefaultSessionManager) Create(ctx context.Context, userID any, meta core.SessionMeta) (*models.Session, string, error) {
	ctx, span := sm.tel.StartSpan(ctx, telemetry.SpanSessionCreate, nil)
	session, rawToken, err := sm.create(ctx, userID, meta)
	telemetry.FinishSpan(span, err)
	return session, rawToken, err
}

// create is Create without its span.
func (sm *DefaultSessionManager) create(ctx context.Context, userID any, meta core.SessionMeta) (*models.Session, string, error) {
	const op = "SessionManager.Create"
	ctx = core.BeginOperation(ctx) // beforeCreate and afterCreate share Values

	// The user is also published in Values, where a rate-limit rule on
	// auth.session.beforeCreate keys on it: HookRateLimitRule.KeyFunc gets
	// the HookContext and not the payload.
	core.HookValuesFrom(ctx)[hooks.HookValueUserID] = fmt.Sprint(userID)

	if meta.State != models.SessionActive && meta.State != models.SessionPending {
		return nil, "", errs.NewValidationError(op, "state", fmt.Errorf("SessionMeta.State must be Active or Pending"))
	}
	factors, err := firstFactor(op, meta.Factor)
	if err != nil {
		return nil, "", err
	}

	use := new(cacheUse)
	if err := sm.makeRoom(ctx, use, op, fmt.Sprint(userID), meta.State == models.SessionActive); err != nil {
		return nil, "", err
	}

	rawToken, lookupHash, tokenHash, keyVersion, err := sm.newToken(op)
	if err != nil {
		return nil, "", err
	}

	// SessionConfig: expiry selection, IP/UA capture toggle
	ttl := sm.cfg.ExpiresIn
	if meta.State == models.SessionPending {
		ttl = sm.cfg.PendingExpiresIn
	}
	ip, ua := sm.requestMeta(ctx, meta)
	if !sm.cfg.CaptureIPAndAgent {
		ip, ua = "", ""
	}

	now := sm.st.Now()
	payload, err := sm.disp.RunBefore(hookContext(ctx, sm.auth, hooks.HookSessionBeforeCreate, core.BeforeHookPhase), hooks.HookSessionBeforeCreate, behemoth.M{
		hooks.HookValueUserID: fmt.Sprint(userID), hooks.HookValueState: string(meta.State),
		hooks.HookValueIPAddress: ip, hooks.HookValueUserAgent: ua,
	})
	if err != nil {
		return nil, "", err
	}

	// A before-hook may have rewritten the IP address or user agent (a
	// plugin that masks the address, for example). Only these two keys are
	// read back: the user and the state are the caller's decision. With
	// CaptureIPAndAgent off the config wins and a handler's values are not
	// stored either.
	if sm.cfg.CaptureIPAndAgent {
		if v, ok := payload[hooks.HookValueIPAddress].(string); ok {
			ip = v
		}
		if v, ok := payload[hooks.HookValueUserAgent].(string); ok {
			ua = v
		}
	}

	m := &models.Session{
		UserID:       fmt.Sprint(userID),
		LookupHash:   lookupHash,
		TokenHash:    tokenHash,
		KeyVersion:   keyVersion,
		State:        meta.State,
		ExpiresAt:    now.Add(ttl),
		LastActiveAt: now,
		FreshAt:      now,
		Factors:      factors,
		IPAddress:    ip,
		UserAgent:    ua,
	}
	if err := sm.st.CreateSession(ctx, m); err != nil {
		return nil, "", errs.WrapOp(op, "session", err)
	}

	sm.cacheSet(ctx, use, m)
	if err := sm.disp.RunAfter(hookContext(ctx, sm.auth, hooks.HookSessionAfterCreate, core.AfterHookPhase), hooks.HookSessionAfterCreate, m); err != nil {
		return nil, "", err
	}

	return m, rawToken, nil

}

// newToken returns a new raw session token with the two hashes a session row
// stores: the unkeyed lookup hash it is found by, and the keyed hash, with
// its key version, that verifies it.
func (sm *DefaultSessionManager) newToken(op string) (rawToken, lookupHash, tokenHash string, keyVersion int, err error) {
	rawToken, err = sm.crypto.Random.SecureRandomString(32)
	if err != nil {
		return "", "", "", 0, errs.NewSecurityError(op, "random_generation_failed", err)
	}
	tokenHash, keyVersion, err = sm.crypto.Secrets.Hash(rawToken)
	if err != nil {
		return "", "", "", 0, err // already classified (CategorySecurity) by SecretHasher/KeyManager
	}
	return rawToken, utils.LookupHashOf(rawToken), tokenHash, keyVersion, nil
}

// maxFactorLength bounds a factor name, so that a session's factors fit
// their column.
const maxFactorLength = 32

// firstFactor returns the factors a new session records: the sign-in's
// factor, or none. The column holds the names separated by spaces, so a name
// that is not lowercase snake case is a configuration error: it would be
// read back as other names. See ADR-0009.
func firstFactor(op, factor string) ([]string, error) {
	if factor == "" {
		return nil, nil
	}
	if !isFactorName(factor) {
		return nil, errs.NewConfigurationError(op, fmt.Sprintf(
			"SessionMeta.Factor %q is not a factor name: lowercase letters, digits and underscores, starting with a letter, at most %d", factor, maxFactorLength), nil)
	}
	return []string{factor}, nil
}

// isFactorName reports whether name is lowercase snake case, starts with a
// letter, and is at most maxFactorLength long.
func isFactorName(name string) bool {
	if name == "" || len(name) > maxFactorLength || name[0] < 'a' || name[0] > 'z' {
		return false
	}
	for i := 0; i < len(name); i++ {
		if c := name[i]; (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

// makeRoom applies SessionConfig.MaxConcurrent before a session of userID is
// created, or promoted. The limit counts the sessions the user can use:
// active ones that have not expired (Store.CountActiveSessions). At the
// limit, the oldest of them is revoked with EvictOldestOnLimit, and the new
// session is refused without it.
//
// evict is false for a session that will be pending. It is refused at the
// limit without eviction as an active one is, so that the user is not asked
// for a second factor that can't complete. It never makes room: whoever has
// only the password must not end the user's sessions. Promote makes room
// once the second factor has passed.
func (sm *DefaultSessionManager) makeRoom(ctx context.Context, use *cacheUse, op, userID string, evict bool) error {
	if sm.cfg.MaxConcurrent <= 0 {
		return nil
	}
	count, err := sm.st.CountActiveSessions(ctx, userID)
	if err != nil {
		return errs.WrapOp(op, "session", err)
	}
	switch {
	case count < int64(sm.cfg.MaxConcurrent):
		return nil
	case !sm.cfg.EvictOldestOnLimit:
		return errs.NewSessionError(op, errs.CodeSessionLimitReached, nil)
	case !evict:
		return nil
	}
	oldest, err := sm.st.ListActiveSessions(ctx, userID, 1)
	if err != nil || len(oldest) == 0 {
		return err
	}
	// A failed cache write is logged and not reported, whatever
	// CacheFailureMode says: the session ends to keep the user under the
	// limit, and reporting would refuse the sign-in. See ADR-0014.
	_, err = sm.revokeModel(ctx, use, oldest[0], "evicted_over_limit")
	return err
}

func (sm *DefaultSessionManager) Get(ctx context.Context, rawToken string) (*models.Session, error) {
	ctx, span := sm.tel.StartSpan(ctx, telemetry.SpanSessionValidate, nil)
	session, err := sm.get(ctx, rawToken)
	telemetry.FinishSpan(span, err)
	return session, err
}

// get is Get without its span.
func (sm *DefaultSessionManager) get(ctx context.Context, rawToken string) (*models.Session, error) {
	const op = "SessionManager.Get"
	lookupHash := utils.LookupHashOf(rawToken)

	use := new(cacheUse)
	m, fromCache, err := sm.fetchByLookupHash(ctx, use, lookupHash)
	if err != nil {
		err = errs.WrapOp(op, "session", err)
		sm.countValidated(ctx, fromCache, err)
		return nil, err
	}

	ok, err := sm.crypto.Secrets.Verify(rawToken, m.TokenHash, m.KeyVersion)
	if errs.IsCode(err, errs.CodeUnknownKeyVersion) {
		// The session was made under a version the key manager no longer
		// holds, such as a retired one, so its hash can't be checked. It is
		// refused as a token that doesn't match, with the key manager's
		// error as the cause, and the metric gives that error's code as the
		// reason.
		sm.countValidated(ctx, fromCache, err)
		return nil, errs.NewNotFound(op, "session", err)
	}
	if err != nil {
		sm.countValidated(ctx, fromCache, err)
		return nil, err
	}

	if !ok {
		// LookupHash matched but the keyed HMAC didn't; collapse into the
		// same NotFound response
		err := errs.NewNotFound(op, "session", nil)
		sm.countValidated(ctx, fromCache, err)
		return nil, err
	}

	if m.State == models.SessionRevoked {
		err := errs.NewSessionError(op, errs.CodeSessionRevoked, nil)
		sm.countValidated(ctx, fromCache, err)
		return nil, err
	}
	if sm.st.Now().After(m.ExpiresAt) {
		err := errs.NewSessionError(op, errs.CodeSessionExpired, nil)
		sm.countValidated(ctx, fromCache, err)
		return nil, err
	}
	sm.countValidated(ctx, fromCache, nil)

	cache := !fromCache // populate cache on the way back from a DB read

	// Rotate key on-use: migrate to the current key version transparently.
	// The write is guarded on the version read. A session another request
	// changed since is rotated by a later Get.
	if m.KeyVersion != sm.crypto.Keys.CurrentVersion() {
		newHash, newVersion, err := sm.crypto.Secrets.Hash(rawToken)
		if err == nil {
			if rotated, err := sm.st.UpdateSessionAt(ctx, m.ID, m.Version,
				behemoth.M{models.SessionTokenHash: newHash, models.SessionKeyVersion: newVersion}); err == nil {
				m, cache = rotated, true // the copy and the version the rotation wrote
			}
		}
	}

	// After a read that timed out, which is logged, a write would fail at once.
	if cache && !use.timedOut {
		sm.cacheSet(ctx, use, m)
	}

	return m, nil
}

// countValidated counts one session lookup by token: whether the session
// came from the cache, and how the lookup ended. A refused lookup carries the
// error's code as its reason (session_expired, session_revoked, ...).
func (sm *DefaultSessionManager) countValidated(ctx context.Context, fromCache bool, err error) {
	if !sm.tel.MetricsEnabled() {
		return
	}
	attrs := behemoth.M{telemetry.AttrCache: "miss", telemetry.AttrOutcome: string(telemetry.OutcomeSuccess)}
	if fromCache {
		attrs[telemetry.AttrCache] = "hit"
	}
	if err != nil {
		attrs[telemetry.AttrOutcome] = string(telemetry.OutcomeFailure)
		attrs[telemetry.AttrReason] = errs.ClassifyCode(err)
	}
	sm.tel.Count(ctx, telemetry.MetricSessionValidated, attrs)
}

func (sm *DefaultSessionManager) Validate(ctx context.Context, rawToken string) (*models.Session, error) {
	session, err := sm.Get(ctx, rawToken)
	if err != nil {
		return nil, err
	}
	if session.State == models.SessionPending {
		return nil, errs.NewSessionError("SessionManager.Validate", errs.CodeSessionPending, nil)
	}

	return session, nil
}

// Promote implements [core.SessionManager]. The session gets a new token, so
// that one copied while it was pending never authenticates it. See ADR-0008.
func (sm *DefaultSessionManager) Promote(ctx context.Context, sessionID, factor string) (*models.Session, string, error) {
	const op = "SessionManager.Promote"
	if !isFactorName(factor) {
		return nil, "", errs.NewConfigurationError(op, fmt.Sprintf(
			"the second factor %q is not a factor name: lowercase letters, digits and underscores, starting with a letter, at most %d", factor, maxFactorLength), nil)
	}
	m, err := sm.st.FindSessionByID(ctx, sessionID)
	if err != nil {
		return nil, "", errs.WrapOp(op, "session", err)
	}

	// Transition rule enforcement
	if m.State == models.SessionRevoked {
		return nil, "", errs.NewSessionError(op, errs.CodeSessionRevoked, nil) // Revoked never transitions anywhere
	}
	if m.State != models.SessionPending {
		return nil, "", errs.NewSessionError(op, errs.CodeInvalidSessionState,
			fmt.Errorf("only a Pending session can be promoted (was %q)", m.State))
	}
	if sm.st.Now().After(m.ExpiresAt) {
		// An abandoned pending session (2FA never completed in time) cannot
		// be resurrected by promotion; it must re-authenticate from scratch.
		return nil, "", errs.NewSessionError(op, errs.CodeSessionExpired, nil)
	}
	use := new(cacheUse)
	if err := sm.makeRoom(ctx, use, op, m.UserID, true); err != nil {
		return nil, "", err
	}

	rawToken, lookupHash, tokenHash, keyVersion, err := sm.newToken(op)
	if err != nil {
		return nil, "", err
	}
	// The new token and the new state are one write, guarded on the version
	// read, which pins the pending state it was read in: no request finds
	// the active session under the pending token, and of two promotions of
	// one session one wins. A write that loses to another update, such as a
	// Touch, reads the session again and retries while it is still pending.
	// Promotion resets to the FULL Active expiry window.
	var promoted *models.Session
	for attempt := 1; ; attempt++ {
		now := sm.st.Now()
		promoted, err = sm.st.UpdateSessionAt(ctx, sessionID, m.Version, behemoth.M{
			models.SessionStateColumn: string(models.SessionActive),
			models.SessionLookupHash:  lookupHash,
			models.SessionTokenHash:   tokenHash,
			models.SessionKeyVersion:  keyVersion,
			models.SessionFactors:     models.SessionFactorsValue(append(slices.Clone(m.Factors), factor)),
			models.SessionFreshAt:     now,
			models.SessionExpiresAt:   now.Add(sm.cfg.ExpiresIn),
		})
		if !errs.IsNotFound(err) {
			break
		}
		if attempt == maxWriteAttempts {
			return nil, "", writeConflict(op, attempt)
		}
		m, err = sm.st.FindSessionByID(ctx, sessionID)
		if errs.IsNotFound(err) || err == nil && m.State != models.SessionPending {
			return nil, "", errs.NewSessionError(op, errs.CodeInvalidSessionState,
				fmt.Errorf("the session stopped being pending while it was promoted"))
		}
		if err != nil {
			return nil, "", errs.WrapOp(op, "session", err)
		}
	}
	if err != nil {
		return nil, "", errs.WrapOp(op, "session", err)
	}
	// The pending token no longer works. Its entry outlives every copy of
	// the pending session, none of which expires later than the last one
	// read.
	sm.cacheGone(ctx, use, m.LookupHash, promoted.Version, m.ExpiresAt.Sub(sm.st.Now()))
	sm.cacheSet(ctx, use, promoted)
	return promoted, rawToken, nil
}

// Touch implements [core.SessionManager]. It returns the session only when
// it extended it, so the caller knows to extend the client's cookie too.
//
// It runs on every authenticated request, so the usual case has to cost
// nothing: whether an extension is due is read off session, the copy the
// caller validated, and a session that is not due is neither read nor
// written. When that copy says an extension is due, the row decides. The
// copy may come from the cache, and another request may have extended or
// revoked the session since.
func (sm *DefaultSessionManager) Touch(ctx context.Context, session *models.Session) (*models.Session, error) {
	const op = "SessionManager.Touch"

	if session == nil || !sm.extensionDue(session) {
		return nil, nil
	}

	m, err := sm.st.FindSessionByID(ctx, session.ID)
	if err != nil {
		return nil, errs.WrapOp(op, "session", err)
	}
	// A revoked session being "used" isn't an error worth surfacing to
	// request middleware, and one another request has just extended needs
	// nothing more.
	if m.State == models.SessionRevoked || !sm.extensionDue(m) {
		return nil, nil
	}

	now := sm.st.Now()
	ttl := sm.cfg.ExpiresIn
	if m.State == models.SessionPending {
		ttl = sm.cfg.PendingExpiresIn
	}
	touched, err := sm.st.UpdateSessionAt(ctx, m.ID, m.Version, behemoth.M{
		models.SessionLastActiveAt: now,
		models.SessionExpiresAt:    now.Add(ttl),
	})
	if errs.IsNotFound(err) {
		// Another request changed the session since it was read: it
		// extended or revoked it, or the session is gone. The next request
		// decides again.
		return nil, nil
	}
	if err != nil {
		return nil, errs.WrapOp(op, "session", err)
	}
	sm.cacheSet(ctx, new(cacheUse), touched)
	return touched, nil
}

// extensionDue reports whether m is in the last UpdateAge of its life, which
// is when the rolling expiration extends it. Extending on every request
// would mean a write per authenticated request. With UpdateAge at zero the
// rolling expiration is off, and no session is ever due.
func (sm *DefaultSessionManager) extensionDue(m *models.Session) bool {
	if sm.cfg.UpdateAge <= 0 {
		return false
	}
	return !sm.st.Now().Before(m.ExpiresAt.Add(-sm.cfg.UpdateAge))
}

// ListForUser implements [core.SessionManager].
func (sm *DefaultSessionManager) ListForUser(ctx context.Context, userID any) ([]*models.Session, error) {
	sessions, err := sm.st.ListSessionsForUser(ctx, fmt.Sprint(userID))
	if err != nil {
		return nil, errs.WrapOp("SessionManager.ListForUser", "session", err)
	}
	return sessions, nil
}

// Revoke implements [core.SessionManager].
func (sm *DefaultSessionManager) Revoke(ctx context.Context, sessionID string, reason string) error {
	ctx, span := sm.tel.StartSpan(ctx, telemetry.SpanSessionRevoke, nil)
	err := sm.revoke(ctx, sessionID, reason)
	telemetry.FinishSpan(span, err)
	return err
}

// revoke is Revoke without its span.
func (sm *DefaultSessionManager) revoke(ctx context.Context, sessionID string, reason string) error {
	const op = "SessionManager.Revoke"

	m, err := sm.st.FindSessionByID(ctx, sessionID)
	if err != nil {
		return errs.WrapOp(op, "session", err)
	}
	cacheErr, err := sm.revokeModel(ctx, new(cacheUse), m, reason)
	if err != nil {
		return errs.WrapOp(op, "session", err)
	}
	return sm.cacheFailure(op, cacheErr)
}

// RevokeAllForUser implements [core.SessionManager].
//
// It revokes every session of the user that is not revoked, except, and
// writes the revoked copy again for each one that is revoked and has not
// expired, as a repeated Revoke does. A failed cache write doesn't stop it:
// during an outage of the cache every write fails, and stopping at the first
// one would leave the user's other sessions active in the database. It
// reports the failure once, after the last session.
func (sm *DefaultSessionManager) RevokeAllForUser(ctx context.Context, userID any, reason string, except string) error {
	const op = "SessionManager.RevokeAllForUser"

	sessions, err := sm.st.ListSessionsForUser(ctx, fmt.Sprint(userID))
	if err != nil {
		return errs.WrapOp(op, "session", err)
	}
	now := sm.st.Now()
	use := new(cacheUse)
	var failed error
	for _, m := range slices.Backward(sessions) { // oldest first, as they were created
		if m.ID == except || m.State == models.SessionRevoked && !now.Before(m.ExpiresAt) {
			continue
		}
		cacheErr, err := sm.revokeModel(ctx, use, m, reason)
		if err != nil {
			return errs.WrapOp(op, "session", err)
		}
		if failed == nil {
			failed = cacheErr
		}
	}
	return sm.cacheFailure(op, failed)
}

// IsFresh implements [core.SessionManager].
func (sm *DefaultSessionManager) IsFresh(session *models.Session) bool {
	if session == nil || session.State != models.SessionActive || session.FreshAt.IsZero() {
		return false
	}
	return sm.st.Now().Sub(session.FreshAt) <= sm.cfg.FreshAge
}

// Evict implements [core.SessionManager]. It runs before the delete commits,
// so it deletes the entries and writes no gone value: a delete that rolls
// back leaves sessions that a gone value would refuse. Discard, after the
// commit, writes the gone values, which replace whatever a request wrote in
// between.
//
// It stops at the first failure it reports. The delete then rolls back, and
// the sessions evicted before the failure are read from their rows again. See
// ADR-0023.
func (sm *DefaultSessionManager) Evict(ctx context.Context, sessions []*models.Session) error {
	now, use := sm.st.Now(), new(cacheUse)
	for _, m := range sessions {
		if !now.Before(m.ExpiresAt) {
			continue
		}
		if err := sm.cacheFailure("SessionManager.Evict", sm.cacheDelete(ctx, use, m.LookupHash)); err != nil {
			return err
		}
	}
	return nil
}

// Discard implements [core.SessionManager]. Each session that was live is
// handed to the handlers as a revoked one, with the time and the reason,
// although no row holds that state: the row is gone. sessions is not
// modified.
//
// A failed cache write is only logged, because the delete has committed.
// Evict has removed the copies by then. What can be left is a copy that a
// request wrote between the two, for the time that VersionedCacheTTL or
// UnversionedCacheTTL gives it.
func (sm *DefaultSessionManager) Discard(ctx context.Context, sessions []*models.Session, reason string) error {
	now, use := sm.st.Now(), new(cacheUse)
	for _, m := range sessions {
		// The copies were read before the delete, and a Touch since may have
		// extended the session: no copy of it expires later than a full
		// lifetime from now.
		sm.cacheGone(ctx, use, m.LookupHash, deletedVersion, max(sm.cfg.ExpiresIn, sm.cfg.PendingExpiresIn))
		if m.State == models.SessionRevoked {
			continue // its revoke was reported when it happened
		}
		ended := *m
		ended.State, ended.RevokedAt, ended.RevokedReason = models.SessionRevoked, &now, reason
		opCtx := core.BeginOperation(ctx)
		if err := sm.disp.RunAfter(hookContext(opCtx, sm.auth, hooks.HookSessionAfterRevoke, core.AfterHookPhase), hooks.HookSessionAfterRevoke, &ended); err != nil {
			return err
		}
	}
	return nil
}

// SupportsRevocation implements [core.SessionManager].
func (sm *DefaultSessionManager) SupportsRevocation() bool { return true }

// revokeModel revokes m. Every revoke goes through it: Revoke,
// RevokeAllForUser, and the eviction that makes room for a new session. It
// fires auth.session.beforeRevoke, revokes the row, writes the revoked copy
// to the session cache, and fires auth.session.afterRevoke.
//
// A session that is already revoked, or that another call revokes while
// this one runs, fires no point: revokeModel only writes its revoked copy to
// the cache again. A revoke whose cache write failed is then completed by
// calling it again. See ADR-0014.
//
// The cache write's error comes back apart from err, logged already, so that
// each caller decides whether to report it (cacheFailure). err is a failure
// of the row's update or of a hook.
func (sm *DefaultSessionManager) revokeModel(ctx context.Context, use *cacheUse, m *models.Session, reason string) (cacheErr, err error) {
	if m.State == models.SessionRevoked {
		return sm.cacheRevoked(ctx, use, m), nil
	}
	ctx = core.BeginOperation(ctx) // beforeRevoke and afterRevoke share Values

	// The returned payload is not read: a handler can stop the revoke, but
	// it can't point it at another session or change the reason.
	if _, err := sm.disp.RunBefore(hookContext(ctx, sm.auth, hooks.HookSessionBeforeRevoke, core.BeforeHookPhase), hooks.HookSessionBeforeRevoke,
		behemoth.M{hooks.HookValueSessionID: m.ID, hooks.HookValueReason: reason}); err != nil {
		return nil, err
	}

	revoked, wrote, err := sm.writeRevoked(ctx, m, reason)
	if err != nil {
		return nil, err
	}
	*m = *revoked

	// The row comes first: during an outage of the whole cache, every
	// replica reads the row. The cache's active copy is then replaced, so
	// that no replica keeps accepting the session until the copy expires.
	cacheErr = sm.cacheRevoked(ctx, use, m)
	if !wrote {
		return cacheErr, nil // another call revoked the session first, and fires the point
	}
	return cacheErr, sm.disp.RunAfter(hookContext(ctx, sm.auth, hooks.HookSessionAfterRevoke, core.AfterHookPhase), hooks.HookSessionAfterRevoke, m)
}

// cacheFailure is what a revoke or Evict reports for cacheErr, the error of
// its cache write. It is nil when the write succeeded, and under FailOpen,
// where the failure is only logged. Otherwise it is an unavailable error of
// code errs.CodeServerBusy: another replica may still read the active copy
// from the cache. Any mode other than FailOpen reports, so that a value
// Validate missed can't turn the report off.
func (sm *DefaultSessionManager) cacheFailure(op string, cacheErr error) error {
	if cacheErr == nil || sm.cfg.CacheFailureMode == core.FailOpen {
		return nil
	}
	busy := errs.NewServerBusy(op, time.Second)
	busy.Original = cacheErr
	return busy
}

// writeRevoked writes m's revoke, guarded on the version m was read at. A
// write that loses to another update of the session reads it again and
// retries, unless that update revoked it: then it returns the revoked
// session and false. See ADR-0011.
func (sm *DefaultSessionManager) writeRevoked(ctx context.Context, m *models.Session, reason string) (*models.Session, bool, error) {
	changes := behemoth.M{
		models.SessionStateColumn:   string(models.SessionRevoked),
		models.SessionRevokedAt:     sm.st.Now(),
		models.SessionRevokedReason: reason,
	}
	for attempt := 1; ; attempt++ {
		revoked, err := sm.st.UpdateSessionAt(ctx, m.ID, m.Version, changes)
		if !errs.IsNotFound(err) {
			return revoked, err == nil, err
		}
		if attempt == maxWriteAttempts {
			return nil, false, writeConflict("SessionManager.Revoke", attempt)
		}
		if m, err = sm.st.FindSessionByID(ctx, m.ID); err != nil {
			return nil, false, err
		}
		if m.State == models.SessionRevoked {
			return m, false, nil
		}
	}
}

// writeConflict is the error of a write that lost to another update of its
// session on each of its attempts. It is worth retrying.
func writeConflict(op string, attempts int) error {
	err := errs.NewInternalError(op, fmt.Errorf("the session changed before each of %d writes", attempts))
	err.Retryable = true
	return err
}

func (sm *DefaultSessionManager) fetchByLookupHash(ctx context.Context, use *cacheUse, lookupHash string) (*models.Session, bool, error) {
	if raw, ok := sm.cacheGet(ctx, use, lookupHash); ok {
		if raw == goneValue {
			return nil, true, errs.NewNotFound("SessionManager.Get", "session", nil)
		}
		var m models.Session
		if json.Unmarshal([]byte(raw), &m) == nil {
			return &m, true, nil
		}
	}
	// Cache miss OR unavailable — fall through to DB. A down/misbehaving
	// KV must never turn into a hard failure here; it's an optimization,
	// never a correctness dependency (same fail-open posture as Rate Limiting).
	m, err := sm.st.FindSessionByLookupHash(ctx, lookupHash)
	if err != nil {
		return nil, false, err
	}
	return m, false, nil
}

// cacheUse records whether the session cache has timed out during one
// operation, such as a Get or a RevokeAllForUser. The operation creates one
// and passes it to each of its cache calls.
type cacheUse struct {
	// timedOut is set by the first call that takes longer than
	// SessionConfig.CacheTimeout. The operation's other calls then fail at
	// once, so that a cache that doesn't answer holds the operation for one
	// timeout, however many sessions it is about. See ADR-0022.
	timedOut bool
}

// errCacheTimedOut is the error of a call to the session cache that took
// longer than SessionConfig.CacheTimeout, and of each call that the operation
// left out after it.
var errCacheTimedOut = errors.New("auth: the session cache did not answer within SessionConfig.CacheTimeout")

// cacheCall runs call, which reads or writes the session cache, and returns
// its result. After SessionConfig.CacheTimeout it stops waiting, records the
// timeout in use, and returns errCacheTimedOut. When use has a timeout
// already, it returns that error without running call.
//
// call runs in a goroutine, because a storage can ignore the context's
// deadline, as a go-redis client does without ContextTimeoutEnabled. It then
// goes on after the timeout, and its result is dropped. A write can still
// reach the cache that way, where its version orders it like any other
// (ADR-0011).
func cacheCall[T any](ctx context.Context, sm *DefaultSessionManager, use *cacheUse, call func(context.Context) (T, error)) (T, error) {
	var none T
	if use.timedOut {
		return none, errCacheTimedOut
	}
	callCtx, cancel := context.WithTimeout(ctx, sm.cfg.CacheTimeout)
	defer cancel()
	type answer struct {
		value    T
		err      error
		panicked any
	}
	// Buffered, so that an answer nobody waits for anymore doesn't keep the
	// goroutine from ending.
	answers := make(chan answer, 1)
	go func() {
		var a answer
		defer func() {
			a.panicked = recover()
			answers <- a
		}()
		a.value, a.err = call(callCtx)
	}()
	select {
	case a := <-answers:
		if a.panicked != nil {
			panic(a.panicked) // on the caller's goroutine, where the router recovers it
		}
		return a.value, a.err
	case <-callCtx.Done():
		if err := ctx.Err(); err != nil {
			return none, err // the caller stopped waiting: the cache has not timed out
		}
		use.timedOut = true
		return none, errCacheTimedOut
	}
}

// cacheGet returns the session cache's value under lookupHash, and whether
// there was one. It logs a read that timed out, because the lookup then skips
// the write that would be logged as failed. It doesn't log another error: the
// write after the lookup usually fails too, and is logged.
func (sm *DefaultSessionManager) cacheGet(ctx context.Context, use *cacheUse, lookupHash string) (string, bool) {
	if sm.kv == nil {
		return "", false
	}
	raw, err := cacheCall(ctx, sm, use, func(ctx context.Context) (string, error) {
		if sm.vc != nil {
			raw, _, err := sm.vc.GetVersioned(ctx, cacheKey(lookupHash))
			return raw, err
		}
		return sm.kv.Get(ctx, cacheKey(lookupHash))
	})
	if use.timedOut {
		sm.tel.Logger.Warn(ctx, "session cache read timed out; the session is read from the database",
			telemetry.ErrorFields(err, behemoth.M{"timeout": sm.cfg.CacheTimeout.String()}))
	}
	return raw, err == nil
}

// cacheSet writes m to the session cache under its token. With a
// VersionedCache the write is refused when the cache holds the same or a
// later version of the session, so a copy read before another write never
// replaces that write's copy (ADR-0011). A copy of an active or pending
// session lives until m expires or for VersionedCacheTTL, whichever is
// sooner, which bounds how long a copy that a failed revoke left behind can
// validate the session (ADR-0014). A revoked copy lives until m expires.
// Without a VersionedCache the write replaces whatever is there, and lives
// for UnversionedCacheTTL at most.
//
// A failed write is logged, and its error returned for the callers that
// report it. A copy that doesn't reach the cache costs a database read, so
// most callers ignore it.
func (sm *DefaultSessionManager) cacheSet(ctx context.Context, use *cacheUse, m *models.Session) error {
	if sm.kv == nil {
		return nil
	}
	data, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	ttl := m.ExpiresAt.Sub(sm.st.Now())
	if sm.vc != nil {
		if m.State != models.SessionRevoked {
			ttl = min(ttl, sm.cfg.VersionedCacheTTL)
		}
		return sm.cacheWrite(ctx, use, m.LookupHash, string(data), m.Version, ttl)
	}
	seconds := int(min(ttl, sm.cfg.UnversionedCacheTTL).Seconds())
	if seconds <= 0 {
		return nil
	}
	if _, err := cacheCall(ctx, sm, use, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, sm.kv.Set(ctx, cacheKey(m.LookupHash), string(data), seconds)
	}); err != nil {
		sm.tel.Logger.Warn(ctx, "session cache write failed", telemetry.ErrorFields(err))
		return err
	}
	return nil
}

// cacheWrite writes value under lookupHash with version, through the
// VersionedCache, to live for ttl. A ttl under a millisecond writes nothing:
// what it would replace expires as soon. A failed write is logged, and its
// error returned.
func (sm *DefaultSessionManager) cacheWrite(ctx context.Context, use *cacheUse, lookupHash, value string, version int64, ttl time.Duration) error {
	if ttl < time.Millisecond {
		return nil
	}
	if _, err := cacheCall(ctx, sm, use, func(ctx context.Context) (bool, error) {
		return sm.vc.SetIfNewer(ctx, cacheKey(lookupHash), value, version, ttl)
	}); err != nil {
		sm.tel.Logger.Warn(ctx, "session cache write failed", telemetry.ErrorFields(err))
		return err
	}
	return nil
}

// cacheRevoked ends m, a revoked session, in the session cache, and returns
// the error of the write, which is logged already. With a VersionedCache the
// revoked copy takes the active one's place: a copy read before the revoke
// has an older version and can't replace it, and the revoked copy expires
// with the session, after every older copy. Without one the entry is
// deleted.
func (sm *DefaultSessionManager) cacheRevoked(ctx context.Context, use *cacheUse, m *models.Session) error {
	if sm.vc != nil {
		return sm.cacheSet(ctx, use, m)
	}
	return sm.cacheDelete(ctx, use, m.LookupHash)
}

// cacheGone ends the entry under lookupHash for a session that no longer
// has that key. With a VersionedCache it writes the gone value at version,
// which a copy of an earlier version can't replace, to live for ttl.
// Without one the entry is deleted.
func (sm *DefaultSessionManager) cacheGone(ctx context.Context, use *cacheUse, lookupHash string, version int64, ttl time.Duration) {
	if sm.vc != nil {
		sm.cacheWrite(ctx, use, lookupHash, goneValue, version, ttl)
		return
	}
	sm.cacheDelete(ctx, use, lookupHash)
}

// cacheDelete deletes the entry under lookupHash. A failed delete is logged,
// and its error returned.
func (sm *DefaultSessionManager) cacheDelete(ctx context.Context, use *cacheUse, lookupHash string) error {
	if sm.kv == nil {
		return nil
	}
	if _, err := cacheCall(ctx, sm, use, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, sm.kv.Delete(ctx, cacheKey(lookupHash))
	}); err != nil {
		sm.tel.Logger.Warn(ctx, "session cache invalidation failed", telemetry.ErrorFields(err))
		return err
	}
	return nil
}

// hookContext builds the context the session and token managers dispatch
// one hook point with, the way the data hooks of package dispatch do for data points.
//
// The managers' points are Tier 2, so Tx stays nil. Values are the
// operation's: each manager method that fires points calls
// core.BeginOperation first, so its before and after points share one map,
// which starts as a copy of the caller's operation (a sign-in's). Request is
// the request being handled, or nil outside one (a CLI, a job).
func hookContext(ctx context.Context, auth *core.AuthContext, point core.HookPoint, phase core.HookPhase) *core.HookContext {
	values := core.HookValuesFrom(ctx)
	if values == nil {
		values = behemoth.M{}
	}
	return &core.HookContext{
		Ctx: ctx, Point: point, Phase: phase,
		Auth:   auth,
		Values: values,
	}
}

var _ core.SessionManager = (*DefaultSessionManager)(nil)
