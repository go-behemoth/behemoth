# Router adapters

Behemoth does not run an HTTP server. You create your router, register your own routes on it, and hand it to `Boot` wrapped in an adapter. `Boot` adds Behemoth's routes to it under `RouterConfig.BasePath` (default `/api/auth`). You start the server as you always do.

This page lists the adapters and covers what is specific to each router.

## Adapters

| Router | Import path | Installed with | Constructor takes |
| --- | --- | --- | --- |
| `net/http` (`http.ServeMux`) | `github.com/go-behemoth/behemoth/plugins/adapters/nethttp` | Behemoth itself | `*http.ServeMux` |
| Gin | `github.com/go-behemoth/behemoth/plugins/adapters/gin` | its own `go get` | `*gin.Engine` or a `*gin.RouterGroup` |
| Echo v5 | `github.com/go-behemoth/behemoth/plugins/adapters/echo` | its own `go get` | `*echo.Echo` |
| chi v5 | `github.com/go-behemoth/behemoth/plugins/adapters/chi` | its own `go get` | `chi.Router`: a mux, a `Group`, or a `Route` |
| Fiber v3 | `github.com/go-behemoth/behemoth/plugins/adapters/fiber` | its own `go get` | `*fiber.App` |

The framework adapters are separate modules, so your application downloads Gin only if it uses Gin. The `net/http` adapter needs nothing outside the standard library and is part of Behemoth's module.

Every adapter has one function, `New`, and its result goes into `BootConfig.HTTP`:

```go
inst, err := engine.Boot(ctx, app, db, engine.BootConfig{
	Crypto: cryptoCfg,
	Router: httpapi.RouterConfig{BasePath: "/api/auth"}, // optional; the default is shown
	HTTP:   nethttp.New(mux),
})
```

These hold for all of them:

- Behemoth adds routes and changes nothing else on your router: no middleware, no error handler, no server settings.
- Register your own routes before `Boot`. If one of them is the same route as one of Behemoth's, `Boot` returns an error and your route is left as it was.
- With `HTTP` left nil, `Boot` builds and checks the routes without serving them. Use that in a worker or a CLI.

## Shut down

`Boot` returns an `*engine.Instance`. Its `Auth` field is the `*core.AuthContext`, which the examples in these pages call `ac`. Plugins receive the same value in `Init`. Its `Close` method stops what `Boot` started: the secret watch, the purges of old rows, the [background work of plugins](plugin-background-work.md), and the queues that send mail and text messages in the background. `Close` returns when all of it has stopped and the queued messages are sent, or when its context ends. Its error names what did not finish, such as `mail queue: context deadline exceeded`. A part that had nothing left to do is not named, even when the context has already ended.

`Close` leaves alone what you gave `Boot`, such as your router, your database, and your telemetry. Stop things in this order:

1. Your HTTP server, so that the requests still running finish while the queues still take their messages.
2. The instance, with `Close`.
3. Your telemetry, then your database.

```go
inst, err := engine.Boot(ctx, app, db, engine.BootConfig{
	Crypto: cryptoCfg,
	HTTP:   nethttp.New(mux),
})
if err != nil {
	log.Fatal(err)
}

stopped, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
defer stop()
server := &http.Server{Addr: ":8080", Handler: mux}
go func() {
	if err := server.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatal(err)
	}
}()
<-stopped.Done()

// The shutdown gets ten seconds, from a context the signal did not end.
shutdownCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
defer cancel()
if err := server.Shutdown(shutdownCtx); err != nil {
	log.Print(err)
}
if err := inst.Close(shutdownCtx); err != nil {
	log.Print(err)
}
// Then flush your telemetry, and close your database.
```

The context you give `Boot` bounds `Boot` alone: the database checks and the first load of the secrets. What `Boot` starts keeps the values of that context, but not its deadline or its cancellation, and runs until `Close`. So you can give `Boot` a context with a timeout. When `Boot` fails, it stops what it started before it returns, and there is no instance to close.

[examples/quickstart](../../examples/quickstart) is a complete server that stops this way.

## Check readiness

`Instance.Ready` reports whether the instance can serve requests. It returns nil when the database answers, and the key-value storage when you gave `Boot` one. Behemoth adds no health route: wire `Ready` to one of your own, such as the route a Kubernetes readiness probe calls.

```go
mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := inst.Ready(ctx); err != nil {
		log.Printf("not ready: %v", err)
		http.Error(w, "not ready", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
})
```

- Give `Ready` a deadline shorter than the probe's timeout, so that a database that stops answering fails the check before the probe gives up. `Ready` adds no timeout of its own.
- `Ready` reads one row from the database and one key from the key-value storage. A read that finds nothing is an answer. A missing table or a refused permission fails the check.
- The error names each part that failed, such as `database: context deadline exceeded`. It can hold the text of a database error, so log it and keep it out of the response.
- From the start of `Close`, `Ready` returns `engine.ErrInstanceClosed`, so a load balancer stops sending requests while the queues drain.
- `Ready` doesn't check the mail and SMS senders, the OAuth providers, or the secret source. Requests can still be served while they are down.
- Don't use `Ready` for a liveness probe. A database outage would then restart every replica, and a restart doesn't bring the database back.

`Ready` logs nothing and records no metric, since a probe calls it often.

## net/http

```go
import "github.com/go-behemoth/behemoth/plugins/adapters/nethttp"

mux := http.NewServeMux()
mux.HandleFunc("GET /{$}", home) // your own routes

inst, err := engine.Boot(ctx, app, db, engine.BootConfig{
	Crypto: cryptoCfg,
	HTTP:   nethttp.New(mux),
})
if err != nil {
	log.Fatal(err)
}

stopped, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
defer stop()
server := &http.Server{Addr: ":8080", Handler: mux}
go func() {
	if err := server.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatal(err)
	}
}()
<-stopped.Done()

// The shutdown gets ten seconds, from a context the signal did not end.
shutdownCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
defer cancel()
if err := server.Shutdown(shutdownCtx); err != nil {
	log.Print(err)
}
if err := inst.Close(shutdownCtx); err != nil {
	log.Print(err)
}
```

[Shut down](#shut-down) explains the order of these calls.

Behemoth registers each route as a method and a path, for example `POST /api/auth/sign-in/email`. Register your own patterns before `Boot`.

### Conflicts with your patterns

`Boot` returns an error when one of your patterns already answers a route of Behemoth's. Your pattern is left as it was.

| Your pattern | Behemoth's route | Result |
| --- | --- | --- |
| `POST /api/auth/sign-in/email` | `POST /api/auth/sign-in/email` | Error. It is the same route. |
| `/api/auth/sign-in/email` (no method, so every method) | `POST /api/auth/sign-in/email` | Error. The mux alone would accept both and give `POST` to Behemoth, and your handler would lose it without notice. |
| `/api/auth/{action}` (no method, a wildcard) | `POST /api/auth/sign-in/email` | Error, for the same reason. |
| `GET /api/auth/sign-in/email` | `POST /api/auth/sign-in/email` | No error. The methods differ. |
| `POST /api/auth/{action}` | `POST /api/auth/sign-in/email` | No error. Your pattern names its method, so the mux's own rule applies: the more specific pattern answers, which is Behemoth's. |
| `/api/`, `/`, or `/api/auth/{rest...}` (a subtree) | `POST /api/auth/sign-in/email` | No error. A subtree is a catch-all: your handler answers what no more specific pattern claims. |

To fix an error, give your pattern its methods (`GET /api/auth/{action}`), move it to another path, or move Behemoth with `RouterConfig.BasePath`.

> [!WARNING]
> The conflict check looks at the mux you pass to `nethttp.New`, once, when `Boot` runs. It cannot see the cases below, and the mux reports none of them. In each one a request reaches a different handler than you expect.
>
> | Case | What happens | What to do |
> | --- | --- | --- |
> | You register a pattern without a method on one of Behemoth's paths after `Boot`. | No error. Behemoth answers its method and your handler gets the others. | Register all your patterns before `Boot`. |
> | Your pattern has a host, such as `auth.example.com/api/auth/sign-out`. | No error. On that host your handler answers every method and Behemoth's route is not reached. | Keep host patterns off Behemoth's paths. |
> | Behemoth has a mux of its own (see below), and your main mux has a pattern below the one you registered Behemoth's mux under, such as `POST /api/auth/sign-out` next to `/api/auth/`. | No error. Your main mux sends those requests to your handler and they never reach Behemoth. | Keep the main mux free of patterns under Behemoth's base path. |
>
> After `Boot`, send one request to each of Behemoth's routes you rely on, for example in a test of your server, to confirm that Behemoth answers it.

### Middleware around Behemoth's routes

Give Behemoth a mux of its own and register that mux, wrapped, on yours:

```go
authMux := http.NewServeMux()

inst, err := engine.Boot(ctx, app, db, engine.BootConfig{
	Crypto: cryptoCfg,
	HTTP:   nethttp.New(authMux),
})

mux.Handle("/api/auth/", logRequests(authMux))
```

Do not strip the prefix: Behemoth's routes carry the full path. The conflict check then covers `authMux` only, which is the third case of the warning above.

### `HEAD` requests

The mux sends a `HEAD` request to the matching `GET` route.

## Fiber

```go
import (
	fiberadapter "github.com/go-behemoth/behemoth/plugins/adapters/fiber"
	"github.com/gofiber/fiber/v3"
)

fiberApp := fiber.New()
fiberApp.Get("/", home) // your own routes

inst, err := engine.Boot(ctx, app, db, engine.BootConfig{
	Crypto: cryptoCfg,
	HTTP:   fiberadapter.New(fiberApp),
})
if err != nil {
	log.Fatal(err)
}

stopped, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
defer stop()
go func() {
	if err := fiberApp.Listen(":8080"); err != nil {
		log.Fatal(err)
	}
}()
<-stopped.Done()

// The shutdown gets ten seconds, from a context the signal did not end.
shutdownCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
defer cancel()
if err := fiberApp.ShutdownWithContext(shutdownCtx); err != nil {
	log.Print(err)
}
if err := inst.Close(shutdownCtx); err != nil {
	log.Print(err)
}
```

`Listen` returns nil after a shutdown, so `log.Fatal` runs only when the server fails. Stop the app before the instance, as [Shut down](#shut-down) explains.

The adapter is for Fiber v3. `New` takes the app itself and not a group.

Register your routes and middleware before `Boot`. Fiber accepts the same route twice and runs the one registered first, so order decides what happens:

| You register | When | Result |
| --- | --- | --- |
| a route with the method and path of one of Behemoth's | before `Boot` | `Boot` returns an error |
| the same | after `Boot` | No error. Behemoth's route answers and yours is never reached. |
| middleware with `Use` on Behemoth's path | before `Boot` | It runs around Behemoth's routes |
| the same | after `Boot` | It does not run for Behemoth's routes |

Paths are compared the way your app matches them: without case unless you set `Config.CaseSensitive`, and without a trailing slash unless you set `Config.StrictRouting`.

To run your middleware around Behemoth's routes, register it on their path:

```go
fiberApp.Use("/api/auth", logRequests)
// then Boot
```

Fiber differs from the `net/http` routers in a few ways that reach your hooks and plugins:

| Topic | On Fiber |
| --- | --- |
| The request | Handlers and hooks get a `*http.Request` like on any other router. The adapter builds it from Fiber's request and copies it, so it stays valid after the handler returns. You do not need `Config.Immutable` for Behemoth. |
| The context | It is `c.Context()`. To pass a context to Behemoth, such as the span of a tracing middleware, set it in your middleware with `c.SetContext`. It is not cancelled when the client disconnects. |
| The client's address | Behemoth reads the connection's address and `RouterConfig.TrustedProxies`, as on every router. Fiber's `TrustProxy` setting does not apply to Behemoth's routes. |
| Path parameters | A plugin reads them decoded (`a b` for `a%20b`), whether or not you set `Config.UnescapePath`. |
| A request URI Go cannot parse | The route answers `400`. One example is a path with a broken percent escape, such as `%zz`. |
| `HEAD` requests | Fiber answers them with the matching `GET` route unless you set `Config.DisableHeadAutoRegister`. |

## Gin, Echo, and chi

```go
import ginadapter "github.com/go-behemoth/behemoth/plugins/adapters/gin"

ginEngine := gin.New()
// HTTP: ginadapter.New(ginEngine)
```

```go
import echoadapter "github.com/go-behemoth/behemoth/plugins/adapters/echo"

e := echo.New()
// HTTP: echoadapter.New(e)
```

```go
import chiadapter "github.com/go-behemoth/behemoth/plugins/adapters/chi"

r := chi.NewRouter()
// HTTP: chiadapter.New(r)
```

The Echo adapter returns an error for a route that your Echo instance already has with the same path, and with the same method or for every method (`e.Any`). It checks this itself, so the result does not depend on Echo's `AllowOverwritingRoute` setting, which `echo.New` turns on from v5.4.

On every router, two paths that differ only in the names of their parameters, such as `/users/{id}` and `/users/{name}`, are the same route.

The Gin and chi adapters also take a group. Behemoth's routes then sit behind the group's prefix and its middleware:

```go
auth := ginEngine.Group("", logRequests)
// HTTP: ginadapter.New(auth)
```

## Path parameters in a plugin

A plugin writes a path parameter as `{name}` and reads it with `rctx.Param("name")`, whatever the router:

```go
func (p *Plugin) Routes() []httpapi.Route {
	return []httpapi.Route{{
		Method: http.MethodGet,
		Path:   "/users/{id}",
		Handler: func(rctx *httpapi.RequestContext) error {
			return rctx.Response.JSON(http.StatusOK, map[string]string{"id": rctx.Param("id")})
		},
	}}
}
```

Each adapter translates the syntax for its router. `rctx.Param` returns the value decoded, so don't decode it again: the client's `ada%40example.com` is `ada@example.com`, and `%2540` is the text `%40`.

On chi, a value can stay as it was sent when `middleware.URLFormat` runs in a subrouter and removes an extension from the path. This happens when the client escaped a character that needs no escape, such as `%2C` for a comma.

The routers answer some requests differently, and a plugin that has to work on all of them can't rely on those answers. For a plugin with the route `GET /users/{id}`, they are:

| Request | `net/http` | Gin | Echo | chi | Fiber |
| --- | --- | --- | --- | --- | --- |
| `GET /users/a%2Fb` | `a/b` | 404 | `a/b` | `a/b` | `a/b` |
| `GET /users/42/` | 404 | 301 to `/users/42` | `42/` | 404 | `42` |
| `GET /users/42/keys` | 404 | 404 | `42/keys` | 404 | 404 |
| `GET /USERS/42` | 404 | 404 | 404 | 404 | `42` |
| `HEAD /users/42` | 200 | 404 | 405 | 405 | 200 |
| `POST /users/42` | 405 | 404 | 405 | 405 | 405 |
| `GET /users/me`, with a route of its own mounted after `/users/{id}` | the route `/users/me` | the route `/users/me` | the route `/users/me` | the route `/users/me` | the route `/users/{id}` |

A value in the table is what `rctx.Param("id")` returns. Every router has its default settings. To avoid the differences:

- Put a value that can hold a slash in the query or the body.
- Check the parameter's form in the handler, and refuse a value with a slash.
- Return a route with a fixed path before a route whose parameter matches the same path.
