package core

import (
	"context"

	"github.com/go-behemoth/behemoth/identity"
	"github.com/go-behemoth/behemoth/models"
)

// PermissionSessionRead is the permission CallerSessions.Current requires:
// reading the caller's own session and user. Core declares it.
const PermissionSessionRead Permission = "session:read"

// CurrentSession is the caller's session and the user it belongs to.
type CurrentSession struct {
	Session identity.SessionRef
	// Fresh is SessionManager.IsFresh of the session: whether a flow that
	// asks for a fresh session would accept it now.
	Fresh bool
	User  *models.User
}

// CallerSessions holds the flows on the caller's own sessions. They work
// the same however the user signed in, so they exist whichever plugins are
// installed. SessionManager, which they use, works on any session and checks
// no caller.
type CallerSessions interface {
	// Current returns the session of the caller on ctx and its user, whose
	// row it reads. The caller needs PermissionSessionRead
	// (Access.RequireUser) and a session. A caller that is not signed in
	// gets the reason as a session error, such as errs.CodeSessionExpired,
	// or errs.CodeSessionPending while a second factor is missing. A system
	// caller acting for a user has no session, and gets
	// errs.CodeSessionMissing.
	Current(ctx context.Context) (*CurrentSession, error)
}
