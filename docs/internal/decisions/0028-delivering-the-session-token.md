# 0028. Deliver the session token through a carrier in the HTTP layer

- **Status:** Proposed
- **Date:** 2026-12-26. Each decision was made earlier, when its component was built.
- **Affects:** `httpapi`, `auth`, every plugin that signs a user in

## Context and problem

A sign-in ends with a session token that the client has to receive, send back, and lose again when the session ends. Browsers want an `HttpOnly` cookie, and other clients a header or a body. A session can also end or be extended in a request that has nothing to do with the sign-in.

This record holds the decisions about where that code lives, which deliveries exist, and what the session routes answer. [`token_delivery.md`](../sessions/token_delivery.md) and [`caller_sessions.md`](../sessions/caller_sessions.md) describe the result.

## Decision drivers

In priority order:

1. No script reads a token that a cookie keeps from it.
2. A sign-in route of any plugin gives the same answer.
3. The session manager works without HTTP.
4. The client's copy of the token ends and is renewed with the session.

## Decisions

### The token travels with a carrier of its own, not the session manager

**Context:** `SessionManager` had four methods that take HTTP types: `WriteToken`, `ExtractToken`, `ClearToken`, and `ExtendToken`. `SessionConfig` held the delivery and the cookie's attributes next to the session lifetimes. A job or another transport that uses the session manager got an interface tied to HTTP, against the guideline that a method on a core interface takes a context ([`../guidelines/transport_neutral_flows.md`](../guidelines/transport_neutral_flows.md)). The router's origin check had to read the session settings to learn whether a cookie is in use.

**Options considered:**

- *Keep the methods on the session manager.* No change. The interface stays tied to HTTP, and package `auth` keeps importing `net/http` for them.
- *A `TokenCarrier` interface, implemented in `auth`.* An application could replace it. What it does follows from its settings alone, and nothing calls for a second implementation.
- *A `TokenCarrier` struct in the HTTP layer, built from a section of `RouterConfig`.* The settings sit with the router, which also reads them for the origin check. The type moves with the HTTP types when they get a package of their own ([`../plans/package_layout.md`](../plans/package_layout.md)).

**Decision:** Chosen - the struct, `httpapi.TokenCarrier`, built from `RouterConfig.Carrier`. It was put on `AuthContext.TokenCarrier` at first; when the HTTP types left `core`, the router took it over and hands it to every handler as `RequestContext.TokenCarrier`. The delivery and the cookie's settings moved from `SessionConfig` to `TokenCarrierConfig`. The methods take the session's expiry instead of a `*models.Session`, which was all they read of it. `SessionManager` has no method that takes an HTTP type.

**Revisit if:** an application needs to carry the token in a way the four deliveries and the cookie's settings can't express, such as another header name. An interface would then be the place to extend.

### `TransportHeader` delivers the token in a response header

**Context:** With the header transport, `WriteToken` put the token in `rctx.Values["token"]` and nothing read it. A client signed in and never received its token.

**Options considered:**

- *The routes add the token to their JSON body.* It is where API clients look first. The setting says "header", and the application that chose it would get something else.
- *A response header.* It is what the setting names, and it mirrors the cookie: the server sets a credential in a header and the client stores it. A cross-origin browser script reads it only if CORS exposes it.
- *The router merges the token into JSON bodies.* No route has to remember. The body is already serialized by then, the merge works only for JSON objects, and for a route that answered with a bare user it would put `token` among the user's columns.

**Decision:** Chosen - a response header, named `Set-Auth-Token`. Whether a header is the right place for a given client is the application's decision, and it made it by choosing the transport. The transport now names both directions, where before it described only how the client sends the token.

**Revisit if:** applications need another header name. It is a constant, `httpapi.SessionTokenHeader`.

### The body is a transport of its own

**Context:** Delivering the token in the JSON body is still what some clients want.

**Options considered:**

- *Always put it in the body as well.* Convenient. Under the cookie transport it would hand scripts the token an `HttpOnly` cookie keeps from them.
- *A fourth transport, `TransportBody`.* The application asks for it. It needs the routes' cooperation, because the session manager does not write bodies.

**Decision:** Chosen - `TransportBody`. `WriteToken` returns whether the token belongs in the body, and `WriteSignIn` acts on it. A returned value is visible in the signature; the value parked in `rctx.Values` that this replaces was not, and nothing read it.

**Revisit if:** an application wants the body together with the cookie or the header. `Transport` would then become a set of places and not one of four names.

### The session check removes the cookie of a session that is gone

**Context:** Sign-out removes the cookie because the response goes to the browser that signed out. A session that ends in another request (revoked elsewhere, expired, deleted with its user) has no response to that browser. Its `HttpOnly` cookie stayed until it expired or a sign-in replaced it, and went out with every request in between.

**Options considered:**

- *Leave it.* The token is dead and grants nothing. The browser keeps sending it, and a sign-out from that browser is refused and cannot remove it either.
- *Remove the cookie where the session ends.* `Revoke` and `RevokeAllForUser` run in the request of whoever ended the session, a different client or no client at all, so there is nothing to write to.
- *Remove it on any error of `Validate`.* A pending session and a failed lookup are errors too, and both clients still need their cookie.
- *Remove it in `RequireSession` when the error says the session is gone.* The next request that carries the dead cookie cleans it up. It needs the errors to be told apart, which the typed refusals now allow, and it needs to know that the dead token is the one in the cookie.

**Decision:** Chosen - remove it in `RequireSession` when the error says the session is gone. `RequireSession` calls `ClearToken` for `session_invalid`, `session_revoked`, and `session_expired`. `ClearToken` removes the cookie only for the request that presented its token in it, which also made the sign-out route exact under `TransportBoth`: a sign-out with a bearer token no longer removes a cookie that belongs to another session.

**Revisit if:** sessions are read from a store that can lag behind its writes, such as a read replica. A session created a moment ago could then be reported as not found, and the refusal would remove a cookie that is good. `session_invalid` would have to leave the cookie alone there; revoked and expired are read off a row and are not affected.

### The cookie is written again when the session is extended

**Context:** `Touch` extended a rolling session in the database and the cache. It takes a context and has no response, so the cookie kept the date of its sign-in. For a cookie client `UpdateAge` had no effect: the browser dropped the cookie `ExpiresIn` after the sign-in.

**Options considered:**

- *Document that rolling expiration does not apply to the cookie transport.* No code. The cookie is the default transport, so the setting would not work where most applications use it.
- *A session cookie without a date*, which the browser keeps until it closes, with the server alone deciding the expiry. It removes the mismatch for good. It changes how long a sign-in survives for every application: closing the browser would sign the user out, and browsers that restore sessions keep such cookies indefinitely.
- *Write the cookie on every request through `RequireSession`.* No coupling to `Touch`. Every response of every protected route would carry the token and would have to be kept out of caches.
- *Have `Touch` write it.* One call for the middleware. `Touch` would need the request and the raw token, and persistence and response writing are separate elsewhere in the manager (`Create` and `WriteToken`, `Revoke`, and `ClearToken`).
- *Call `WriteToken` again.* No new method. It also sets `Set-Auth-Token` under the header transports and reports a token for the body, which are answers to a sign-in.
- *`Touch` reports the extension, and a new `ExtendToken` writes the cookie.* Two changes to the interface. Each method keeps one job, and the cookie is written only on the request that extended the session.

**Decision:** Chosen - `Touch` reports the extension, and a new `ExtendToken` writes the cookie. `Touch` returns the extended session or nil, and `RequireSession` passes it to `ExtendToken`.

**Revisit if:** something other than `RequireSession` has to extend sessions. `Touch` and `ExtendToken` are always called together today, and a second caller would be the reason to fold them into one call.

### One body for every sign-in route

**Context:** The email/password sign-in answered with the bare user, and the magic link verify with `{"user": ..., "redirect_url": ...}`. A token in the body needs an object to sit in.

**Options considered:**

- *Wrap only under the body transport.* No change for existing clients. The shape of a response would depend on a server setting.
- *Always `{"user": ...}`.* One shape for every plugin and transport. It changes the email/password responses.

**Decision:** Chosen - always `{"user": ...}`, written by `WriteSignIn` so that a new sign-in plugin gets it without repeating it. Sign-up answers `{"user": ...}` too, so a client parses a user the same way wherever it gets one.

### Signing out is core's, and works on a pending session

**Context:** `POST /sign-out` was a route of the email/password plugin, so an application with only the magic link plugin had none. It also refused a session that waits for its second factor. A user who gave up on the second factor kept the pending cookie until it expired, ten minutes by default.

**Options considered:**

- *A `sessions` plugin that the sign-in plugins depend on.* Every application that signs users in would need it, and a client couldn't count on it.
- *Routes that core mounts.* They exist in every application. A plugin that mounts the same path fails `Boot`.

**Decision:** Chosen - core mounts the routes. The path, the answer, the hook points, and the permission's name stayed as they were in the plugin. Whoever holds a pending session's token can end that session. No permission is checked, since the caller isn't signed in yet and only gives up a sign-in.

### A gateway uses `GET /session`

**Context:** A gateway such as nginx or Traefik can ask an authentication service about each request before it passes the request on. It reads the status and the headers of the answer, and ignores the body.

**Options considered:**

- *A route for gateways.* It could leave a rolling session's expiry alone, and accept any method and path. It repeats the check of `GET /session`, needs a stage of its own that doesn't extend the session, and is one more path in the contract.
- *Two headers on `GET /session`.* The status is already what a gateway needs. The check counts as a use of the session, so a gateway has to pass the new cookie on when `UpdateAge` is set.

**Decision:** Chosen - two headers on `GET /session`. They hold IDs only. The IDs are in the body as well, so a browser that reads the headers learns nothing new. A refusal has neither header.

**Revisit if:** a gateway can't pass `Set-Cookie` on, sends another method or path than `GET /session`, or a service needs more of the user than the ID.

### The session's ID is in the answer, and its token is not

**Context:** Under the cookie deliveries, `HttpOnly` keeps the token from scripts. A client still needs a name for its session, to mark it in a list later.

**Decision:** Chosen - the ID in the answer. It is not a credential: a session token for another service already carries it as `sid`. better-auth names a session by its token when it revokes one. Behemoth stores only hashes of the token, so it couldn't list the tokens of a user's other sessions.

## Consequences

Gains:

- A job or another transport uses the session manager without HTTP types.
- One setting decides how every sign-in route delivers its token.
- A dead cookie is removed by the next request that carries it.
- Every application has the session routes, whichever plugins it uses.

Costs and risks:

- The body delivery needs each route to answer through `WriteSignIn`.
- A cross-origin script reads `Set-Auth-Token` only when CORS exposes it.
- A gateway has to pass `Set-Cookie` on when sessions roll.

## Invariants

- Under the plain cookie delivery, the token appears nowhere a script can read.
- Every sign-in route answers through `WriteSignIn`. A route that writes its own body leaves the token out under the body delivery.
- The cookie is removed only by a request that presented its token in it. Otherwise a sign-out with a bearer token would end the cookie of another session.

## References

- [ADR-0008](0008-renewing-the-session-token-on-promotion.md): the token of a pending session
- [`transport_neutral_flows.md`](../guidelines/transport_neutral_flows.md)
