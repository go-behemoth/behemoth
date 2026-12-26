# Request routing

This document explains how a request to one of Behemoth's HTTP endpoints reaches a plugin's handler: how plugins declare routes and middlewares, how `Boot` turns them into one route table, how that table is checked for conflicts, and how every handler is wrapped. [`adapters.md`](adapters.md) covers how the table is handed to the application's HTTP framework.

The code lives in:

- `httpapi/router.go`: `Router`, `RouterConfig`, `FrameworkDriver`, the wrapping pipeline
- `httpapi/authenticate.go`: `AuthenticateRequests` and `Router.ApplyAuthentication`, the stage that turns a request's session token into its caller
- `httpapi/token_carrier.go`: `TokenCarrier`, which reads the token from a request (`RouterConfig.Carrier`)
- `httpapi/plugin.go`: `Plugin`, `RouteRulesPlugin`
- `httpapi/request.go`: `Route`, `Middleware`, `RequestContext`, `ResponseRecorder`
- `engine/init.go`: `Boot`, which drives everything below
- `plugins/adapters/{gin,echo,chi,fiber}`: one `FrameworkDriver` per framework, each in its own module
- `plugins/adapters/nethttp`: the `FrameworkDriver` for the standard library's `*http.ServeMux`, a package of the root module

Two guideline documents apply to anyone who adds or changes a route: [`../guidelines/http_contract.md`](../guidelines/http_contract.md) for what a client depends on, and [`../guidelines/transport_neutral_flows.md`](../guidelines/transport_neutral_flows.md) for what belongs in a handler and what belongs in the flow behind it.

## Ownership boundary

The application creates its framework instance (`*gin.Engine`, `*echo.Echo`, `chi.Router`, `*http.ServeMux`, `*fiber.App`), registers its own routes on it, and hands it to `Boot` wrapped in an adapter:

```go
ginEngine := gin.New()
ginEngine.GET("/", ...) // the application's own routes

inst, err := engine.Boot(ctx, app, db, engine.BootConfig{
	Crypto: cryptoCfg,
	Router: httpapi.RouterConfig{BasePath: "/api/auth"}, // optional; defaults shown
	HTTP:   ginadapter.New(ginEngine),
})
ginEngine.Run(addr)
```

Behemoth adds its routes to that instance and touches nothing else on it: no `ginEngine.Use()`, no 404 handler, no server settings. `BootConfig.HTTP == nil` builds and conflict-checks the route table without mounting it (workers, CLIs that boot but don't serve), so a routing misconfiguration fails `Boot` the same way in every process.

The adapter is a value in `BootConfig.HTTP` and not a driver that a blank import registers. [ADR-0027](../decisions/0027-serving-http-requests.md) has the reasons.

## Declaration: what plugins provide

### Routes

A plugin serves routes by implementing `httpapi.Plugin`, which adds two methods to `core.Plugin`. A plugin without routes implements `core.Plugin` alone, and `Boot` mounts nothing for it.

```go
type Plugin interface { // httpapi
	core.Plugin               // Meta().MountPath: optional prefix for this plugin's routes
	Routes() []Route
	Middlewares() []Middleware
}

type Route struct {
	Method      string       // "GET", "POST", ...
	Path        string       // relative to BasePath + MountPath, for example "/sign-in/email"
	Handler     HandlerFunc  // func(*RequestContext) error
	Middlewares []Middleware // this route only; Middlewares[0] runs first
}

type Middleware func(next HandlerFunc) HandlerFunc
```

- A route's full path is `path.Join(RouterConfig.BasePath, PluginMeta.MountPath, Route.Path)`. `BasePath` defaults to `/api/auth`; `MountPath` defaults to empty, mounting the plugin flat under `BasePath`. For example, `BasePath "/api/auth"`, `MountPath "/audit"`, `Path "/status"` -> `GET /api/auth/audit/status`.
- Path parameters use `{name}` (`/users/{id}`), read in the handler with `rctx.Param("id")`. Adapters translate to their framework's syntax where it differs (gin, echo, and fiber use `:id`; chi and `http.ServeMux` use `{id}` natively).
- `Route.Middlewares` apply to that route only. `Plugin.Middlewares()` apply to every Behemoth route. See Global middleware below.
- `Boot` calls every plugin's `Init` before it calls `Routes()` or `Middlewares()`, so a plugin may build handlers from state it sets up in `Init` (services, `WithLifecycle`-wrapped flows).
- `Boot` visits plugins in dependency order (`ResolvePluginOrder`) for both `Mount` and middleware collection. Route order within the table has no routing significance (frameworks match by pattern) but it fixes which plugin is reported as the second claimant of a conflict, and it fixes global middleware order.

### Absolute routes

`Router.MountAbsolute(owner, routes...)` registers routes at their exact `Path`, bypassing `BasePath` and `MountPath`, for standards-fixed locations that must not move with the developer's API prefix (for example a JWKS endpoint at `/.well-known/jwks.json`). They are conflict-checked and wrapped like mounted routes. `Boot` mounts the key set route with it when session tokens are on (`httpapi.KeySetRoutes`).

### Handlers and the request context

```go
type HandlerFunc func(ctx *RequestContext) error

type RequestContext struct {
	Ctx      context.Context
	Request  *http.Request     // the original request
	Response *ResponseRecorder // buffered; flushed by the adapter after the handler returns
	Auth     *AuthContext      // set by the router, see Wrapping
	Values   behemoth.M        // per-request scratch space shared by middlewares and the handler
	Params   map[string]string // path parameters, filled in by the adapter
}
```

- One `RequestContext` is built per request, by the adapter, and the same instance flows through every middleware and the handler, so `Values` set by a middleware are visible to the handler.
- Handlers never touch the framework's response writer. They write into `ResponseRecorder` (`JSON`, `Text`, `Status`, `Cookie`, `Redirect`, `SetHeader`); nothing reaches the client until the adapter calls `Flush` after the whole chain returns. A middleware can therefore answer a request itself without knowing the framework.
- Two ways to end a request: write a response and return `nil`, or return an error and let the router map it (see Error Mapping).
- A handler never does both. `ResponseRecorder.JSON` appends to the buffered body, so a handler that writes a body and then returns an error produces the handler's body followed by the error body, under the error's status.

## Route table construction: `Boot`

Two fields of `RouterConfig` are read before the router exists. `Boot` builds `AuthContext.Origins` from `TrustedOrigins` when it builds the `AuthContext`, so that a plugin's `Init` and flows can check redirect URLs against it. See [`../plugins/magiclink.md`](../plugins/magiclink.md#trusted-origins). It also validates `Carrier`. The router builds its token carrier from it and hands it to every handler as `RequestContext.TokenCarrier`, which sign-in and sign-out routes use to hand over and take back the session token. See [`../sessions/token_delivery.md`](../sessions/token_delivery.md).

After the AuthContext is fully built and every plugin's `Init` has run, `Boot`:

1. Creates the router: `httpapi.NewRouter(cfg.Router, ac)`. The `AuthContext` is captured here, once.
2. For each plugin that implements `httpapi.Plugin`, in dependency order: `router.Mount(name, meta.MountPath, p.Routes())`, and appends `p.Middlewares()` to the global middleware list. It then mounts core's own `httpapi.SessionRoutes(ac.CallerSessions)` below the base path. See [`../sessions/caller_sessions.md`](../sessions/caller_sessions.md). When `BootConfig.Services` lists a service, it mounts `httpapi.IntrospectionRoutes(ac.SessionIntrospector)`. See [`../sessions/introspection.md`](../sessions/introspection.md). With session tokens on, it also mounts `httpapi.SessionTokenRoutes(ac.SessionTokens)` below the base path, and `httpapi.KeySetRoutes` at the key set's path with `MountAbsolute`.
3. Builds the client-IP configuration from `RouterConfig.TrustedProxies` / `ClientIPHeader`, and calls `router.ApplyAuthentication(ac.Authenticator, ipCfg)`, then `router.ApplyRateLimiting(rateLimiter, app.RouteRules, ipCfg)`: the route rules `Prepare` collected from the plugins that implement `httpapi.RouteRulesPlugin`. `httpapi.ClientIP` reads every line of the header as one list, and takes the last entry that is no trusted proxy. The client can write everything before that entry, the first line included. It leaves out a port, and returns the direct peer when the entry is no address.
4. If `cfg.HTTP != nil`: `router.Build(cfg.HTTP, globalMiddleware...)`.

Any error aborts `Boot`. Steps 1 to 3 run whether or not a driver is configured.

## Duplicate path detection

Conflicts are checked at two levels: between Behemoth's own routes, inside the router, and against the application's routes, inside each adapter.

### Level 1: within Behemoth (`Router.claim`)

`Router.claim` works as follows:

- The router keeps `routeOwners map[routeKey]string`, `routeKey{method, fullPath}` -> owning plugin name. Every route passing through `Mount` or `MountAbsolute` is claimed under its full path, so two plugins may use the same relative path under different `MountPath`s, and an absolute route conflicts with a mounted route at the same full path.
- A route whose key is already claimed is not added. `Mount` keeps going through the rest of that plugin's routes and returns one `ConfigurationError` listing every conflict in the call:

  ```
  route conflicts detected:
    GET /api/auth/status: claimed by both "sessions" and "emailpassword"
  ```

A conflict is reported as follows:

- The first claimant wins and the second is reported, so with dependency ordering a plugin conflicting with one it depends on is always the one named second.
- Detection is per `Mount` call: `Boot` stops at the first plugin whose `Mount` fails, so conflicts belonging to later plugins surface on the next run.
- Keys are compared literally. `GET /users/{id}` and `GET /users/{user_id}` are different keys to the router even though they match the same requests. Whether the framework then rejects the second depends on the framework ([`adapters.md`](adapters.md#routes-that-the-application-registered-too)).

## Wrapping: the request pipeline

Every route reaches the framework as a single `HandlerFunc` built from layers added at three points: `Mount`, `ApplyRateLimiting`, and `Build`.

### Layer order

From outermost (runs first) to innermost:

```
adapter: build RequestContext (Request, Params, empty Response, Values)
  |
  +- withRequestScope         sets rctx.Auth, assigns the request ID,         (Build)
  |                           puts both the ID and rctx on rctx.Ctx
  +- withTracing              one span per request; rctx.Ctx carries it         (Build)
  +- withMetrics              counts and times the request, by route pattern    (Build)
  +- wrapWithErrorMapping     returned error -> mapped JSON response            (Build)
  +- origin check             OriginCheck.Middleware, cookie deliveries only    (Build)
  +- form content types       RefuseFormContentTypes, cookie deliveries only    (Build)
  +- global middleware[0]                                                      (Build)
  +- ...
  +- global middleware[n]     every plugin's Middlewares(), dependency order    (Build)
  +- route rate limit         most specific matching RouteRateLimitRule, if any (ApplyRateLimiting)
  +- authentication           AuthenticateRequests: the caller on rctx.Ctx      (ApplyAuthentication)
  +- route middleware[0]                                                       (Mount)
  +- ...
  +- route middleware[n]      Route.Middlewares                                (Mount)
  +- handler                  Route.Handler
  |
adapter: Response.Flush(writer), or 500 if the chain returned an error
```

How each step builds it:

- `Mount`: `h = route.Middlewares[0](... route.Middlewares[n](route.Handler))`, iterated in reverse so `Middlewares[0]` ends up outermost and runs first.
- `ApplyAuthentication`: for each route, `h = AuthenticateRequests(authn, carrier, ipCfg)(h)`, with the router's carrier. Every route gets it, and a public one too: the stage reads a service key from the `Authorization` header, or else the session token where `RouterConfig.Carrier` says, has the authenticator build the caller, puts the caller on `rctx.Ctx` in place of any caller already there, and has the carrier remove the cookie of a session that is gone or extend the cookie of a session that rolled. It refuses nothing. `RequireSession`, a route middleware, refuses a request whose caller is not signed in. It is applied before `ApplyRateLimiting`, so a rate-limited request is refused before it costs a session lookup. See [`../sessions/token_delivery.md`](../sessions/token_delivery.md).
- `ApplyRateLimiting`: for each route, `BestRouteMatch` picks the single most specific `RouteRateLimitRule` for its method and match path (below). No match, or a `Disabled` best match, leaves the route untouched; otherwise `h = rateLimitWrap(h, rule, ...)`, which resolves the client's address, computes the rule's key from the request, and calls `RateLimiter.CheckRule` with the rule's name. It returns the error instead of calling `h` when the limit is exceeded. Resolved once at boot, not per request.

  Rule paths are relative to `BasePath`. Core and plugins declare rules without knowing the developer's `BasePath` (core's sign-in rule is `POST /sign-in/email`), so the router records, for every route, the path rules are matched against:

  | Route kind | Match path | Example (`BasePath "/api/auth"`) |
  |---|---|---|
  | mounted (`Mount`) | `MountPath + Route.Path`, that is, the full path minus `BasePath` | `/api/auth/audit/status` -> `/audit/status` |
  | absolute (`MountAbsolute`) | the full path, since it lives outside `BasePath` | `/.well-known/jwks.json` -> `/.well-known/jwks.json` |

  A rule written with the full path of a mounted route (`/api/auth/audit/status`) never matches. Changing `BasePath` never requires touching a rule.

- `Build`: `h = global[0](... global[n](h))`, then `h = withRequestScope(withTracing(withMetrics(wrapWithErrorMapping(h))))`. `withTracing` and `withMetrics` each return `h` itself when no tracer or metrics sink is configured. `Build` works on a copy of the table, so the router's own routes stay unwrapped by this step.

### Why this order

The layers are ordered for these reasons:

- Request scope outermost: `withRequestScope` sets `rctx.Auth` and `rctx.TokenCarrier` before anything else runs, so every middleware (global or per-route) and the handler can rely on them. The router captured the `AuthContext` in `NewRouter` and built the carrier there; adapters build the `RequestContext` without ever knowing about either. It also puts the `RequestContext` on `rctx.Ctx` (`httpapi.ContextWithRequest`), so code that only receives a `context.Context` still knows which request it serves: a hook handler reads it back with `httpapi.RequestFrom(hctx.Ctx)`. Only the request travels through the context, because it belongs to one request; everything else is passed explicitly. A `context.Context` without one (CLI, background job) is a call made outside any request.
- Request ID with the scope: `withRequestScope` also assigns the request ID: the one already on the context, else a usable value of the `RouterConfig.RequestIDHeader` request header (default `X-Request-ID`), else a generated one. It stores the ID on `rctx.Ctx` (`telemetry.ContextWithRequestID`) and sets it on the response header. Doing this in the outermost wrapper means every log line written for the request carries the ID, and an error response has the header too. See `docs/internal/telemetry/foundations.md`.
- Tracing inside the request scope: `withTracing` needs the request ID for the span, and replaces `rctx.Ctx` with the span's context so middleware and the handler nest under it. See `docs/internal/telemetry/tracing.md`.
- Metrics outside error mapping: `withMetrics` reads the status after the mapper has run, so `behemoth.http.requests` reports what the client received. See `docs/internal/telemetry/metrics.md`.
- Error mapping inside that, outside everything that can fail: an error from a global middleware, the rate limiter, a route middleware or the handler all become a response through the same mapper. Before this order, only handler errors were mapped; a rate-limit rejection reached the adapter as a raw error.
- The origin check first among the global middleware: `Boot` passes `OriginCheck.Middleware` to `Build` ahead of the plugins' middleware when the session token travels in a cookie. `RefuseFormContentTypes` follows it. A cross-site request is refused before any plugin code or rate limit sees it. See [`origin_check.md`](origin_check.md).
- Global middleware outside route-specific layers: cross-cutting concerns (request IDs, security headers) see every request first, including ones the rate limiter is about to reject.
- Route middleware innermost: it is the route's own concern and sees the request last.

Rate limiting runs after the global middleware, so a rate-limited request still pays for every global middleware. Whether to move it to just inside error mapping is open. A rejection would then be cheaper, and global middleware, such as a request logger, would no longer see rejected requests.

### Error mapping

`wrapWithErrorMapping` is the only place a returned error becomes a response, and the place it is logged:

- `RouterConfig.ErrorMapper.Map(err)` returns `(status, body)`. The default, `httpapi.DefaultErrorMapper`, maps a `*DomainError` through its category (`categoryToStatus`) to a status and `{"error": PublicMessage, "code": Code}`. Anything else (a plain error, or a `DomainError` whose category has no status, such as configuration or internal errors) becomes `500 {"error": "internal server error"}`, so raw error text never reaches a client.
- A `*DomainError` with `RetryAfter > 0` (a rate limit, a busy password hasher) also sets the `Retry-After` header, in whole seconds, rounded up.
- The mapped body is written with `rctx.Response.JSON`, and the wrapper returns `nil`.
- The error is logged here, once: at Warn for an error of category `unavailable` (a `503`, such as a busy password hasher), at Error for any other 5xx, and at Debug otherwise, with the route's method and pattern, the status and the fields of `telemetry.ErrorFields`. Components below the router return their errors without logging them. See `docs/internal/telemetry/logging.md`.

Because the mapper always handles the error, a route reaching an adapter never returns a mapped error. An error returned to the adapter therefore means the response itself could not be built (for example, JSON marshalling failed), and every adapter answers it with a bare `500` instead of flushing. Adapters take no error mapper of their own.

## Global middleware

### What exists: middleware across Behemoth's routes

`Plugin.Middlewares()` is Behemoth-wide: every plugin's list is composed, in dependency order, around every Behemoth route (mounted and absolute). It is applied by the router during `Build`, never with the framework's `Use()`. Cross-cutting concerns that apply to every auth endpoint (request IDs, security headers) belong here; without it every plugin would repeat them per route. Core's origin check uses the same mechanism: `Boot` puts it first in the list (see [`origin_check.md`](origin_check.md)).

Known gaps:

- Ordering between plugins is implicit. Global middleware runs in plugin dependency order, a by-product of plugin resolution. Hooks already have explicit ordering (`HookPriority`, `HookOptions.Before/After`); middleware should get the same model, so "the request logger runs before the audit logger" is declared. Core's origin check does not depend on this: `Boot` places it ahead of every plugin's middleware.
- Scope is all-or-nothing. A plugin wanting middleware on its own routes only already has `Route.Middlewares`. For anything in between, a declared path pattern could reuse the matcher route rate-limit rules already use (`MatchesMethod` / `MatchesPath` / `BestRouteMatch`). Deferred: no plugin needs it yet.

### What does not exist: plugins intercepting every request to the server

A plugin can't intercept the requests of the application's own routes. Behemoth doesn't own the server, so it installs no middleware on the application's instance. [ADR-0027](../decisions/0027-serving-http-requests.md) has the reasons.

### Future: exported middleware the developer opts into

What developers need when they ask to intercept every request is, for example, to *make the current user available in my own handlers* or *protect my `/dashboard` routes*. For that, plugins export `httpapi.Middleware` values, and the developer applies them where they choose:

```go
// a plugin exports httpapi.Middleware; the adapter bridges it to the framework
engine.Use(ginadapter.Middleware(ac, sessions.LoadSession))              // whole app: the developer's call
admin := engine.Group("/admin", ginadapter.Middleware(ac, sessions.RequireAuth))

func handler(c *gin.Context) {
	user, ok := ginadapter.CurrentUser(c) // values set by the middleware, through typed accessors
}
```

Implementation outline:

1. A bridge per adapter: `Middleware(ac *core.AuthContext, mw httpapi.Middleware)` returning the framework's native middleware (`gin.HandlerFunc`, `echo.MiddlewareFunc`, `func(http.Handler) http.Handler` for chi). It builds a `RequestContext` with `Auth` set, runs `mw` with a `next` that continues the native chain, and stores the `RequestContext` on the native context (`c.Set`, `c.Set`, `context.WithValue`). If `mw` returns without calling `next`, the bridge flushes the middleware's `Response` and aborts the native chain; if it returns an error, the bridge maps it with the same `ErrorMapper` the router uses, so an application route rejected by a Behemoth middleware answers like a Behemoth route would.
2. Typed accessors per adapter: `CurrentUser(c)`, `Session(c)`, ... read what the middleware stored, so application handlers never handle `RequestContext` or untyped `Values`.
3. A `net/http` form in core: `func(http.Handler) http.Handler` built on the same bridge logic, covering chi and the standard library's `ServeMux` without a framework-specific adapter; framework adapters can wrap it where their native type differs. `plugins/adapters/nethttp`, which is already in the root module, is the place for it.
4. Shared `RequestContext` with Behemoth's own routes is not required. The bridge serves application routes; Behemoth's routes keep building their context in the adapter's route handler. Anything both need (session lookup) lives in the plugin's service, called from both.

## Invariants

These invariants hold:

- Behemoth never owns the HTTP server. It adds its routes to the application's instance and changes nothing else on it. Otherwise a plugin could change how the application's own routes behave.
- A plugin's global middleware never runs on the application's own routes. `engine.Use()` would run it there, so the router composes it around Behemoth's routes. Plugins provide exported middleware, and only the developer decides where it runs.
- A handler writes a body or returns an error, never both. A client would otherwise get the handler's body followed by the error body, under the error's status.
