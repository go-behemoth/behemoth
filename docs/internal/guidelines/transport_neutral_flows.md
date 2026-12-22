# Flows and the transports that reach them

This document explains the split between a flow and the code that exposes it over a transport, and what follows for anyone who adds a flow, a handler, a hook handler, a rate-limit rule or a method on a core interface. HTTP is the only transport today. gRPC, WebSockets, or GraphQL may follow where there is a need, and not every flow will get every wrapper.

The guidelines are suggestions for new code and for changes. They do not describe a finished state: *Where the code differs today* lists the places that do not follow them yet.

The code it refers to lives in:

- `plugins/*`: each plugin's flows (`Plugin.SignIn`, `Plugin.RequestLink`, ...) and their handlers
- `core/plugins.go`: `HookContext`
- `httpapi/request.go`: `RequestContext`, `RequestFrom`
- `core/session.go`: `SessionManager`
- `httpapi/session.go`: `RequireSession`
- `core/ratelimit.go`: the hook rate-limit rules, and `RateLimitRule`, which a transport counts its own rules with
- `httpapi/ratelimit.go`: the route rate-limit rules
- `httpapi/router.go`: the pipeline around a handler
- `errs/errors.go`: `DomainError` and its categories

The other guideline documents are [`http_contract.md`](http_contract.md), about what a client of the HTTP routes depends on, and [`service_ready_components.md`](service_ready_components.md), about options, state, and background work in a component that may run in a standalone service.

## Three layers

| Layer | What it does | What it knows | Example |
| --- | --- | --- | --- |
| Wrapper | decodes the input, calls one flow, encodes the result | its transport | `handleSignIn`, a gRPC method |
| Flow | the operation: its rules, its hook points, its writes | a `context.Context`, typed input and result | `Plugin.SignIn` |
| Services | sessions, tokens, storage, mail | a `context.Context` | `SessionManager`, `TokenManager`, `Store`, `Mailer` |

The sign-in route shows the wrapper at its size:

```go
func (p *Plugin) handleSignIn(rctx *httpapi.RequestContext) error {
	var body behemoth.M
	if err := json.NewDecoder(rctx.Request.Body).Decode(&body); err != nil {
		return errs.NewValidationError("SignIn", "request", err)
	}
	var creds EmailAndPasswordCredentials
	if err := creds.FromMap(body); err != nil {
		return err
	}
	result, err := p.SignIn(rctx.Ctx, creds) // the flow
	if err != nil {
		return err
	}
	return httpapi.WriteSignIn(rctx, result, nil)
}
```

A gRPC method for sign-in would be the same three steps with other types.

## The goal

A flow gives the same guarantees however it is reached: its rate limits, its hook points, its audit events, and what a client may learn from its answer.

"The package does not import `net/http`" is a weaker statement. A flow can avoid the import and still leave its protection to the HTTP handler, and then a second wrapper is less safe than the first. `layout_test.go` checks the weaker statement for the packages below `httpapi`: `TestNoServerSideHTTPBelowHTTPAPI` fails when one of them names the server side of `net/http`, such as `http.Request` or `http.ResponseWriter`.

A question to ask for a small decision: if this flow were called from a gRPC method tomorrow, would that method have to copy anything from the HTTP handler to be as safe and as correct? What it would have to copy belongs in the flow.

## Guidelines

### A wrapper decodes, calls one flow and encodes

A second call to the store, a rule, or an `errors.Is` that changes the answer is a sign that part of the operation is in the wrapper. Each further wrapper then has to repeat it, and a caller in code does not get it at all.

### A flow takes a context and typed input, and returns a result and an error

It takes no `*RequestContext` and no `*http.Request`, and it sets no status, cookie, or header. `Plugin.SignIn` returns a `SignInResult` with the raw session token and writes nothing: "the raw session token is in the result and is the caller's to deliver".

A flow is exported and documented as the flow behind its route, so that a job, a CLI or another plugin calls the same code.

### A flow returns typed errors, and a transport maps them

A `DomainError` has a category (`validation`, `unauthorized`, `conflict`, `rate_limited`, ...), a code and a public message. None of them is HTTP's. The router maps the category to a status with one table (`categoryToStatus`), and another transport would have a table of its own. A flow that picks a status has made that choice for HTTP only.

### A check on the input lives with the input

`LinkRequest.FromMap` refuses an email that is not a string, and the flow refuses one that is not an address. A caller in code and every wrapper get both checks. A check that exists only in a handler is skipped by all the others.

### A protection belongs to the operation, not to the path

Password reset limits its request per client address and per email, both on the flow's before point:

```go
{Name: RuleResetRequestAddress, Point: HookResetRequestBefore, KeyFunc: core.KeyByClientIP(), Limit: perAddress},
{Name: RuleResetRequestEmail, Point: HookResetRequestBefore, KeyFunc: core.KeyByValues(hooks.HookValueEmail), Limit: p.opts.Reset.RequestLimit},
```

A hook rule on the flow's before point counts every call of the flow. A route rule counts requests to one path and nothing else. `core.KeyByClientIP` keys on the address the transport put on the caller, so a limit per client address is a hook rule too. Prefer the hook rule for a limit that protects an account, a mailbox, or a resource, and for one per client address. A route rule suits what is about HTTP itself, or a flow with no before point.

### What a client may learn is decided in the flow

A request for a reset link answers the same for an email with an account and one without. That is a property of the operation. When the flow returns `ErrNoAccount` and the handler turns it into a `200`, each wrapper has to know to do the same, and one that returns the flow's error tells a client which emails are registered.

A caller in code can be told more than a client. The flow puts that in its result. These flows return `Sent`, and a `Reason` when it is false:

- `emailpassword.RequestPasswordReset`
- `emailverification.SendVerification` and `RequestChange`
- `magiclink.RequestLink`
- `phonenumber.SendCode` and `RequestPasswordReset`

Their errors do not depend on the account, so a wrapper returns the error and answers every result the same. `TestRequestsHideAccountsDuringAnOutage` checks this by failing each database call of these flows in turn. When you add a flow like these, add it to the test.

### Learn about the caller from the context

A flow, a manager or a rate-limit rule in core does not need the request. It needs a few facts about the caller: the address, the user agent, the session. When a flow needs one of them, the wrapper passes it in the input or publishes it in the operation's `Values`, the way `publishEmail` does with `HookValueEmail`, and the way `SessionMeta.IPAddress` lets a caller name the address.

The transport puts those facts on the context as the caller (`identity.CallerFrom(ctx)`): its principal, its session, and its peer, the address and the user agent. The session manager and the audit event builder read them there. [`../plans/caller.md`](../plans/caller.md) has the design, and [ADR-0004](../decisions/0004-carrying-the-caller-in-the-context.md) the choice of the context. Read the caller, and don't add a place that reads the request below the wrapper.

### A hook handler reads the payload and `Values`

`httpapi.RequestFrom(hctx.Ctx)` is nil when the flow was not reached over HTTP. A handler that wants a captcha token reads it from the payload, where the body's extra fields arrive, and not from a header. A handler that does read the request checks it for nil first.

### A result carries data, and the wrapper decides what to do with it

The magic link flow returns a `RedirectURL` in its result. The HTTP wrapper puts it in the JSON body, and another transport is free to do something else with it. Cookies, `Cache-Control`, and the shape of a body are the wrapper's, or a helper's that wrappers share, such as `WriteSignIn`.

### A new method on a core interface takes a context

`SessionManager.Create`, `Validate`, `Revoke`, and `Touch` take a `context.Context`, and so do the token manager's and the mailer's methods. A new method that takes a `RequestContext` can't be called by a job or by another transport.

### A transport's dependency stays in its own module

The framework adapters are modules of their own, so that an application downloads gin only if it uses gin. A gRPC or WebSocket wrapper would be packaged the same way, and the root `go.mod` would not change.

### Test the flow without HTTP

A flow's guarantees are tested by calling the flow: the limit that refuses the eleventh attempt, the audit event, the answer for an unknown email. The route's test covers what is on the wire: the status, the body, the headers. A guarantee that can only be tested through the route lives in the wrapper.

## Where the code differs today

Not models to copy. Each has an entry in `docs/ongoing.md` under the quoted title, unless noted:

- The stages around a handler are built in `httpapi.Router.Build`, so a second transport builds its own. A plugin's handlers are in the plugin's package, which imports `net/http` and `httpapi`, so the import rule covers the packages below `httpapi` and not a plugin's flows. "The request pipeline lives in the HTTP router, and a plugin's handlers share its package".

## Design decisions

### Thin wrappers per transport, without a shared transport interface

**Context:** Flows should be reachable over more than HTTP, without every transport repeating a flow's rules.

**Options considered:**

- *One handler type for every transport.* `RequestContext` would be widened until a gRPC call and a WebSocket message fit it, and a plugin would write each handler once. Unary calls, streams, cookies, and metadata differ too much: the shared type would carry fields that mean nothing on most transports, and code that reads them would depend on the transport after all.
- *A wrapper per transport over complete flows.* Each transport keeps its own types, and a wrapper is a few lines. It works only when the flow holds everything that matters, which is what the guidelines above ask for.

**Decision:** wrappers per transport. The effort goes into making a flow complete, not into an abstraction over transports.

**Revisit if:** two transports turn out to share most of their wrapper code for most flows. Generating the wrappers from a description of each operation would then be worth a look.

### Equal guarantees are the goal, and the import rule is a check

**Context:** "HTTP-agnostic" needs a meaning that a reviewer can apply to a small change.

**Options considered:**

- *No `net/http` import below the wrappers.* A tool can check it. It says nothing about a rate limit that is declared on a path, or an answer that the handler softens: both pass the check and both are missing on a second transport.
- *The same guarantees however a flow is reached.* It covers those cases. A tool can't check it, so it needs tests that call the flow without HTTP.

**Decision:** the second is the goal. The import rule is a check: `TestNoServerSideHTTPBelowHTTPAPI` applies it to the packages below `httpapi`, since part 2 of [`../plans/package_layout.md`](../plans/package_layout.md) gave the HTTP types a package of their own. A plugin's handlers still share the plugin's package, so the check does not reach a plugin's flows.
