package httpapi

import (
	"net/http"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/identity"
)

// The routes on the caller's own session, below the router's base path.
const (
	// PathSession returns the caller's session and user: GET.
	PathSession = "/session"
	// PathSignOut ends the caller's session: POST.
	PathSignOut = "/sign-out"
)

// The response headers that GET /session names the caller in, next to the
// body. A gateway that asks Behemoth about each request, such as nginx with
// auth_request, can't read the body, and copies these onto the request it
// passes on. Only an answer with status 200 has them.
const (
	// AuthUserIDHeader holds the ID of the signed-in user.
	AuthUserIDHeader = "X-Auth-User-Id"
	// AuthSessionIDHeader holds the ID of the session, which is not a
	// credential.
	AuthSessionIDHeader = "X-Auth-Session-Id"
)

// SessionRoutes returns the routes on the caller's own session, through
// sessions. Boot mounts them below the base path, whichever plugins are
// installed.
func SessionRoutes(sessions core.CallerSessions) []Route {
	// No session middleware: each flow requires the caller itself.
	return []Route{
		{Method: http.MethodGet, Path: PathSession, Handler: currentSessionHandler(sessions)},
		{Method: http.MethodPost, Path: PathSignOut, Handler: signOutHandler(sessions)},
	}
}

// currentSessionHandler answers with the session and the user's public
// columns, and names both IDs in headers for a gateway (AuthUserIDHeader,
// AuthSessionIDHeader). The session's token is not among them: a script could
// read it there, which an HttpOnly cookie prevents.
//
//	{"session": {"id": "...", "expires_at": "2026-10-14T10:15:00Z", "fresh": true, "factors": ["password"]}, "user": {...}}
func currentSessionHandler(sessions core.CallerSessions) HandlerFunc {
	return func(rctx *RequestContext) error {
		current, err := sessions.Current(rctx.Ctx)
		if err != nil {
			return err
		}
		user, err := rctx.Auth.Public.Of(current.User)
		if err != nil {
			return err
		}
		rctx.Response.SetHeader("Cache-Control", "no-store")
		rctx.Response.SetHeader(AuthUserIDHeader, current.Session.UserID)
		rctx.Response.SetHeader(AuthSessionIDHeader, current.Session.ID)
		return rctx.Response.JSON(http.StatusOK, behemoth.M{
			"session":     sessionBody(current.Session, current.Fresh),
			SignInUserKey: user,
		})
	}
}

// sessionBody is what a client is sent of a session.
func sessionBody(session identity.SessionRef, fresh bool) behemoth.M {
	factors := session.Factors
	if factors == nil {
		factors = []string{} // an empty list in JSON, not null
	}
	return behemoth.M{
		"id":         session.ID,
		"expires_at": session.ExpiresAt.UTC().Format(time.RFC3339),
		"fresh":      fresh,
		"factors":    factors,
	}
}

// signOutHandler ends the caller's session, and then takes the token back:
// with a cookie delivery the response removes the cookie. A sign-out that
// failed leaves the token in place, so that the client can try again. After
// a 503, the row has ended the session, but a cached copy may still accept
// the token.
//
//	{"status": "signed_out"}
func signOutHandler(sessions core.CallerSessions) HandlerFunc {
	return func(rctx *RequestContext) error {
		if err := sessions.SignOut(rctx.Ctx); err != nil {
			return err
		}
		rctx.TokenCarrier.Clear(rctx)
		return rctx.Response.JSON(http.StatusOK, behemoth.M{"status": "signed_out"})
	}
}
