# Service keys

A service key lets another service of yours, such as an order service, call Behemoth as itself. You list the service with the admin permissions it needs, and it sends the key with each call. With a key, a service can ask whether a user's session is still active, or run an admin operation through a route of yours.

## Choose how a service learns who the user is

A service doesn't always need a key to learn who a request is from:

| The service | Use | It sees a sign-out | Calls to Behemoth |
| --- | --- | --- | --- |
| is behind a gateway that checks each request | [Gateways](gateways.md) | at the next request | one for each request, from the gateway |
| gets a session token (a JWT) with the request | [Session tokens](session-tokens.md) | when the token expires, after 15 minutes by default | none for a request |
| gets the session's own token with the request | [`GET /session`](sessions.md#read-the-current-session), with that token | at the next check | one for each check |
| has only the session's ID, such as from a session token, and has to see a sign-out at once | a service key, to [ask about the session](#ask-about-a-users-session) | at the next check | one for each check |

## List a service

List the service in `BootConfig.Services`, under its name, with the source of its key and its permissions. This one may ask about sessions, and turn off a user's second factor:

```go
inst, err := engine.Boot(ctx, app, db, engine.BootConfig{
	Services: map[string]core.ServiceConfig{
		"support": {
			Key:         secretsource.Dir{Path: "/run/secrets/support"},
			Permissions: []core.Permission{core.PermissionSessionIntrospect, twofactor.PermissionReset},
		},
	},
	// ...
})
```

In a configuration file, the section is [`services`](configuration-files.md#services-that-call).

`Boot` stops with a configuration error in these cases:

- a service has no key or no permission
- its name isn't lowercase snake case of at most 64 characters
- its key is malformed, or two services have the same one
- a permission isn't declared by core or by a plugin in use, or is a self-service one, since a service has no account of its own

## Send the key

The service sends its key as a bearer token, under every `RouterConfig.Carrier.Delivery`:

```text
Authorization: Bearer bhsvc_...
```

The [caller](callers.md) is then the service, and the audit log records its name as the actor. A session cookie in the same request is ignored.

A call with a key of no service is anonymous. Public flows still run for it, and a flow that requires a caller answers `401` with the code `service_key_invalid`. The metric `behemoth.auth.service_key_refused` counts these calls.

Whoever reads a request reads the key in it, so use TLS between the service and Behemoth.

## Ask about a user's session

`POST /session/introspect` (`httpapi.PathSessionIntrospect`), below the base path, tells a service whether a user's session is active, and whose it is. `Boot` mounts it when `BootConfig.Services` lists a service. The service needs the permission `core.PermissionSessionIntrospect` (`session:introspect`).

Use it when a service has to see a sign-out at once. A [session token](session-tokens.md) stays valid until it expires, 15 minutes by default. A service can accept it for most requests, and ask about the session before a sensitive one, such as a refund:

```bash
curl -X POST localhost:8080/api/auth/session/introspect \
  -H 'Authorization: Bearer bhsvc_...' \
  -H 'Content-Type: application/json' \
  -d '{"session_id": "52c1..."}'
# {"active":true,"session":{"id":"52c1...","expires_at":"2026-10-16T18:16:16Z","fresh":true,"factors":["password"]},"user":{"id":"8b41...","email":"ada@example.com", ...}}
```

The body names the session by one of two keys:

| Key | Value |
| --- | --- |
| `session_id` | The session's ID, which is the `sid` claim of a session token. Each lookup reads the database. |
| `token` | The session's own token, from the cookie or the bearer header of the user's request. The lookup reads the session cache first. |

`session` and `user` are the same as in the answer of [`GET /session`](sessions.md#read-the-current-session). For a session that isn't active, the answer is `200` with this body:

```json
{"active": false}
```

An unknown, revoked, or expired session isn't active, and neither is one that waits for its second factor or whose user was deleted. The answer doesn't say which it is.

| When | Status | Code |
| --- | --- | --- |
| the body isn't JSON | `400` | `request_validation_error` |
| the body has neither key, or both | `400` | `request_invalid_input` |
| a value isn't a string | `400` | `session_id_invalid_input`, `token_invalid_input` |
| the request has no key | `401` | `service_key_missing` |
| the key belongs to no service | `401` | `service_key_invalid` |
| the service lacks the permission, or the caller is a signed-in user | `403` | `insufficient_scope` |

Behemoth answers `500` when it can't read the session. Don't sign the user out on an error status, since it says nothing about the session.

Asking about a session doesn't count as a use of it, so it doesn't extend a session with [rolling expiration](sessions.md#rolling-expiration).

From Go, call `SessionIntrospector.Introspect` on the `AuthContext`:

```go
found, err := inst.Auth.SessionIntrospector.Introspect(ctx, core.IntrospectionRequest{SessionID: sid})
if err != nil {
	return err
}
if !found.Active {
	return errSignedOut
}
```

The caller on `ctx` is a service with the permission, or [your own code](callers.md#name-your-code-as-the-caller).

## Run an admin operation

`POST /session/introspect` is the only route of Behemoth's own that is for services. For every other operation, a service calls a route of yours, and the operation behind it checks the permission. Here `twofa` is your `*twofactor.Plugin`:

```go
func resetTwoFactor(rctx *httpapi.RequestContext) error {
	// 403 insufficient_scope for a caller without user:reset_two_factor.
	_, err := twofa.Reset(rctx.Ctx, twofactor.ResetRequest{UserID: rctx.Param("id")})
	if err != nil {
		return err
	}
	return rctx.Response.JSON(http.StatusOK, behemoth.M{"status": "ok"})
}
```

[Require a permission in a plugin](callers.md#require-a-permission-in-a-plugin) shows how a flow of yours declares and checks one.

## Make a key

`behemoth secret generate -service` prints a key: `bhsvc_` and 64 hex characters. These commands fill a directory for `secretsource.Dir`:

```bash
mkdir support
(umask 077; behemoth secret generate -service > support/1)
echo 1 > support/current
```

`Dir` needs the file `current`, but every key in the directory works, whichever version `current` names.

## Replace a key

With a `Dir`, a service gets a new key without a restart and without a refused call:

1. Write the new key to a file for the next version, such as `support/2`.
2. Wait until every replica has read it: `Dir.Interval`, 30 seconds by default, and the time that the platform takes to update the files. The log line `the keys of a service changed` says that a replica has it.
3. Move the service to the new key.
4. Write `2` to `support/current`, then remove `support/1`. The old key stops working at the next read.

To withdraw a service's only key, replace it in the same way. Emptying the directory has no effect: Behemoth refuses an update without a key, with a malformed key, or with a key of another service, and the service keeps the keys it had. To cut a service off for good, remove it from `BootConfig.Services` and restart.

A key from a `File` or a `Variable` is read once, at `Boot`. A new key then takes a restart, and calls fail until the service has switched too.
