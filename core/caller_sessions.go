package core

import (
	"context"

	"github.com/go-behemoth/behemoth/identity"
	"github.com/go-behemoth/behemoth/models"
)

// The permissions the flows of CallerSessions require. Core declares them.
const (
	// PermissionSessionRead is for Current: reading the caller's own session
	// and user.
	PermissionSessionRead Permission = "session:read"
	// PermissionSignOut is for SignOut: ending the caller's own session.
	PermissionSignOut Permission = "session:sign_out"
)

// SessionRevokedSignOut is the reason SignOut records on the session it
// revokes (models.Session.RevokedReason).
const SessionRevokedSignOut = "user_logout"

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

	// SignOut revokes the session of the caller on ctx, between
	// auth.signOut.before and auth.signOut.after. The caller needs
	// PermissionSignOut (Access.RequireUser) and a session, and is refused
	// with the same errors as by Current without them. A session that waits
	// for its second factor can be ended too, which cancels the sign-in.
	// Its caller isn't signed in yet, so no permission is checked.
	//
	// SignOut writes no response. A route that calls it takes the token
	// back from the client afterwards (httpapi.TokenCarrier.Clear), as
	// POST /sign-out does. To end a session that isn't the caller's, use
	// SessionManager.Revoke.
	SignOut(ctx context.Context) error
}
