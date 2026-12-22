package echo

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-behemoth/behemoth/internal/routertest"
	"github.com/labstack/echo/v5"
)

// The adapter keeps what Behemoth promises on every router, and Echo still
// answers the rest as declared here.
func TestRouterContract(t *testing.T) {
	teapot := func(c *echo.Context) error { return c.NoContent(http.StatusTeapot) }
	routertest.Run(t, func() routertest.App {
		e := echo.New()
		return routertest.App{
			Driver: New(e),
			Handle: func(method, path string) {
				if method == "" {
					e.Any(toEchoPath(path), teapot)
					return
				}
				e.Add(method, toEchoPath(path), teapot)
			},
			Serve: func(req *http.Request) *http.Response {
				w := httptest.NewRecorder()
				e.ServeHTTP(w, req)
				return w.Result()
			},
		}
	}, routertest.Answers{
		// Not decoded: Echo matches the path as the client sent it when that
		// differs from how Go would write it.
		EncodedSlash: routertest.Answer{Status: http.StatusOK, ID: "a%2Fb"},
		EncodedAt:    routertest.Answer{Status: http.StatusOK, ID: "ada%40example.com"},
		// The last parameter of a path takes the rest of it, slashes included.
		TrailingSlash: routertest.Answer{Status: http.StatusOK, ID: "42/"},
		ExtraSegment:  routertest.Answer{Status: http.StatusOK, ID: "42/keys"},
		OtherCase:     routertest.Answer{Status: http.StatusNotFound},
		Head:          http.StatusMethodNotAllowed,
		OtherMethod:   http.StatusMethodNotAllowed,
	})
}
