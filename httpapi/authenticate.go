package httpapi

import (
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/identity"
)

// AuthenticateRequests returns the stage that authenticates a request before
// its route's own middlewares run. It reads the request's credential, has
// authn build the caller, and puts the caller on the context, replacing any
// caller the context carried.
//
// The credential is a service key when the request has one as a bearer token
// (core.IsServiceKey), whatever the carrier's delivery is, and a cookie next
// to it is then ignored. Otherwise it is the session token, which the stage
// reads where the delivery says (TokenCarrier.Extract).
//
// The stage then has the carrier write back what the outcome asks for: a
// session that has ended loses its cookie (Clear), and the cookie of a
// session the rolling expiration extended comes back with the new date
// (Extend). That response carries the session token, so it is marked
// Cache-Control: no-store after the handler has run.
//
// The router applies it to every route (Router.ApplyAuthentication). ipCfg
// resolves the client's address; nil trusts no proxy.
func AuthenticateRequests(authn core.Authenticator, carrier *TokenCarrier, ipCfg *ClientIPConfig) Middleware {
	if ipCfg == nil {
		ipCfg = &ClientIPConfig{}
	}
	return func(next HandlerFunc) HandlerFunc {
		return func(rctx *RequestContext) error {
			peer := identity.Peer{Transport: "http"}
			var cred *core.Credential
			var token string
			if r := rctx.Request; r != nil {
				peer.IPAddress = ClientIP(r, ipCfg)
				peer.UserAgent = r.UserAgent()
				if key, ok := bearerToken(r); ok && core.IsServiceKey(key) {
					cred = &core.Credential{Kind: core.CredentialService, Value: key}
				} else if t, ok := carrier.Extract(r); ok {
					token = t
					cred = &core.Credential{Kind: core.CredentialSession, Value: t}
				}
			}
			caller, outcome := authn.Authenticate(rctx.Ctx, cred, peer)
			rctx.Ctx = identity.WithCaller(rctx.Ctx, caller)

			if outcome.Ended {
				carrier.Clear(rctx)
			}
			tokenWritten := false
			if outcome.Extended != nil {
				tokenWritten = carrier.Extend(rctx, token, outcome.Extended.ExpiresAt)
			}
			err := next(rctx)
			if tokenWritten {
				rctx.Response.SetHeader("Cache-Control", "no-store")
			}
			return err
		}
	}
}

// ApplyAuthentication wraps every mounted route in AuthenticateRequests, with
// the router's carrier. Call it after the routes are mounted and before
// ApplyRateLimiting, so that a route's rate limit runs first and a flood of
// requests is refused before it costs a session lookup.
func (r *Router) ApplyAuthentication(authn core.Authenticator, ipCfg *ClientIPConfig) {
	stage := AuthenticateRequests(authn, r.carrier, ipCfg)
	for i := range r.routes {
		r.routes[i].Handler = stage(r.routes[i].Handler)
	}
}
