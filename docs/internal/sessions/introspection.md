# Introspection

This document explains how a service asks Behemoth whether a user's session is active, and whose it is.

The code lives in:

- `core/introspection.go`: the `SessionIntrospector` interface, its request and its result
- `auth/introspection.go`: `DefaultSessionIntrospector`, which `Boot` puts on `AuthContext.SessionIntrospector`
- `httpapi/introspection.go`: `IntrospectionRoutes`

The caller is a service with a key of its own ([ADR-0020](../decisions/0020-authenticating-services-with-keys.md)). The page for an application is [Service keys](../../api/service-keys.md). The flows on the caller's own session are in [`caller_sessions.md`](caller_sessions.md).

The flow and its route are built. Not built: the request and answer of RFC 7662, for clients that expect the standard. See *JSON with Behemoth's own keys* below.

## The flow

`Introspect` runs these steps:

1. It refuses a caller that presented no credential with `service_key_missing`.
2. It requires `session:introspect` through `Access.RequireAdmin`.
3. It checks that the request names the session by exactly one of its token and its ID.
4. It looks the session up.
5. It reads the user's row.

The two lookups of step 4 differ:

| | By token | By ID |
| --- | --- | --- |
| Goes through | `SessionManager.Validate` | `Store.FindSessionByID` |
| Reads | the session cache, then the database | the database |
| State, expiry, key version | checked by the session manager | checked by `findByID` |

`findByID` also compares the ID it found with the ID it was asked for. MySQL and SQL Server can match an ID in another case. An ID with a control character is unknown without a lookup, because PostgreSQL answers a NUL with an error.

A session that is unknown, revoked, expired, or pending, or whose user is gone, gives the zero `Introspection`. A lookup that fails is an error, so that a service doesn't sign its users out during an outage.

The flow never calls `Touch`, and fires no hook point. It writes no audit event, as `CallerSessions.Current` writes none.

## The route

`POST /session/introspect` answers with `{"active": false}`, or with `active`, `session`, and `user`. `session` and `user` have the form of `GET /session`, and `sessionBody` writes `session` for both routes.

`Boot` mounts the route when `BootConfig.Services` lists a service. Without one, every call over HTTP would be refused. The flow is on the `AuthContext` in every application, and a system caller may run it. The permission is declared in every application too, so that the catalog doesn't depend on `BootConfig`.

The route has no rate limit. Every user of a service shares the service's address, so a limit per address would count them together.

## Invariants

These invariants hold:

- A session is active by ID only if its token would still be accepted. Otherwise a service that asks by ID would keep a session that Behemoth refuses. The session manager refuses a token whose key version the key manager no longer holds, so `findByID` refuses such a session too. A new reason for the manager to refuse a session needs a check in `findByID`.

## Design decisions

### A lookup by ID as well as by token

**Context:** A service that verified a session token (a JWT) has the session's ID in `sid`, and never sees the session's own token.

**Options considered:**

- *The token only,* as in RFC 7662. The session cache answers most calls. A service that holds only a session token can't ask, so it doesn't learn of a sign-out before the token expires.
- *The token or the ID.* A lookup by ID reads the database each time, since the session cache is keyed by the token's hash.

**Decision:** both. The ID is no credential, so the answer depends on the service's key alone.

**Revisit if:** lookups by ID load the database. The cache could then hold an entry by ID, which each revoke would have to write too.

### An introspection extends no session

**Context:** With `SessionConfig.UpdateAge`, a use of a session moves its expiry, and the answer to the browser carries a cookie with the new date.

**Decision:** no extension. The answer goes to the service, so the browser would keep a cookie with the old date while the database had the new one.

### JSON with Behemoth's own keys

**Context:** RFC 7662 asks for a form body and for claims such as `sub` and `exp`.

**Decision:** JSON, in the form of `GET /session`. The cookie deliveries refuse a form body, and a service that already reads `GET /session` parses one form.

**Revisit if:** Behemoth becomes an OAuth provider. The standard's endpoint would be a second wrapper over this flow.

### A code of its own for a missing key

**Context:** `RequireAdmin` answers `session_missing` to a caller without a credential. The developer of a service would look for a session.

**Options considered:**

- *Another code from `RequireAdmin`.* It would change the answer of every application route that calls an admin operation, and clients may depend on the code.
- *A check in this flow.* It is one condition, and the next flow for services needs it too.

**Decision:** the check in this flow, with `service_key_missing`.

## Tests

| Test | File | Covers |
| --- | --- | --- |
| `TestIntrospectAnActiveSession` | `tests/plugins/introspection_test.go` | both lookups, for a service and a system caller |
| `TestIntrospectAnInactiveSession` | same | each reason for an inactive session, by token and by ID |
| `TestIntrospectRefusesOtherCallers` | same | the code for each caller without the permission |
| `TestIntrospectExtendsNoSession` | same | a rolling session keeps its expiry |
| `TestIntrospectDuringAnOutage` | same | a failure of each read is an error |
| `TestIntrospectionRoute` | same | the body, the headers, the refusals, and the answer after a sign-out |
| `TestCommands` | `tests/service` | the route of the standalone service, on PostgreSQL and MySQL |
