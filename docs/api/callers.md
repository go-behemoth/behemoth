# Callers and permissions

Every call of a Behemoth flow runs for a caller. The caller holds who the call acts for (a user, a service, or code) and what the transport knows about where the call came from. This page covers how to read the caller, how your own code names itself, how a transport other than HTTP authenticates its calls, and how flows require permissions.

## The caller

A caller is an `identity.Caller` on the call's `context.Context`. The router authenticates every request before its route runs and puts the caller on the request's context. A flow reads it from the context it is given, so a flow called from a route, a job, or another transport gets the same checks.

A caller holds these values:

| Method | Returns |
| --- | --- |
| `Principal()` | who the call acts for: a `user`, a `service`, or the `system`, with an id. It is zero for an anonymous caller. |
| `Delegate()` | who acts for the principal, when it isn't the principal itself: the user who impersonates it, or the system code that runs a flow for a user. It is zero otherwise. |
| `Session()` | the session the caller signed in with, as an `identity.SessionRef`: its id, its user, its state, its expiry, and when the user last proved a credential |
| `Peer()` | what the transport knows: the protocol (`"http"`), the client's address, resolved with `RouterConfig.TrustedProxies`, and the user agent |
| `IsAnonymous()` | whether the caller has no principal |
| `AuthError()` | why an anonymous caller is anonymous when it presented a credential that failed, such as a session error with the code `session_expired` |

A context without a caller holds the zero `Caller`: anonymous, with nothing known about it, and holding no permission.

## Read the caller

In a route handler, read the caller from the request's context:

```go
func me(rctx *httpapi.RequestContext) error {
	session, ok := identity.CallerFrom(rctx.Ctx).Session()
	if !ok {
		return errs.NewSessionError("me", errs.CodeSessionMissing, nil)
	}
	return rctx.Response.JSON(http.StatusOK, behemoth.M{"user_id": session.UserID})
}
```

A route that needs a signed-in user can put `httpapi.RequireSession()` in front of the handler instead; see [Sessions](sessions.md#protect-your-own-routes).

In a hook handler, `hctx.Caller()` returns the caller of the operation that fired the point. It is the same value as `identity.CallerFrom(hctx.Ctx)`.

## Name your code as the caller

Code in your process, such as a job, a command, or an admin screen, puts a system caller on the context. The audit log records its name:

```go
ctx = identity.WithCaller(ctx, identity.System("purge-inactive"))
```

A system caller holds every permission. It acts for nobody, so a flow that acts on the caller's own account, such as an email change, refuses it with a configuration error. To run such a flow for a user, name the user with `For`:

```go
ctx = identity.WithCaller(ctx, identity.System("support-tool").For(userID))
result, err := verification.RequestChange(ctx, emailverification.ChangeRequest{NewEmail: "ada@new.example.com"})
```

`For` returns a caller whose principal is the user and whose delegate is the system caller. The audit log records the user as the actor and the system caller as the delegate. It holds every self-service permission over that user's account, and no admin permission. Called on a caller that isn't a system caller, or with an empty user id, it returns an anonymous caller whose `AuthError` is `identity.ErrInvalidFor`.

Code that names no caller runs as the zero caller: anonymous. Public flows, such as sign-up and sign-in, work for it, and the audit log records it as the system.

## Let another service call

A service of yours can call Behemoth as itself, with a key. List it in `BootConfig.Services`, under its name, with the source of its key and the admin permissions it needs:

```go
inst, err := engine.Boot(ctx, app, db, engine.BootConfig{
	Services: map[string]core.ServiceConfig{
		"support": {
			Key:         secretsource.Dir{Path: "/run/secrets/support"},
			Permissions: []core.Permission{twofactor.PermissionReset},
		},
	},
	// ...
})
```

The service sends its key as a bearer token, under every `RouterConfig.Carrier.Delivery`:

```text
Authorization: Bearer bhsvc_...
```

The caller's principal is then a `service` with the name as its id, and the audit log records it as the actor. It holds the listed permissions and nothing else, and has no session. A session cookie in the same request is ignored.

With the permission `session:introspect`, a service can [ask about a user's session](#ask-about-a-users-session). This is the only route of Behemoth's own that is for services.

For every other operation, a service calls a route of yours, and the operation behind it checks the permission. Here `twofa` is your `*twofactor.Plugin`:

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

`Boot` stops with a configuration error in these cases:

- a service has no key or no permission
- its name isn't lowercase snake case of at most 64 characters
- its key is malformed, or two services have the same one
- a permission isn't declared by a plugin in use, or is a self-service one, since a service has no account of its own

A call with a key of no service is anonymous. Public flows still run for it, and a flow that requires a caller answers `401` with the code `service_key_invalid`. The metric `behemoth.auth.service_key_refused` counts these calls.

Whoever reads a request reads the key in it, so use TLS between the service and Behemoth.

### Ask about a user's session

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

The caller on `ctx` is a service with the permission, or [your own code](#name-your-code-as-the-caller).

### Make a key

`behemoth secret generate -service` prints a key: `bhsvc_` and 64 hex characters. These commands fill a directory for `secretsource.Dir`:

```bash
mkdir support
(umask 077; behemoth secret generate -service > support/1)
echo 1 > support/current
```

`Dir` needs the file `current`, but every key in the directory works, whichever version `current` names.

### Replace a key

With a `Dir`, a service gets a new key without a restart and without a refused call:

1. Write the new key to a file for the next version, such as `support/2`.
2. Wait until every replica has read it: `Dir.Interval`, 30 seconds by default, and the time that the platform takes to update the files. The log line `the keys of a service changed` says that a replica has it.
3. Move the service to the new key.
4. Write `2` to `support/current`, then remove `support/1`. The old key stops working at the next read.

To withdraw a service's only key, replace it in the same way. Emptying the directory has no effect: Behemoth refuses an update without a key, with a malformed key, or with a key of another service, and the service keeps the keys it had. To cut a service off for good, remove it from `BootConfig.Services` and restart.

A key from a `File` or a `Variable` is read once, at `Boot`. A new key then takes a restart, and calls fail until the service has switched too.

## Authenticate calls from another transport

A transport other than HTTP, such as a gRPC server, authenticates each call through `AuthContext.Authenticator`, as the router does, and puts the caller on the context before it calls a flow:

```go
func callerContext(ctx context.Context, ac *core.AuthContext, token, address, agent string) context.Context {
	peer := identity.Peer{Transport: "grpc", IPAddress: address, UserAgent: agent}
	var cred *core.Credential
	if token != "" {
		cred = &core.Credential{Kind: core.CredentialSession, Value: token}
		if core.IsServiceKey(token) {
			cred.Kind = core.CredentialService
		}
	}
	caller, _ := ac.Authenticator.Authenticate(ctx, cred, peer)
	return identity.WithCaller(ctx, caller)
}
```

A call without a credential gives an anonymous caller. A credential that fails gives an anonymous caller with the reason in `AuthError`, so a public flow still runs, and a flow that requires a user returns the reason. The second value, a `core.AuthOutcome`, says what the client may need back: `Extended` holds the session when rolling expiration extended it, and `Ended` is true when the session is gone for good. A client that keeps its token without a date can ignore both.

Rate limits per client address count calls from your transport by the address you put in the `Peer`. A caller without an address is not counted by them.

## What a caller may run

Flows fall into three groups:

| Caller | Public flows | Self-service flows | Admin operations |
| --- | --- | --- | --- |
| anonymous, no credential | yes | `401` with `session_missing` | `401` with `session_missing` |
| anonymous, a credential that failed | yes | `401` with the reason, such as `session_expired` or `session_pending` | `401` with the reason |
| a user signed in with a session | yes | yes, for their own account | `403` with `insufficient_scope` |
| a service with a key | yes | `403` with `insufficient_scope` | yes, with the permission listed for it. Otherwise `403` with `insufficient_scope` |
| `identity.System(name).For(userID)` | yes | yes, for that user | `403` with `insufficient_scope` |
| `identity.System(name)` | yes | a configuration error: name the user with `For` | yes |

- Public flows need no caller: sign-up, sign-in, the requests for links and codes, and every verify by token or code. A token or code grants its one action.
- Self-service flows act on the caller's own account, and take the account from the caller, never from their input.
- Admin operations act on an account named in their input. A system caller passes them, and so does a service that the permission is listed for.
- A failed lookup of the session, such as a database that is down, is returned unchanged and answered with `500`.

## Built-in permissions

Each flow that requires a caller requires a permission. A signed-in user holds every self-service permission, a system caller every permission, and a service the admin permissions listed for it.

| Permission | Kind | Required by |
| --- | --- | --- |
| `session:read` | self, with a session | `core.CallerSessions.Current` |
| `session:sign_out` | self, with a session, or the caller of a pending session | `core.CallerSessions.SignOut` |
| `email:change` | self, with a fresh session | `emailverification.Plugin.RequestChange` |
| `session_token:issue` | self, with a session | `core.SessionTokens.Issue` |
| `phone:change` | self, when the caller acts for a user | `phonenumber.Plugin.SendCode`, `phonenumber.Plugin.Verify` |
| `oauth_account:read` | self | `oauth.Plugin.Accounts` |
| `oauth_account:manage` | self, with a fresh session to start a link and to unlink | `oauth.Plugin.BeginLink`, `oauth.Plugin.Unlink`, and `oauth.Plugin.Complete` for a link |
| `oauth_token:read` | self | `oauth.Plugin.AccessToken` |
| `two_factor:read` | self | `twofactor.Plugin.Status` |
| `two_factor:manage` | self, with a fresh session | `twofactor.Plugin.Enroll`, `Confirm`, `Disable`, and `RegenerateRecoveryCodes` |
| `user:set_password` | admin | `emailpassword.Plugin.SetPassword` |
| `user:set_username` | admin | `username.Plugin.SetUsername` |
| `user:set_phone` | admin | `phonenumber.Plugin.SetPhoneNumber` |
| `user:add_phone` | admin | `phonenumber.Plugin.AddNumber` |
| `user:reset_two_factor` | admin | `twofactor.Plugin.Reset` |

Each package exports its permissions as constants, such as `core.PermissionSignOut` and `emailpassword.PermissionSetPassword`.

## Require a permission in a plugin

A plugin declares the permissions its flows require in `Declare`, and its flows check them through `AuthContext.Access`:

```go
const PermissionInvite core.Permission = "team:invite"

func (p *Plugin) Declare(ic *core.PluginInitContext) error {
	return ic.Permissions.Declare(core.PermissionDef{
		Name: PermissionInvite, Kind: core.PermissionSelf,
		Description: "Invite people to your team",
	})
}

func (p *Plugin) Invite(ctx context.Context, email string) error {
	userID, err := p.ac.Access.RequireUser(ctx, PermissionInvite)
	if err != nil {
		return err
	}
	// The inviting user is userID, from the caller and not from the input.
	return p.invite(ctx, userID, email)
}
```

The catalog enforces these rules:

- A name is `resource:action` in lowercase snake case, such as `team:invite`.
- A name has one owner. Declaring a name another plugin declared fails `Prepare`.
- Kind and description are required. The kind is `core.PermissionSelf` for the caller's own account or `core.PermissionAdmin` for an account named in the input.
- The catalog is frozen after `Prepare`.

`Access` has one method per requirement:

| Method | Use it for | Returns |
| --- | --- | --- |
| `RequireUser(ctx, p)` | a self-service flow | the id of the user the caller acts for |
| `RequireFreshUser(ctx, p)` | a self-service flow that changes something sensitive | the same, and refuses a session older than `SessionConfig.FreshAge` with `session_not_fresh`. A system caller acting for a user passes. |
| `OptionalUser(ctx, p)` | a flow that acts for a user when there is one and runs as a public flow when there is none | the user's id and true, or false for an anonymous caller that presented no credential |
| `RequireAdmin(ctx, p)` | an admin operation | nil for a caller that holds the admin permission |

Each method checks that `p` was declared with the kind it takes. An undeclared permission, or one of the other kind, is a configuration error on the first call.
