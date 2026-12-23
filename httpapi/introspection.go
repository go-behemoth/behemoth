package httpapi

import (
	"encoding/json"
	"net/http"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
)

// PathSessionIntrospect is the route on which a service asks whether a user's
// session is active: POST, below the router's base path.
const PathSessionIntrospect = "/session/introspect"

// IntrospectionRoutes returns POST /session/introspect, which answers through
// sessions. Boot mounts it below the base path when
// engine.BootConfig.Services lists a service.
func IntrospectionRoutes(sessions core.SessionIntrospector) []Route {
	// No session middleware: Introspect requires a service itself.
	return []Route{{Method: http.MethodPost, Path: PathSessionIntrospect, Handler: introspectHandler(sessions)}}
}

// introspectHandler answers with the session and the user's public columns,
// in the form of GET /session, or says only that the session isn't active.
//
//	{"active": true, "session": {"id": "...", ...}, "user": {...}}
//	{"active": false}
func introspectHandler(sessions core.SessionIntrospector) HandlerFunc {
	return func(rctx *RequestContext) error {
		var body behemoth.M
		if err := json.NewDecoder(rctx.Request.Body).Decode(&body); err != nil {
			return errs.NewValidationError("SessionIntrospector.Introspect", "request", err)
		}
		var req core.IntrospectionRequest
		if err := req.FromMap(body); err != nil {
			return err
		}
		found, err := sessions.Introspect(rctx.Ctx, req)
		if err != nil {
			return err
		}
		answer := behemoth.M{"active": found.Active}
		if found.Active {
			user, err := rctx.Auth.Public.Of(found.User)
			if err != nil {
				return err
			}
			answer["session"] = sessionBody(found.Session, found.Fresh)
			answer[SignInUserKey] = user
		}
		rctx.Response.SetHeader("Cache-Control", "no-store")
		return rctx.Response.JSON(http.StatusOK, answer)
	}
}
