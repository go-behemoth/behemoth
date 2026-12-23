package auth

import (
	"context"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/identity"
	"github.com/go-behemoth/behemoth/models"
)

// DefaultSessionIntrospector is the SessionIntrospector Boot builds, over the
// services of an AuthContext. httpapi.IntrospectionRoutes has the route.
type DefaultSessionIntrospector struct {
	auth *core.AuthContext
}

// NewSessionIntrospector returns the introspection flow. It reads the Store,
// SessionManager, Crypto, and Access of auth when it runs.
func NewSessionIntrospector(auth *core.AuthContext) *DefaultSessionIntrospector {
	return &DefaultSessionIntrospector{auth: auth}
}

// Introspect implements [core.SessionIntrospector].
func (i *DefaultSessionIntrospector) Introspect(ctx context.Context, req core.IntrospectionRequest) (*core.Introspection, error) {
	const op = "SessionIntrospector.Introspect"
	if caller := identity.CallerFrom(ctx); caller.IsAnonymous() && caller.AuthError() == nil {
		// RequireAdmin would answer session_missing, and a service has no
		// session to send.
		return nil, errs.NewServiceKeyMissing(op)
	}
	if err := i.auth.Access.RequireAdmin(ctx, core.PermissionSessionIntrospect); err != nil {
		return nil, err
	}
	if (req.Token == "") == (req.SessionID == "") {
		return nil, errs.NewInvalidInputError(op, "request", "name the session by either token or session_id", nil)
	}

	session, err := i.find(ctx, req)
	if err != nil {
		return nil, errs.WrapOp(op, "session", err)
	}
	if session == nil {
		return &core.Introspection{}, nil
	}
	user, err := i.auth.Store.FindUserByID(ctx, session.UserID)
	if errs.IsNotFound(err) {
		return &core.Introspection{}, nil
	}
	if err != nil {
		return nil, errs.WrapOp(op, "user", err)
	}
	return &core.Introspection{
		Active:  true,
		Session: sessionRef(session),
		Fresh:   i.auth.SessionManager.IsFresh(session),
		User:    user,
	}, nil
}

// find returns the active session that req names, or nil when there is none.
// An error says that the lookup failed.
func (i *DefaultSessionIntrospector) find(ctx context.Context, req core.IntrospectionRequest) (*models.Session, error) {
	if req.SessionID != "" {
		return i.findByID(ctx, req.SessionID)
	}
	session, err := i.auth.SessionManager.Validate(ctx, req.Token)
	if errs.IsNotFound(err) || errs.IsCategory(err, errs.CategorySession) {
		return nil, nil
	}
	return session, err
}

// findByID is find for a session's ID. The session manager looks sessions up
// by token, so findByID repeats what it checks of a row.
func (i *DefaultSessionIntrospector) findByID(ctx context.Context, id string) (*models.Session, error) {
	if !utf8.ValidString(id) || strings.ContainsFunc(id, unicode.IsControl) {
		return nil, nil // no ID looks like this, and PostgreSQL fails on a NUL
	}
	session, err := i.auth.Store.FindSessionByID(ctx, id)
	if errs.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	switch {
	case session.ID != id: // MySQL and SQL Server can ignore case
	case session.State != models.SessionActive:
	case i.auth.Store.Now().After(session.ExpiresAt):
	case !slices.Contains(i.auth.Crypto.Keys.Versions(), session.KeyVersion):
		// Its token can't be checked, so it no longer signs anyone in.
	default:
		return session, nil
	}
	return nil, nil
}

var _ core.SessionIntrospector = (*DefaultSessionIntrospector)(nil)
