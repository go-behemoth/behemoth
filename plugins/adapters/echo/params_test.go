package echo

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth/internal/routertest"
	"github.com/labstack/echo/v5"
)

// serveWith returns the App of a driver on e, which root reaches.
func serveWith(root http.Handler, e *echo.Echo, address func(string) string) routertest.App {
	return routertest.App{
		Driver: New(e),
		Serve: func(req *http.Request) *http.Response {
			w := httptest.NewRecorder()
			root.ServeHTTP(w, req)
			return w.Result()
		},
		Address: address,
	}
}

// pathRouters returns routers that read a parameter from the undecoded path
// or from the decoded one, that decode it themselves, and whose middleware
// rewrites the path.
func pathRouters() map[string]routertest.App {
	apps := map[string]routertest.App{}
	for name, cfg := range map[string]echo.RouterConfig{
		"default":                   {},
		"UnescapePathParamValues":   {UnescapePathParamValues: true},
		"UseEscapedPathForMatching": {UseEscapedPathForMatching: true}, // despite its name, the decoded path
		"both":                      {UnescapePathParamValues: true, UseEscapedPathForMatching: true},
	} {
		e := echo.NewWithConfig(echo.Config{Router: echo.NewRouter(cfg)})
		apps[name] = serveWith(e, e, nil)

		slash := echo.NewWithConfig(echo.Config{Router: echo.NewRouter(cfg)})
		slash.Pre(removeTrailingSlash)
		apps[name+", a removed slash"] = serveWith(slash, slash, func(path string) string { return path + "/" })

		below := echo.NewWithConfig(echo.Config{Router: echo.NewRouter(cfg)})
		apps[name+", http.StripPrefix"] = serveWith(http.StripPrefix("/v1", below), below, func(path string) string { return "/v1" + path })
	}
	return apps
}

// removeTrailingSlash rewrites both forms of the path before the routing, as
// Echo's middleware of that name does. Echo's own is not used, because its
// package needs a module that the adapter doesn't.
func removeTrailingSlash(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		u := c.Request().URL
		u.Path, u.RawPath = strings.TrimSuffix(u.Path, "/"), strings.TrimSuffix(u.RawPath, "/")
		return next(c)
	}
}

// A handler reads the client's text, decoded once, whichever path Echo
// matches and whether or not Echo decodes the parameter.
func TestParameterValuesWhateverPathEchoMatches(t *testing.T) {
	for name, app := range pathRouters() {
		t.Run(name, func(t *testing.T) { routertest.ParameterValues(t, app) })
	}
}

func FuzzParameterValues(f *testing.F) { routertest.FuzzParameterValues(f, pathRouters()) }
