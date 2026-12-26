# The caller's own sessions

This document explains the flows a signed-in user runs on their own sessions, and the routes in front of them. They are in core, so they exist whichever sign-in plugins an application installs.

The code lives in:

- `core/caller_sessions.go`: the `CallerSessions` interface, and `CurrentSession`
- `auth/caller_sessions.go`: `DefaultCallerSessions`, which `Boot` puts on `AuthContext.CallerSessions`
- `httpapi/caller_sessions.go`: `SessionRoutes`, which `Boot` mounts below the base path

`SessionManager` works on any session and checks no caller. `CallerSessions` takes the session from the caller on the context, checks the permission, and uses the manager.

Reading the current session and ending it are built. Listing the user's sessions and ending the others are not.

## Read the current session

`Current` requires `session:read` through `Access.RequireUser`, and a session. It reads the user's row on every call, since the caller holds only the user's id. The session comes from the caller, so it costs no second read, and it has the new expiry when the authentication stage has just extended it.

`GET /session` answers with four values of the session (`id`, `expires_at`, `fresh`, and `factors`) and the user's public columns. The handler names the four itself. `PublicView` can't choose them, because it works on a model, and the caller carries an `identity.SessionRef`.

The answer also has the user's and the session's IDs in the headers `X-Auth-User-Id` and `X-Auth-Session-Id`, for a gateway: see [ADR-0028](../decisions/0028-delivering-the-session-token.md), and the API page [Gateways](../../api/gateways.md).

## Sign out

`SignOut` requires a session, and `session:sign_out` through `Access.RequireUser`. It publishes the session's and the user's ids in the operation's `Values`, fires `auth.signOut.before`, revokes the session with the reason `user_logout`, and fires `auth.signOut.after`. A handler can refuse the sign-out, and can't point it at another session.

The flow writes no response. The handler takes the token back from the client once the flow has returned without an error: see *Taking the token back* in [`token_delivery.md`](token_delivery.md).

The caller of a pending session is anonymous, so `Access.RequireUser` would refuse it with `session_pending`. `SignOut` lets it through before that check. The audit event has the user as its subject and actor, since the operation's `Values` name them.

## Design decisions

[ADR-0028](../decisions/0028-delivering-the-session-token.md) holds these decisions:

- A gateway uses `GET /session`
- Signing out is core's, and works on a pending session
- The session's ID is in the answer, and its token is not

The decisions below concern this page alone.

### A caller without a session gets a 401

**Context:** A client asks `GET /session` to learn whether its user is signed in, and a signed-out visitor is an ordinary case.

**Options considered:**

- *`200` with `null`,* as better-auth answers. A browser logs no failed request for a signed-out visitor. The answer doesn't say why there is no session, and a client would need another way to learn that a second factor is missing.
- *`401` with a code,* as every route behind `RequireSession` answers. A client handles one form of "not signed in" everywhere, and tells `session_missing`, `session_expired`, and `session_pending` apart. Browsers log the failed request in the console.

**Decision:** `401`. A failed lookup is still a `500`, so a client doesn't sign its user out during an outage.
