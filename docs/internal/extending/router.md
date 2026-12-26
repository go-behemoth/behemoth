# Add a router adapter

A router adapter mounts Behemoth's routes on an application's router. It implements `httpapi.FrameworkDriver`, which has one method, `Mount`. [`adapters.md`](../http/adapters.md) explains how the existing adapters work and why they differ.

Read `plugins/adapters/chi` first if the framework is built on `net/http`. Read `plugins/adapters/gin` if the framework writes a path parameter as `:id`, and `plugins/adapters/fiber` if it doesn't use `net/http`.

## Implement `Mount`

`Mount` gets routes with their full path, such as `/api/auth/users/{id}`. For each route, the adapter registers a handler that does these steps:

1. Build an `httpapi.RequestContext` with the request, its context, the path parameters, a new response recorder, and an empty `Values`.
2. Call the route's handler.
3. Answer 500 if the handler returned an error. The router's pipeline has already turned the errors of a flow into responses, so an error here means that something else failed.
4. Otherwise, write the recorded response with `Flush`.

This is the core of an adapter for a framework on `net/http`. `router` stands for the framework's package:

```go
func (d *Driver) handle(rt httpapi.Route) (err error) {
	if rt.Method == "" {
		return fmt.Errorf("router: cannot mount %s: route has no method", rt.Path)
	}
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("router: cannot mount %s %s: %v", rt.Method, rt.Path, r)
		}
	}()
	d.router.Handle(rt.Method, rt.Path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rctx := &httpapi.RequestContext{
			Ctx: r.Context(), Request: r, Response: httpapi.NewResponseRecorder(),
			Values: behemoth.M{}, Params: router.Params(r),
		}
		if err := rt.Handler(rctx); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		rctx.Response.Flush(w)
	}))
	return nil
}
```

An adapter also follows these rules:

- Translate the path when the framework's syntax differs from `{id}`.
- Return an error for a route that the framework refuses, and never panic.
- Refuse a route that the application has already registered. Find out what the framework does with a duplicate. If it replaces or hides one of the two without an error, compare each route with the registered ones first. [Routes that the application registered too](../http/adapters.md#routes-that-the-application-registered-too) lists what each framework does.
- Decode each path parameter once. Some frameworks return the escaped value for some requests. `internal/pathparam` has the shared helpers, and [Path parameters are decoded once](../http/adapters.md#path-parameters-are-decoded-once) explains the cases.
- Copy every string that the framework reuses after the request, as the Fiber adapter does.
- Register only the routes. The application owns its global middleware, its 404 handler, and its server settings.

## Test the adapter

`routertest.Run` in `internal/routertest` checks what Behemoth promises on every router. Call it from a `contract_test.go` in the adapter's folder, as `plugins/adapters/chi/contract_test.go` does. It takes two arguments:

- a function that returns a new `App`: the adapter, a function that registers a route as an application does, and a function that sends a request
- the `Answers` of the framework itself, such as the status for a trailing slash

Copy `FuzzParameterValues` too. It sends generated parameter values through the adapter.

Add a test for each behavior of the framework that the adapter relies on. An update of the framework then fails that test instead of an application.

## Register the adapter

These steps add the router to the scenario tests and the docs:

1. Follow [Add a Go module](overview.md#add-a-go-module).
2. Add the router to `routers()` in `tests/lab/routers.go`.
3. Add its name to the `router` line in `.github/workflows/scenarios.yml`. No test notices a router that is missing there.
4. Add it to the tables in [`adapters.md`](../http/adapters.md) and `docs/api/routers.md`, and to the README.
