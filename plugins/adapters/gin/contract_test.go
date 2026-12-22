package gin

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/go-behemoth/behemoth/internal/routertest"
)

// The adapter keeps what Behemoth promises on every router, and gin still
// answers the rest as declared here.
func TestRouterContract(t *testing.T) {
	gin.SetMode(gin.TestMode)
	teapot := func(c *gin.Context) { c.Status(http.StatusTeapot) }
	routertest.Run(t, func() routertest.App {
		engine := gin.New()
		return routertest.App{
			Driver: New(engine),
			Handle: func(method, path string) {
				if method == "" {
					engine.Any(toGinPath(path), teapot)
					return
				}
				engine.Handle(method, toGinPath(path), teapot)
			},
			Serve: func(req *http.Request) *http.Response {
				w := httptest.NewRecorder()
				engine.ServeHTTP(w, req)
				return w.Result()
			},
		}
	}, routertest.Answers{
		EncodedSlash:  routertest.Answer{Status: http.StatusNotFound},
		EncodedAt:     routertest.Answer{Status: http.StatusOK, ID: "ada@example.com"},
		TrailingSlash: routertest.Answer{Status: http.StatusMovedPermanently},
		ExtraSegment:  routertest.Answer{Status: http.StatusNotFound},
		OtherCase:     routertest.Answer{Status: http.StatusNotFound},
		Head:          http.StatusNotFound,
		OtherMethod:   http.StatusNotFound,
	})
}
