package auth

import (
	"context"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/identity"
	"github.com/go-behemoth/behemoth/models"
)

// DefaultCallerSessions is the CallerSessions Boot builds, over the services
// of an AuthContext. httpapi.SessionRoutes has the routes.
type DefaultCallerSessions struct {
	auth *core.AuthContext
}

// NewCallerSessions returns the flows on the caller's own sessions. They
// read the Store, SessionManager, and Access of auth when they run.
func NewCallerSessions(auth *core.AuthContext) *DefaultCallerSessions {
	return &DefaultCallerSessions{auth: auth}
}

// Current implements [core.CallerSessions].
func (s *DefaultCallerSessions) Current(ctx context.Context) (*core.CurrentSession, error) {
	const op = "CallerSessions.Current"
	userID, err := s.auth.Access.RequireUser(ctx, core.PermissionSessionRead)
	if err != nil {
		return nil, err
	}
	session, ok := identity.CallerFrom(ctx).Session()
	if !ok {
		return nil, errs.NewSessionError(op, errs.CodeSessionMissing, nil)
	}
	user, err := s.auth.Store.FindUserByID(ctx, userID)
	if err != nil {
		if errs.IsNotFound(err) {
			// The user was deleted after the session was resolved. The
			// session went with them.
			return nil, errs.NewSessionError(op, errs.CodeSessionInvalid, err)
		}
		return nil, errs.WrapOp(op, "user", err)
	}
	return &core.CurrentSession{
		Session: session,
		Fresh:   s.auth.SessionManager.IsFresh(&models.Session{State: models.SessionState(session.State), FreshAt: session.FreshAt}),
		User:    user,
	}, nil
}

var _ core.CallerSessions = (*DefaultCallerSessions)(nil)
