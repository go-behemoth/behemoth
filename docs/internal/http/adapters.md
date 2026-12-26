# Router adapters

This page explains how an adapter mounts Behemoth's routes on the application's framework, how it finds a route that the application registered too, and what is special about net/http and fiber. [`request_routing.md`](request_routing.md) explains how the route table is built. `internal/routertest` holds the contract tests that every adapter runs. [`../extending/router.md`](../extending/router.md) has the steps for a new adapter.

## `FrameworkDriver`

```go
type FrameworkDriver interface {
	Mount(routes ...Route) error
}
```

`FrameworkDriver` is the only connection between Behemoth and an HTTP framework. For every route, each adapter:

1. Translates the path syntax if needed (`{id}` -> `:id` for gin, echo, and fiber).
2. Registers a native handler on the application's instance that builds a `RequestContext` from the native request (`Ctx`, `Request`, `Params`, a fresh `ResponseRecorder`, empty `Values`), calls the route's handler, and then flushes the recorder to the native writer, or writes `500` if the handler returned an error.
3. Returns an error, never panics, when the framework rejects the route ([Routes that the application registered too](#routes-that-the-application-registered-too)).

| | gin | echo | chi | `net/http` | fiber |
|---|---|---|---|---|---|
| Package | `plugins/adapters/gin` | `plugins/adapters/echo` | `plugins/adapters/chi` | `plugins/adapters/nethttp` | `plugins/adapters/fiber` |
| Module | its own | its own | its own | the root module | its own |
| Constructor | `New(gin.IRoutes)`: engine or `*RouterGroup` | `New(*echo.Echo)` | `New(chi.Router)`: mux, `Group`, or `Route` | `New(*http.ServeMux)` | `New(*fiber.App)` |
| Path params | `{id}` -> `:id` | `{id}` -> `:id` | unchanged | unchanged | `{id}` -> `:id` |
| Params from | `c.Params` | `c.PathValues()` | `chi.RouteContext(r.Context()).URLParams` | `r.PathValue(name)` | `c.Params(name)` for each of `c.Route().Params` |
| `*http.Request` | the framework's | the framework's | the framework's | the mux's | built by the driver |

Passing a group (gin `RouterGroup`, chi `Group`/`Route`) puts Behemoth's routes behind that group's prefix and the group's own middleware, so a developer can wrap Behemoth's routes in application middleware without Behemoth installing anything. Two routers have no group to pass, and reach the same result in another way:

- `http.ServeMux`: give Behemoth a mux of its own and register it, wrapped, on the application's: `mux.Handle("/api/auth/", logRequests(authMux))`. Behemoth's patterns carry the full path, so the inner mux needs no `http.StripPrefix`.
- fiber: register the middleware on the path before `Boot`: `app.Use("/api/auth", mw)`. Fiber runs handlers in the order they were registered, so one registered after `Boot` does not run for Behemoth's routes.

### The `net/http` driver

`plugins/adapters/nethttp` registers each route as the pattern `METHOD /path` on a `*http.ServeMux`, the method-and-wildcard syntax the mux has had since Go 1.22. It differs from the other adapters in these ways:

- Parameter names are read at mount. A request gives a parameter's value by name (`r.PathValue("id")`) and has no list of them. The driver takes the names out of the route's path once, in `paramNames`, and the handler looks each one up.
- A trailing slash gets `{$}`. The mux treats a pattern ending in `/` as a prefix: `GET /` matches every `GET` request no other pattern claims. A Behemoth route is one path on every other framework, so `toMuxPattern` turns `/` into `/{$}`, which matches that path only. `Router.Mount` joins paths with `path.Join`, which removes a trailing slash, so this concerns a route at `/` and absolute routes.
- A route without a method is refused. A mux pattern without a method matches every method. gin, chi, and fiber reject an empty method on their own; here the driver returns the error. The echo driver does too: echo accepts such a route, which then answers nothing.
- The application's patterns without a method are checked. The mux accepts one next to a Behemoth route on the same path and splits the methods between them without a message. The driver looks for it before registering each route. See [A pattern without a method is a conflict on `http.ServeMux`](#a-pattern-without-a-method-is-a-conflict-on-httpservemux) under Level 2.

The mux sends a `HEAD` request to a `GET` pattern. The route's handler runs and the server drops the body. Metrics and rate limits count the request under the `GET` route. Fiber does the same by registering a `HEAD` route for each `GET` route when it starts, unless `Config.DisableHeadAutoRegister` is set.

### The `net/http` driver is part of the root module

**Context:** Each framework adapter is a module of its own, so that an application downloads gin only if it uses gin. The driver for `http.ServeMux` imports the standard library and Behemoth, nothing else.

**Options considered:**

- A module of its own, like the others. Every adapter is then installed the same way. It costs a `go.mod` with a `replace` to maintain and a second `go get` for the application, to isolate a dependency that does not exist.
- A package of the root module. An application that uses the standard library's router adds no module, and the root `go.mod` does not change. `go test ./...` at the root runs its tests, which the other adapters' tests need a step of their own for.

**Decision:** a package of the root module, at `plugins/adapters/nethttp` next to the other adapters.

**Revisit if:** the driver needs a dependency outside the standard library.

### The fiber driver

`plugins/adapters/fiber` targets fiber v3. Fiber is built on fasthttp and not on `net/http`, so the driver does more than the others: it builds the request, picks the context and writes the response itself.

**The request.** `RequestContext.Request` is a `*http.Request`, and fiber has none, so `newRequest` builds one for every request: method, URL, protocol, headers, body, `Host`, `RemoteAddr`, `RequestURI`, and `TLS`. It follows what a `net/http` server does where the two differ: the `Host` header is in `Request.Host` only, and a header sent twice (`X-Forwarded-For` through two proxies) keeps both values in order. `RemoteAddr` is the peer's address, so `RouterConfig.TrustedProxies` works as on the other frameworks; fiber's own `TrustProxy` setting is not read. A request URI that `net/url` refuses, such as one with a broken percent escape, gets a `400`: fiber routes it, but no `*http.Request` can describe it.

**The context.** `RequestContext.Ctx` and the request's context are `c.Context()`: what the application's middleware set with `c.SetContext` (a tracing middleware's span, a deadline), or `context.Background()`. Fiber has no context that ends when the client disconnects, so on fiber a request's work is not cancelled when the client goes away. The `fiber.Ctx` itself also implements `context.Context` but is pooled and reused, so the driver never hands it out.

**The response.** `ResponseRecorder` exposes its body only through `Flush(http.ResponseWriter)`. The driver passes it a `responseWriter` that puts the headers, the status and the body on fiber's response. Headers are added with fasthttp's `Add`, which keeps several `Set-Cookie` lines apart.

**Path parameters.** Fiber hands out a parameter as it was sent (`a%20b`) unless `Config.UnescapePath` is set; the `net/http` routers hand out the decoded value (`a b`). The driver decodes when the app does not. See [Path parameters are decoded once](#path-parameters-are-decoded-once) for chi and echo.

### Path parameters are decoded once

A client encodes the text `%40` as `%2540`. Decoding that twice gives `@`, so each adapter decodes a value exactly once.

gin and `http.ServeMux` hand out decoded values, and the fiber driver knows from the app's configuration whether fiber did. chi and echo don't tell their drivers. Both match `URL.RawPath` when it is set and `URL.Path` otherwise, and Go sets `RawPath` only when the client escaped something that Go would not have, such as `%40`. Even when it is set, a setting or a middleware can make them read the decoded path, and echo can decode the values itself:

| Router | Reads the decoded path | Decodes the value itself |
|---|---|---|
| echo | with `RouterConfig.UseEscapedPathForMatching` | with `RouterConfig.UnescapePathParamValues` |
| chi | after `StripSlashes` or `URLFormat` shortened the path | never |

So a set `RawPath` doesn't prove that the values still need decoding. `internal/pathparam` puts them into the route's pattern and compares the result with `RawPath`. If the two are equal, the values are as the client sent them, and it decodes them. Otherwise it leaves them alone.

The chi driver can be on a subrouter, whose prefix isn't in the pattern. It therefore compares only the last segments of `RawPath`, as many as the pattern has. It also tries the last segments of `path.Clean(RawPath)`, because `CleanPath` and `StripSlashes` can shorten the undecoded path.

Known gap: `URLFormat` in a subrouter removes the extension from the undecoded path. What is left matches neither form, so the value stays as it was sent. `TestParameterStaysAsSentUnderURLFormatInASubrouter` records this.

### The fiber driver builds its own request and copies every string

**Context:** Fiber reuses a request's memory for the next request on the connection, and the strings it hands out point into that memory (fiber's docs: "returned value is only valid within the handler"). Behemoth holds on to what it reads for longer. `Mailer.SendAsync` keeps the request's context for a send that runs after the response, and that context carries the `RequestContext` and the request ID read from the `X-Request-ID` header. The same ID is an attribute of the request's span, which a tracer exports later. A hook handler of the application may keep the `RequestContext` it was given. A string that changes after the handler returned would corrupt these silently.

**Options considered:**

- Fiber's `adaptor` package (`adaptor.ConvertRequest`, or `adaptor.HTTPHandler` around a `net/http` handler). The least code. Its request shares fiber's memory: with it, the test `TestRequestStaysValidAfterTheHandler` saw the first request's path, query, user agent and `X-Forwarded-For` turn into the second request's. `HTTPHandler` also gives the handler no `fiber.Ctx`, so no path parameters and no `c.Context()`.
- Require `fiber.Config{Immutable: true}`, and refuse to mount without it. The setting makes fiber's own getters return copies, at a cost on every route of the application. The adaptor's conversion does not honour it, so the driver would still build the request itself, from those getters.
- Build the request in the driver and copy each string. More code in the adapter, and one allocation per header on Behemoth's routes only.

**Decision:** build and copy. The body is the exception: it is read while the handler runs, as with `net/http`, so a reader over fiber's buffer is enough.

**Revisit if:** fiber's adaptor gains a conversion that copies.

### The fiber driver takes the app, not a router

**Context:** The gin and chi drivers take an interface that an engine and a group both satisfy. Fiber's equivalent is `fiber.Router`. The driver has to list the existing routes, because fiber does not reject a duplicate (Level 2), and only `*fiber.App` can list them (`GetRoutes`). A `fiber.Router` exposes neither the routes nor its prefix.

**Options considered:**

- `New(fiber.Router)`, without a conflict check. A Behemoth route that repeats one of the application's would then never run, and nothing would say so.
- `New(fiber.Router)`, checking only when the router is the app. The behaviour would depend on which type the application passed.
- `New(*fiber.App)`. The check always runs. Mounting behind a group is not possible; `app.Use(prefix, mw)` covers the middleware a group would add, and `RouterConfig.BasePath` covers the prefix.

**Decision:** `New(*fiber.App)`.

**Revisit if:** fiber lets a `Router` list its routes or report its prefix.

## Routes that the application registered too

Behemoth's routes share the framework instance with the application's, so a Behemoth route can collide with one the developer registered. Each framework reacts differently; each adapter turns the reaction into an error from `FrameworkDriver.Mount`, which fails `Boot`:

| Framework | Native reaction to a duplicate | Adapter |
|---|---|---|
| gin | panics at registration | recovers the panic into an error |
| echo v5 | silently replaces the existing handler from v5.4, where `echo.New` turns `AllowOverwritingRoute` on; before, `AddRoute` returned an error. Next to a route for every method (`Echo.Any`), the route that names the method silently takes its requests | compares each route with `Router().Routes()` first, and rejects a match on path and method, or on path and `echo.RouteAny` |
| chi | silently replaces the existing handler | walks the existing routes first (`chi.Walk`, which lists a route registered for all methods once per method) and rejects a match on method and pattern; also recovers chi's panics for invalid patterns |
| `http.ServeMux` | panics at registration, for a pattern it cannot parse and for one that conflicts with a registered pattern. A pattern without a method is silently accepted next to a route with one, and loses that method to it | recovers the panic into an error; before registering, asks the mux which pattern would answer the route (`ServeMux.Handler`) and rejects an application pattern without a method, unless it is a subtree |
| fiber | silently keeps both, and the route registered first answers, so Behemoth's would never run | lists the existing routes first (`App.GetRoutes(true)`, which leaves out `Use` middleware) and rejects a match on method and path; also recovers fiber's panics for invalid routes |

The echo, chi, and fiber pre-checks compare patterns as text with the names of the parameters left out, because to all three `/users/{id}` and `/users/{user_id}` are one route. What stands next to a name stays in the comparison: chi keeps `{id:[0-9]+}` apart from `{id}`, and fiber `:id<int>` from `:id`. Two plugins whose routes differ only in a parameter's name pass Level 1, and the adapter refuses the second. The fiber check also follows the app's matching rules: it ignores case unless `Config.CaseSensitive` is set and a trailing slash unless `Config.StrictRouting` is set, because fiber would send `/API/Auth/Session/` and `/api/auth/session` to the same route. `http.ServeMux` compares what two patterns match and not how they are spelled, so it needs no such rule, and neither does gin, which panics.

The pre-checks of chi, fiber, and `http.ServeMux` see the routes that exist when `Boot` runs. A route the application registers afterwards is not checked: on chi it replaces Behemoth's route, on fiber Behemoth's route keeps answering and the application's is never reached, and on the mux a pattern without a method gets every method but Behemoth's.

### A pattern without a method is a conflict on `http.ServeMux`

**Context:** A mux pattern may leave the method out, and then it answers every method. To the mux, `/api/auth/session` and Behemoth's `POST /api/auth/session` do not conflict: it gives a request to the most specific pattern, so Behemoth's route takes `POST` and the application's handler keeps the other methods. Nothing reports that the handler lost `POST`. The chi and fiber adapters fail `Boot` in the same situation (a route registered for all methods on the same path). Code written for the mux before Go 1.22 has no other way to register a route than without a method, and much code still does so, which makes this the mux's usual spelling of "the same route".

**Options considered:**

- Leave it to the mux. The precedence is documented behaviour of `ServeMux` and needs no code. A collision passes silently, on this router only.
- Probe before mounting, and reject an application pattern without a method that would answer the route. The mux cannot list its patterns, so this is the only way to look. It refuses a setup the standard library accepts, and it has the limits listed below.
- The same check behind an option (`nethttp.New(mux, nethttp.Strict())`). The default would stay silent, and the people who hit the collision are the ones who do not know to ask for the check.

**Decision:** probe, always. `Boot` failing on a collision is what every other adapter does, and the developer who meant it has a way out: a pattern that names its methods is never rejected by this check.

**Revisit if:** applications turn out to rely on a pattern without a method as the fallback for the methods Behemoth does not use on a path.

The probe is `ServeMuxDriver.methodlessPattern`. `ServeMux.Handler(req)` returns the pattern the mux would give a request to. Before registering a route, the driver asks about a request that route would match: the route's method, and its path with `x` in place of each `{param}`. The answer is the single best match, which is the pattern the route would take its method from. It is judged by how it is written:

| The mux answers | Example, for `POST /api/auth/session` | Verdict |
|---|---|---|
| nothing (`""`) | no pattern, or only patterns for other methods | mount |
| a pattern with a method | `POST /api/auth/{action}` | mount: the mux compares the two itself, and panics if they conflict |
| a pattern without a method that ends in `/` or `...}` | `/`, `/api/`, `/api/auth/{rest...}` | mount: a subtree is the application's catch-all |
| a pattern without a method that ends in `{$}`, when the route's path has no trailing slash | `/api/auth/session/{$}` | mount: that pattern answers another path, and came back because the mux would redirect to it |
| any other pattern without a method | `/api/auth/session`, `/api/auth/{action}`, `/api/{section}/session` | reject |

Behemoth's own patterns always have a method (the driver refuses a route without one), so a route never trips over an earlier route of the same `Mount`.

The probe has limits, and the mux reports none of these cases. `docs/api/routers.md` has them as a warning to the developer:

- Patterns registered after `Boot` are not seen (see [Routes that the application registered too](#routes-that-the-application-registered-too)).
- Patterns with a host (`auth.example.com/api/auth/session`) are not seen, because the made-up request has no host. The mux prefers a pattern with a host, so on that host the application's handler answers every method and Behemoth's route is not reached. `TestPatternWithAHostIsNotSeen` pins this.
- A second mux is not seen. When Behemoth mounts on a mux of its own that the application registers under `/api/auth/` on its main mux, the probe looks at Behemoth's mux. A more specific pattern on the main mux takes its requests before they reach Behemoth's.
- A pattern without a method that reaches the route through a wildcard is rejected too (`/api/auth/{action}`). It is not the same route, but it would lose the method the same way, and the probe does not compare paths segment by segment.

## Invariants

These invariants hold:

- An adapter maps no errors, checks no caller, and composes no middleware. The router does all of it once, so that a request gets the same treatment on every framework. A new adapter needs only the three steps of `FrameworkDriver`.
- A mount that is refused leaves the application's existing route as it was. On chi, the check runs before the registration, because a registration would already have replaced the route.
- `rctx.Param` returns the text that the client meant, on every router. An adapter that decodes a value twice turns `%2540`, the encoding of the text `%40`, into `@`.
