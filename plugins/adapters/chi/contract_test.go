package chi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-behemoth/behemoth/internal/routertest"
	"github.com/go-chi/chi/v5"
)

// The adapter keeps what Behemoth promises on every router, and chi still
// answers the rest as declared here.
func TestRouterContract(t *testing.T) {
	teapot := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }
	routertest.Run(t, func() routertest.App {
		r := chi.NewRouter()
		return routertest.App{
			Driver: New(r),
			Handle: func(method, path string) {
				if method == "" {
					r.HandleFunc(path, teapot)
					return
				}
				r.MethodFunc(method, path, teapot)
			},
			Serve: func(req *http.Request) *http.Response {
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				return w.Result()
			},
		}
	}, routertest.Answers{
		// Not decoded: chi matches the path as the client sent it when that
		// differs from how Go would write it.
		EncodedSlash:  routertest.Answer{Status: http.StatusOK, ID: "a%2Fb"},
		EncodedAt:     routertest.Answer{Status: http.StatusOK, ID: "ada%40example.com"},
		TrailingSlash: routertest.Answer{Status: http.StatusNotFound},
		ExtraSegment:  routertest.Answer{Status: http.StatusNotFound},
		OtherCase:     routertest.Answer{Status: http.StatusNotFound},
		Head:          http.StatusMethodNotAllowed,
		OtherMethod:   http.StatusMethodNotAllowed,
	})
}
