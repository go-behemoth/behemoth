package fiber

import (
	"net/http"
	"testing"

	"github.com/go-behemoth/behemoth/internal/routertest"
	"github.com/gofiber/fiber/v3"
)

// The adapter keeps what Behemoth promises on every router, and Fiber still
// answers the rest as declared here.
func TestRouterContract(t *testing.T) {
	teapot := func(c fiber.Ctx) error { return c.SendStatus(http.StatusTeapot) }
	routertest.Run(t, func() routertest.App {
		app := fiber.New()
		return routertest.App{
			Driver: New(app),
			Handle: func(method, path string) {
				if method == "" {
					app.All(toFiberPath(path), teapot)
					return
				}
				app.Add([]string{method}, toFiberPath(path), teapot)
			},
			Serve: func(req *http.Request) *http.Response {
				resp, err := app.Test(req)
				if err != nil {
					t.Fatal(err)
				}
				return resp
			},
		}
	}, routertest.Answers{
		EncodedSlash:  routertest.Answer{Status: http.StatusOK, ID: "a/b"},
		EncodedAt:     routertest.Answer{Status: http.StatusOK, ID: "ada@example.com"},
		TrailingSlash: routertest.Answer{Status: http.StatusOK, ID: "42"},
		ExtraSegment:  routertest.Answer{Status: http.StatusNotFound},
		OtherCase:     routertest.Answer{Status: http.StatusOK, ID: "42"},
		Head:          http.StatusOK,
		OtherMethod:   http.StatusMethodNotAllowed,
		// Fiber tries the routes in the order they were registered.
		FirstRouteWins: true,
	})
}
