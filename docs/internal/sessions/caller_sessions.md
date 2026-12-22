# The caller's own sessions

This document explains the flows a signed-in user runs on their own sessions, and the routes in front of them. They are in core, so they exist whichever sign-in plugins an application installs.

The code lives in:

- `core/caller_sessions.go`: the `CallerSessions` interface, and `CurrentSession`
- `auth/caller_sessions.go`: `DefaultCallerSessions`, which `Boot` puts on `AuthContext.CallerSessions`
- `httpapi/caller_sessions.go`: `SessionRoutes`, which `Boot` mounts below the base path

`SessionManager` works on any session and checks no caller. `CallerSessions` takes the session from the caller on the context, checks the permission, and uses the manager.

`[Status]` Built: reading the current session. Not built: listing the user's sessions and ending the others.

## Read the current session

`Current` requires `session:read` through `Access.RequireUser`, and a session. It reads the user's row on every call, since the caller holds only the user's id. The session comes from the caller, so it costs no second read, and it has the new expiry when the authentication stage has just extended it.

`GET /session` answers with four values of the session (`id`, `expires_at`, `fresh`, and `factors`) and the user's public columns. The handler names the four itself. `PublicView` can't choose them, because it works on a model, and the caller carries an `identity.SessionRef`.

## Design decisions

### A caller without a session gets a 401

**Context:** A client asks `GET /session` to learn whether its user is signed in, and a signed-out visitor is an ordinary case.

**Options considered:**

- *`200` with `null`,* as better-auth answers. A browser logs no failed request for a signed-out visitor. The answer doesn't say why there is no session, and a client would need another way to learn that a second factor is missing.
- *`401` with a code,* as every route behind `RequireSession` answers. A client handles one form of "not signed in" everywhere, and tells `session_missing`, `session_expired`, and `session_pending` apart. Browsers log the failed request in the console.

**Decision:** `401`. A failed lookup is still a `500`, so a client doesn't sign its user out during an outage.

### The session's ID is in the answer, and its token is not

**Context:** Under the cookie deliveries, `HttpOnly` keeps the token from scripts. A client still needs a name for its session, to mark it in a list later.

**Decision:** the answer has the ID, which is not a credential: a session token for another service already carries it as `sid`. better-auth names a session by its token when it revokes one. Behemoth stores only hashes of the token, so it couldn't list the tokens of a user's other sessions.
