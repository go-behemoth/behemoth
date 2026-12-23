package core

import (
	"context"

	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/identity"
	"github.com/go-behemoth/behemoth/models"
)

// PermissionSessionIntrospect is the admin permission that
// SessionIntrospector.Introspect requires: to ask about the session of any
// user. Core declares it. A service has it when it is listed in
// ServiceConfig.Permissions.
const PermissionSessionIntrospect Permission = "session:introspect"

// The keys of an introspection request's body.
const (
	keyIntrospectToken     = "token"
	keyIntrospectSessionID = "session_id"
)

// IntrospectionRequest names the session that Introspect looks up, by exactly
// one of its fields.
type IntrospectionRequest struct {
	// Token is the session's own token, as a client presents it. A session
	// token for other services (SessionTokens), which is a JWT, isn't one:
	// verify it, and pass its sid claim as SessionID.
	Token string
	// SessionID is the session's ID. A lookup by ID always reads the
	// database, and one by token reads the session cache first.
	SessionID string
}

// FromMap sets the request from a request body, whose keys are "token" and
// "session_id". A missing or null key leaves its field empty. A value that
// isn't a string is a validation error.
func (r *IntrospectionRequest) FromMap(data map[string]any) error {
	var read IntrospectionRequest
	for key, field := range map[string]*string{keyIntrospectToken: &read.Token, keyIntrospectSessionID: &read.SessionID} {
		value, ok := data[key].(string)
		if !ok && data[key] != nil {
			return errs.NewInvalidInputError("SessionIntrospector.Introspect", key, key+" must be a string", nil)
		}
		*field = value
	}
	*r = read
	return nil
}

// Introspection is what Introspect found.
type Introspection struct {
	// Active reports whether the session is in use: its user is signed in
	// with it. The other fields are set only when it is true.
	Active  bool
	Session identity.SessionRef
	// Fresh is SessionManager.IsFresh of the session.
	Fresh bool
	User  *models.User
}

// SessionIntrospector tells a service whether a user's session is active, and
// whose it is. CallerSessions has the flows on the caller's own session.
type SessionIntrospector interface {
	// Introspect looks up the session that req names, and its user. The
	// caller needs PermissionSessionIntrospect (Access.RequireAdmin), which a
	// system caller holds, and a service that it is listed for. A caller
	// that presented no credential gets an unauthorized error with
	// errs.CodeServiceKeyMissing.
	//
	// A session that is unknown, revoked, or expired, that waits for a
	// second factor, or whose user is gone isn't active, and the result
	// doesn't say which it is. A lookup that fails is an error, so that an
	// outage doesn't look like a sign-out. A request that names no session,
	// or names one in both ways, is a validation error.
	//
	// Introspect doesn't count as a use of the session, so it never extends
	// a rolling one (SessionManager.Touch).
	Introspect(ctx context.Context, req IntrospectionRequest) (*Introspection, error)
}
