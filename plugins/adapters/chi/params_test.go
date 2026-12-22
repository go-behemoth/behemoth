package chi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/internal/routertest"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// serveWith returns the App of a driver on router, which root reaches.
func serveWith(root http.Handler, router chi.Router, address func(string) string) routertest.App {
	return routertest.App{
		Driver: New(router),
		Serve: func(req *http.Request) *http.Response {
			w := httptest.NewRecorder()
			root.ServeHTTP(w, req)
			return w.Result()
		},
		Address: address,
	}
}

// pathRouters returns routers that give chi the path of a request in
// different ways: undecoded or decoded, whole or without a prefix, and
// shortened by a middleware.
func pathRouters() map[string]routertest.App {
	apps := map[string]routertest.App{}
	before := func(prefix string) func(string) string { return func(path string) string { return prefix + path } }
	withSlash := func(path string) string { return path + "/" }
	add := func(name string, address func(string) string, middlewares ...func(http.Handler) http.Handler) {
		r := chi.NewRouter()
		r.Use(middlewares...)
		apps[name] = serveWith(r, r, address)
	}
	below := func(name, pattern, prefix string, address func(string) string, middlewares ...func(http.Handler) http.Handler) {
		root, sub := chi.NewRouter(), chi.NewRouter()
		sub.Use(middlewares...)
		root.Mount(pattern, sub)
		apps[name] = serveWith(root, sub, func(path string) string { return prefix + address(path) })
	}
	same := before("")

	add("default", nil)
	// StripSlashes matches the decoded path when it removes a slash, and
	// leaves the choice to chi when there is none.
	add("StripSlashes", withSlash, middleware.StripSlashes)
	add("StripSlashes without a slash", nil, middleware.StripSlashes)
	// CleanPath matches the undecoded path, without its double slashes.
	add("CleanPath", func(path string) string { return strings.ReplaceAll(path, "/", "//") }, middleware.CleanPath)
	add("CleanPath and StripSlashes", func(path string) string { return "/" + path + "/" }, middleware.CleanPath, middleware.StripSlashes)
	// URLFormat matches the decoded path when it removes an extension.
	add("URLFormat", func(path string) string { return path + ".json" }, middleware.URLFormat)

	below("a subrouter", "/v1", "/v1", same)
	below("a subrouter with StripSlashes", "/v1", "/v1", withSlash, middleware.StripSlashes)
	below("a subrouter below a parameter", "/orgs/{org}", "/orgs/a%2Fb", same)
	below("a subrouter below a parameter of the same name", "/orgs/{id}", "/orgs/%2540%2C", same)

	r := chi.NewRouter()
	r.Route("/v1", func(v1 chi.Router) {
		v1.Route("/auth", func(auth chi.Router) { apps["a route in a route"] = serveWith(r, auth, before("/v1/auth")) })
	})
	r = chi.NewRouter()
	r.Group(func(group chi.Router) {
		group.Use(middleware.NoCache)
		apps["a group"] = serveWith(r, group, nil)
	})
	r = chi.NewRouter()
	apps["http.StripPrefix"] = serveWith(http.StripPrefix("/v1", r), r, before("/v1"))
	return apps
}

// A handler reads the client's text, decoded once, whichever path chi was
// given to match.
func TestParameterValuesWhateverPathChiMatches(t *testing.T) {
	for name, app := range pathRouters() {
		t.Run(name, func(t *testing.T) { routertest.ParameterValues(t, app) })
	}
}

func FuzzParameterValues(f *testing.F) { routertest.FuzzParameterValues(f, pathRouters()) }

// URLFormat below a router that has set the path removes the extension from
// the undecoded one. What is left can't be told from decoded text, so the
// value stays as it was sent.
func TestParameterStaysAsSentUnderURLFormatInASubrouter(t *testing.T) {
	root, sub := chi.NewRouter(), chi.NewRouter()
	sub.Use(middleware.URLFormat)
	root.Mount("/v1", sub)
	var got string
	if err := New(sub).Mount(httpapi.Route{Method: http.MethodGet, Path: "/users/{id}", Handler: func(rctx *httpapi.RequestContext) error {
		got = rctx.Param("id")
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	root.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/users/a%2Cb%2540.json", nil))
	if got != "a%2Cb%2540" {
		t.Errorf("got %q, want the value as it was sent", got)
	}
}
