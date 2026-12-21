package service

import (
	"net/http"
	"slices"
	"strings"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/telemetry"
)

// corsMaxAge is the Access-Control-Max-Age of a preflight's answer, in
// seconds: two hours, the most that Chrome keeps an answer. Without it a
// browser keeps one for 5 seconds, and nearly every call would cost two round
// trips.
const corsMaxAge = "7200"

// bodyUntrustedOrigin is the answer to a preflight from an origin that isn't
// trusted. The origin check refuses a request with the same body.
const bodyUntrustedOrigin = `{"error":"request from an untrusted origin","code":"` + errs.CodeUntrustedOrigin + `"}`

// maxLoggedOrigin bounds the Origin that a log line quotes. The header comes
// from the client.
const maxLoggedOrigin = 256

// cors answers the CORS requests of a browser, for a front end on another
// origin than the service. The trusted origins are router.trusted_origins,
// the ones that the origin check accepts a state-changing request from, so
// that the two checks agree.
//
//   - A preflight (OPTIONS with Access-Control-Request-Method) from a
//     trusted origin gets 204, with the methods of the routes, the headers
//     that a client sends (Content-Type, Authorization, and the request ID),
//     and Access-Control-Max-Age. next doesn't see it.
//   - A preflight from another origin gets 403 with untrusted_origin, and no
//     CORS header.
//   - Any other request goes to next. From a trusted origin, its answer
//     allows that origin, and exposes the headers that a client reads:
//     Set-Auth-Token, Retry-After, and the request ID.
//
// Under a delivery that reads a cookie, the answers to a trusted origin allow
// credentials, so that the browser sends the session cookie and keeps the one
// a sign-in sets. Every answer gets Vary: Origin, since its CORS headers
// depend on the request's Origin, and a shared cache can keep an answer such
// as the key set's.
type cors struct {
	next            http.Handler
	trusted         core.OriginValidator
	credentials     bool   // the delivery reads a cookie
	methods         string // the methods of the routes, for a preflight
	allowHeaders    string // the request headers that a client sends
	exposeHeaders   string // the response headers that a client reads
	requestIDHeader string
	logger          telemetry.Logger
}

// newCORS returns next behind cors. trusted is the instance's
// AuthContext.Origins, router is the file's section, requestIDHeader the
// header of the request ID, and methods the methods of the mounted routes.
func newCORS(next http.Handler, trusted core.OriginValidator, router httpapi.RouterConfig, requestIDHeader string, methods []string, logger telemetry.Logger) *cors {
	return &cors{
		next:            next,
		trusted:         trusted,
		credentials:     router.Carrier.WithDefaults().Delivery.ReadsCookie(),
		methods:         strings.Join(methods, ", "),
		allowHeaders:    "Content-Type, Authorization, " + requestIDHeader,
		exposeHeaders:   httpapi.SessionTokenHeader + ", Retry-After, " + requestIDHeader,
		requestIDHeader: requestIDHeader,
		logger:          logger,
	}
}

func (c *cors) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Add("Vary", "Origin")
	origin, trusted := c.origin(r)
	if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
		if !trusted {
			id := refuse(w, r, c.requestIDHeader, http.StatusForbidden, bodyUntrustedOrigin)
			if len(origin) > maxLoggedOrigin {
				origin = origin[:maxLoggedOrigin]
			}
			c.logger.Debug(telemetry.ContextWithRequestID(r.Context(), id), "request rejected", behemoth.M{
				telemetry.FieldMethod: r.Method,
				telemetry.FieldStatus: http.StatusForbidden,
				telemetry.FieldError:  "a preflight from an origin that router.trusted_origins doesn't list: " + origin,
			})
			return
		}
		c.allow(header, origin)
		if c.methods != "" {
			header.Set("Access-Control-Allow-Methods", c.methods)
		}
		header.Set("Access-Control-Allow-Headers", c.allowHeaders)
		header.Set("Access-Control-Max-Age", corsMaxAge)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if trusted {
		c.allow(header, origin)
		header.Set("Access-Control-Expose-Headers", c.exposeHeaders)
	}
	c.next.ServeHTTP(w, r)
}

// allow lets origin read the answer, and send credentials under a delivery
// that reads a cookie. The origin is the one the browser sent: it compares the
// header with its own origin, byte for byte.
func (c *cors) allow(header http.Header, origin string) {
	header.Set("Access-Control-Allow-Origin", origin)
	if c.credentials {
		header.Set("Access-Control-Allow-Credentials", "true")
	}
}

// origin returns the Origin of r, and whether it is trusted. A request with
// more than one Origin header isn't, and neither is "null", which a sandboxed
// frame or a file sends.
func (c *cors) origin(r *http.Request) (string, bool) {
	values := r.Header.Values("Origin")
	if len(values) != 1 {
		return strings.Join(values, ", "), false
	}
	return values[0], c.trusted.IsTrusted(values[0])
}

// routeMethods is the HTTP driver of serve. It mounts the routes with the
// nethttp driver, and keeps the methods they use, which the answer to a
// preflight lists.
type routeMethods struct {
	httpapi.FrameworkDriver
	methods []string // sorted, each once
}

// Mount implements httpapi.FrameworkDriver.
func (m *routeMethods) Mount(routes ...httpapi.Route) error {
	for _, route := range routes {
		if !slices.Contains(m.methods, route.Method) {
			m.methods = append(m.methods, route.Method)
		}
	}
	slices.Sort(m.methods)
	return m.FrameworkDriver.Mount(routes...)
}
