# 0027. Keep HTTP a thin layer over flows, on a server the application owns

- **Status:** Proposed
- **Date:** 2026-12-26. Each decision was made earlier, when its component was built.
- **Affects:** `httpapi`, `engine`, `plugins/adapters`, the routes of every plugin

## Context and problem

Behemoth's routes run on the application's own server, in one of several frameworks. The same flows can also be called from code or from another transport. Browsers send the session cookie with requests that other pages cause, so routes also need protection from cross-site requests.

This record holds the decisions about what a client may depend on, what belongs in a flow and what in its HTTP wrapper, how the routes reach the application's framework, and how a cross-site request is refused. [`request_routing.md`](../http/request_routing.md) and [`origin_check.md`](../http/origin_check.md) describe the result.

## Decision drivers

In priority order:

1. A flow gives the same guarantees however it is reached.
2. A client keeps working when a message or a component behind the route changes.
3. Behemoth changes nothing on the application's server that the developer didn't write.
4. A browser is protected without work in the client.

## Decisions

### The error code is the contract, the message is not

**Context:** A client has to tell rejections apart: a wrong password, an email that is taken, a session that expired, a rate limit. It needs something that stays the same while the wording improves.

**Options considered:**

- *The status alone.* Nothing to maintain. A `401` is a wrong password, an expired session and a used link, which a client treats differently.
- *The message.* It is already there. Rewording it breaks clients, and it can't be translated without breaking them.
- *A code next to the message.* One more constant per rejection, exported so that the tests and the API docs name it.

**Decision:** Chosen - a code next to the message. A rejection a client can cause is a `DomainError` with an exported code, and handlers do not write error bodies themselves.

**Revisit if:** clients need more than a code to act on a rejection, such as the field a validation error is about. The error body would then gain a key, which [`http_contract.md`](../guidelines/http_contract.md) allows.

### Equal guarantees are the goal, and the import rule is a check

**Context:** A flow should work the same over HTTP, over another transport, and from code. "HTTP-agnostic" needs a meaning that a reviewer can apply to a small change.

**Options considered:**

- *No `net/http` import below the wrappers.* A tool can check it. It says nothing about a rate limit that is declared on a path, or an answer that the handler softens: both pass the check and both are missing on a second transport.
- *The same guarantees however a flow is reached.* It covers those cases. A tool can't check it, so it needs tests that call the flow without HTTP.

**Decision:** Chosen - the same guarantees however a flow is reached. The import rule is only a check for it: `TestNoServerSideHTTPBelowHTTPAPI` applies it to the packages below `httpapi`, since part 2 of [`../plans/package_layout.md`](../plans/package_layout.md) gave the HTTP types a package of their own. A plugin's handlers still share the plugin's package, so the check does not reach a plugin's flows.

### Thin wrappers per transport, without a shared transport interface

**Context:** Flows should be reachable over more than HTTP, without every transport repeating a flow's rules.

**Options considered:**

- *One handler type for every transport.* `RequestContext` would be widened until a gRPC call and a WebSocket message fit it, and a plugin would write each handler once. Unary calls, streams, cookies, and metadata differ too much: the shared type would carry fields that mean nothing on most transports, and code that reads them would depend on the transport after all.
- *A wrapper per transport over complete flows.* Each transport keeps its own types, and a wrapper is a few lines. It works only when the flow holds everything that matters, which is what [`transport_neutral_flows.md`](../guidelines/transport_neutral_flows.md) asks for.

**Decision:** Chosen - wrappers per transport. The effort goes into making a flow complete, not into an abstraction over transports.

**Revisit if:** two transports turn out to share most of their wrapper code for most flows. Generating the wrappers from a description of each operation would then be worth a look.

### The application passes its framework to `Boot` in an adapter

**Context:** Behemoth mounts its routes on the application's Gin, Echo, chi, Fiber, or net/http router. `database/sql` finds its drivers through a blank import and a global registry, and the adapters could have worked the same way.

**Options considered:**

- *A blank import and a global registry.* A `database/sql` driver is a stateless factory. A framework adapter needs the application's own instance, which an `init` function can't reach. The registry would need either an engine of the adapter's own, handed back as `any`, or a pair of a name and an `any`. Neither is typed, and the registry is state shared by every application in the process, parallel tests included.
- *An adapter value in `BootConfig.HTTP`.* It is one line as well, and the compiler checks it.

**Decision:** Chosen - an adapter value in `BootConfig.HTTP`, such as `ginadapter.New(engine)`. Behemoth never owns the server. It adds its routes to the instance and changes nothing else on it.

### A plugin's middleware runs on Behemoth's routes only

**Context:** A plugin can wrap every Behemoth route with middleware. Some plugins would like to see every request of the application.

**Options considered:**

- *Install the middleware on the application's instance.* The application's own routes change without a line of the developer's: a plugin can add latency, refuse requests, read bodies, and see all traffic. In Gin, `engine.Use()` also covers only the routes registered after it, so the result would depend on whether `Boot` ran before or after the application's own registrations. Each framework has its own variant of this.
- *Compose it around Behemoth's routes, and export middleware for the rest.* The developer decides where a plugin's middleware runs on the application's routes, and writes that line.

**Decision:** Chosen - compose it around Behemoth's routes, and export middleware for the rest. The router applies `Plugin.Middlewares()` while it builds the route table, and never calls the framework's `Use()`.

Middleware that a plugin exports for the application's own routes isn't built yet. [`request_routing.md`](../http/request_routing.md#future-exported-middleware-the-developer-opts-into) has the design.

### An origin check, not a token

**Context:** A cookie-authenticated route has to tell a request of the application's own page from one another page caused.

**Options considered:**

- *A CSRF token.* A value the page reads and sends back in a header. It works in a browser that sends no `Origin`. It adds a cookie, a header and a way to fetch the token to the HTTP contract, every client has to carry it, and a sign-in needs a token that is bound to no session.
- *The `Origin` header.* The browser sets it and a script can't change it. It needs nothing from the client, so it changes no client later.

**Decision:** Chosen - the `Origin` header. A token can be added next to it without changing it.

**Revisit if:** applications have to support browsers that send neither `Origin` nor `Sec-Fetch-Site` on a `POST`.

### A request with neither header passes

**Context:** Command-line tools, mobile apps and other servers send no `Origin`. The planned SvelteKit package calls Behemoth from its server with the browser's cookie.

**Options considered:**

- *Refuse a request without `Origin`.* The strictest. Every non-browser client has to set the header, and one that forgets gets a `403` that is hard to explain.
- *Pass when `Sec-Fetch-Site` is absent too.* Current browsers send `Sec-Fetch-Site` with every request to an HTTPS site and a script can't set it, so a request without both headers did not come from one. Go's `http.CrossOriginProtection` decides the same way.
- *A setting that allows a missing `Origin`.* One more switch, and one that turns the protection off for browsers as well.

**Decision:** Chosen - pass when both are absent. A browser too old to send either also predates `SameSite=Lax` as a default, so the application is exposed there with or without this check.

**Revisit if:** a current browser turns out to send a state-changing request with neither header.

### Form types are refused, and JSON is not required

**Context:** A second layer against a forged body should not depend on the `Origin` header. It changes what a client may send, which is part of the HTTP contract.

**Options considered:**

- *Require `application/json` on every route that reads a body.* The strictest, and it forces a preflight for every cross-origin request. It refuses every client that sends no `Content-Type` today.
- *Refuse the three types a form can send.* Those are the only ones that reach Behemoth from another origin without a preflight. A client that sends JSON under one of them is refused, which in practice is `curl -d` without a header.
- *Leave it to the origin check.* Nothing breaks, and there is one layer.

**Decision:** Chosen - refuse the three types a form can send, under the cookie deliveries only. A bearer-only API gains nothing from it, and its `curl -d` callers would break.

**Revisit if:** a route has to accept a form, or a contract file makes each route's content type explicit and the check can move there.

## Consequences

Gains:

- Another transport needs a wrapper of a few lines per flow.
- A client tells rejections apart by a code that stays the same.
- The origin check needs nothing from a client.

Costs and risks:

- Each transport has its own wrappers.
- Nothing but tests can show that a flow keeps its guarantees without HTTP.
- `curl -d` without a content type is refused under the cookie deliveries.
- A browser that sends neither `Origin` nor `Sec-Fetch-Site` is not covered.

## Invariants

- A rule, a limit, or an answer that protects something lives in the flow. In a handler, it would be missing on every other transport.
- A shipped error code keeps its meaning. Clients branch on it.
- Behemoth never installs middleware on the application's instance. It would run on the application's own routes.

## References

- [ADR-0007](0007-layering-the-packages.md): the package layers
- [`http_contract.md`](../guidelines/http_contract.md) and [`transport_neutral_flows.md`](../guidelines/transport_neutral_flows.md)
