// Package chi mounts behemoth's routes onto an application's chi.Router:
//
//	r := chi.NewRouter()
//	inst, err := engine.Boot(ctx, app, db, engine.BootConfig{HTTP: chiadapter.New(r), ...})
//
// chi and behemoth share the {param} path syntax, so paths are used as-is.
package chi

import (
	"fmt"
	"net/http"
	"path"
	"regexp"
	"strings"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/internal/pathparam"
	"github.com/go-chi/chi/v5"
)

type ChiDriver struct {
	router chi.Router
}

// New returns a driver mounting onto router: a *chi.Mux, or any chi.Router
// such as one returned by Group or Route.
func New(router chi.Router) *ChiDriver {
	return &ChiDriver{router: router}
}

// Mount implements [httpapi.FrameworkDriver].
//
// chi silently replaces a route registered twice, so conflicts with the
// application's existing routes are checked here, by method and pattern. To
// chi, two patterns that differ only in the names of their parameters are
// one route, so the names are left out of the comparison. Panics chi raises
// for an invalid route are returned as errors.
func (cd *ChiDriver) Mount(routes ...httpapi.Route) error {
	existing, err := cd.existingRoutes()
	if err != nil {
		return err
	}
	for _, rt := range routes {
		key := newRouteKey(rt.Method, rt.Path)
		if existing[key] {
			return fmt.Errorf("chi: cannot mount %s %s: route already registered", rt.Method, rt.Path)
		}
		if err := cd.handle(rt); err != nil {
			return err
		}
		existing[key] = true
	}
	return nil
}

type routeKey struct{ method, path string }

// paramName matches the opening of a parameter and its name: "{id" of
// "{id}" and of "{id:[0-9]+}". The expression after the colon stays in the
// key, because chi keeps such a route apart from one without it.
var paramName = regexp.MustCompile(`\{[^{}:]*`)

// newRouteKey returns the key that two routes share when chi would answer
// the same requests with them.
func newRouteKey(method, path string) routeKey {
	return routeKey{method, paramName.ReplaceAllString(path, "{")}
}

func (cd *ChiDriver) existingRoutes() (map[routeKey]bool, error) {
	existing := map[routeKey]bool{}
	err := chi.Walk(cd.router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		existing[newRouteKey(method, route)] = true
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("chi: cannot list existing routes: %w", err)
	}
	return existing, nil
}

func (cd *ChiDriver) handle(rt httpapi.Route) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("chi: cannot mount %s %s: %v", rt.Method, rt.Path, r)
		}
	}()

	handler := rt.Handler
	cd.router.Method(rt.Method, rt.Path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rctx := buildRequestContext(r, rt.Path)
		if err := handler(rctx); err != nil {
			// Routes arrive with errors already mapped to responses; an
			// error here means the response itself could not be built.
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		rctx.Response.Flush(w)
	}))
	return nil
}

// buildRequestContext returns the context of a request to the route with
// pattern. chi reads the parameters from URL.RawPath when it is set, unless a
// middleware gave it another path, and leaves them as they were sent.
//
// The middleware CleanPath and StripSlashes can shorten the undecoded path,
// so the parameters are also compared with its clean form.
//
// Known gap: below a router or a middleware that has set the path already,
// URLFormat removes the extension from the undecoded path. The parameters of
// such a request stay as they were sent.
func buildRequestContext(r *http.Request, pattern string) *httpapi.RequestContext {
	params := map[string]string{}
	if rc := chi.RouteContext(r.Context()); rc != nil {
		for i, key := range rc.URLParams.Keys {
			params[key] = rc.URLParams.Values[i]
		}
	}
	if raw := r.URL.RawPath; raw != "" {
		pathparam.Decode(pattern, params, lastSegments(raw, pattern), lastSegments(path.Clean(raw), pattern))
	}

	return &httpapi.RequestContext{
		Ctx:      r.Context(),
		Request:  r,
		Response: httpapi.NewResponseRecorder(),
		Values:   make(behemoth.M),
		Params:   params,
	}
}

// lastSegments returns the end of path, with as many segments as pattern has,
// or "" when path has fewer. The driver's router can be a subrouter, whose
// prefix is in the request's path but missing from the pattern. Counting
// segments works because a chi parameter never spans more than one.
func lastSegments(path, pattern string) string {
	start := len(path)
	for range strings.Count(pattern, "/") {
		if start = strings.LastIndexByte(path[:start], '/'); start < 0 {
			return ""
		}
	}
	return path[start:]
}

var _ httpapi.FrameworkDriver = (*ChiDriver)(nil)
