package nethttp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth/internal/routertest"
)

// The adapter keeps what Behemoth promises on every router, and the mux still
// answers the rest as declared here.
func TestRouterContract(t *testing.T) {
	routertest.Run(t, func() routertest.App {
		mux := http.NewServeMux()
		return routertest.App{
			Driver: New(mux),
			Handle: func(method, path string) { mux.HandleFunc(strings.TrimSpace(method+" "+path), teapot) },
			Serve: func(req *http.Request) *http.Response {
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, req)
				return w.Result()
			},
		}
	}, routertest.Answers{
		EncodedSlash:  routertest.Answer{Status: http.StatusOK, ID: "a/b"},
		EncodedAt:     routertest.Answer{Status: http.StatusOK, ID: "ada@example.com"},
		TrailingSlash: routertest.Answer{Status: http.StatusNotFound},
		ExtraSegment:  routertest.Answer{Status: http.StatusNotFound},
		OtherCase:     routertest.Answer{Status: http.StatusNotFound},
		Head:          http.StatusOK,
		OtherMethod:   http.StatusMethodNotAllowed,
	})
}
