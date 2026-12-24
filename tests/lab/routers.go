package lab

import (
	"context"
	"net"
	"net/http"
	"time"

	chiadapter "github.com/go-behemoth/behemoth/plugins/adapters/chi"
	echoadapter "github.com/go-behemoth/behemoth/plugins/adapters/echo"
	fiberadapter "github.com/go-behemoth/behemoth/plugins/adapters/fiber"
	ginadapter "github.com/go-behemoth/behemoth/plugins/adapters/gin"
	"github.com/go-behemoth/behemoth/plugins/adapters/nethttp"

	"github.com/gin-gonic/gin"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-chi/chi/v5"
	"github.com/gofiber/fiber/v3"
	"github.com/labstack/echo/v5"
)

// router is a router that Behemoth has an adapter for.
type router struct {
	name string
	// build returns the adapter over a new router, and the server that
	// serves the router.
	build func() (httpapi.FrameworkDriver, server)
}

// server serves a router until Shutdown, which waits for the requests in
// progress. *http.Server is one.
type server interface {
	Serve(net.Listener) error
	Shutdown(context.Context) error
}

// routers returns every router. A new adapter is an entry here.
func routers() []router {
	return []router{
		{"nethttp", func() (httpapi.FrameworkDriver, server) {
			mux := http.NewServeMux()
			return nethttp.New(mux), serverOf(mux)
		}},
		{"chi", func() (httpapi.FrameworkDriver, server) {
			mux := chi.NewRouter()
			return chiadapter.New(mux), serverOf(mux)
		}},
		{"gin", func() (httpapi.FrameworkDriver, server) {
			gin.SetMode(gin.ReleaseMode) // the debug mode prints every route
			engine := gin.New()
			return ginadapter.New(engine), serverOf(engine)
		}},
		{"echo", func() (httpapi.FrameworkDriver, server) {
			e := echo.New()
			return echoadapter.New(e), serverOf(e)
		}},
		{"fiber", func() (httpapi.FrameworkDriver, server) {
			app := fiber.New()
			return fiberadapter.New(app), fiberServer{app}
		}},
	}
}

func routerNamed(name string) (router, bool) {
	for _, router := range routers() {
		if router.name == name {
			return router, true
		}
	}
	return router{}, false
}

func serverOf(handler http.Handler) *http.Server {
	return &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
}

// fiberServer serves a Fiber app, which has a server of its own.
type fiberServer struct{ app *fiber.App }

func (s fiberServer) Serve(listener net.Listener) error {
	return s.app.Listener(listener, fiber.ListenConfig{DisableStartupMessage: true})
}

func (s fiberServer) Shutdown(ctx context.Context) error { return s.app.ShutdownWithContext(ctx) }
