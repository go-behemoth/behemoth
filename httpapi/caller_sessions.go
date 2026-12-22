package httpapi

import (
	"net/http"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
)

// PathSession is the route that returns the caller's session and user: GET,
// below the router's base path.
const PathSession = "/session"

// SessionRoutes returns the routes on the caller's own session, through
// sessions. Boot mounts them below the base path, whichever plugins are
// installed.
func SessionRoutes(sessions core.CallerSessions) []Route {
	// No session middleware: each flow requires the caller itself.
	return []Route{{Method: http.MethodGet, Path: PathSession, Handler: currentSessionHandler(sessions)}}
}

// currentSessionHandler answers with the session and the user's public
// columns. The session's token is not among them: a script could read it
// there, which an HttpOnly cookie prevents.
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
		factors := current.Session.Factors
		if factors == nil {
			factors = []string{} // an empty list in JSON, not null
		}
		rctx.Response.SetHeader("Cache-Control", "no-store")
		return rctx.Response.JSON(http.StatusOK, behemoth.M{
			"session": behemoth.M{
				"id":         current.Session.ID,
				"expires_at": current.Session.ExpiresAt.UTC().Format(time.RFC3339),
				"fresh":      current.Fresh,
				"factors":    factors,
			},
			SignInUserKey: user,
		})
	}
}
