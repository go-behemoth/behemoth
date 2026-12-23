# 0020. Authenticate a calling service with a key that carries its permissions

- **Status:** Accepted
- **Date:** 2026-12-23
- **Affects:** `identity` (the grant, a service caller), `core` (`CredentialKind`, the settings), `auth` (`DefaultAuthenticator`), `httpapi` (`AuthenticateRequests`), `engine` (`Boot`), `internal/secretcmd` (`secret generate`), and `service` (the `services` section)

## Context and problem

Another program sometimes has to call Behemoth as itself. Two features that aren't built yet need it:

- Introspection: a service asks whether a user's session is active, and whose it is. Whoever holds the session token can already ask that through `GET /session`. A service that verified a session token for other services (a JWT) holds only the session's ID. The ID isn't a secret, so Behemoth has to know who asks before it answers.
- A management API: a service creates, reads, and deletes users, and revokes their sessions.

A session is the only credential Behemoth accepts today. The places for a second one exist:

- `core.Credential` has a `Kind`, and `CredentialSession` is its only value.
- `identity.PrincipalService` and `telemetry.ActorService` are declared, and nothing builds a caller with them.
- `Access.RequireAdmin` guards the operations that act on an account named in the input ([ADR-0006](0006-requiring-declared-permissions.md)).

Two parts of the current code don't fit a service:

- A caller's grant holds every admin permission or none. A service that may only introspect would also hold `user:set_password`.
- Under the header, body, and both deliveries, `TokenCarrier.Extract` takes any bearer value for a session token. A service's key would be looked up as a session and refused as `session_invalid`.

## Decision drivers

In priority order:

1. A leaked credential of one service gives only the permissions of that service, and it can be withdrawn without a restart.
2. Behemoth can always tell a service's key from a user's session token. It never tries a key as a session token, or a session token as a key.
3. An operator can replace a service's key while the service is running. The old key and the new one both work until the service has switched to the new one.
4. A service in any language, or a gateway, can send the credential without a library.
5. The settings are data, so the standalone service reads them from its file, and a library application sets the same struct.
6. Checking the credential costs no database read and no file read per request.

## Options considered

### What the service presents

- *A key of its own, sent as a bearer token.* Every HTTP client can send it. The key travels with each request, so whoever reads one request can use the key until it is withdrawn.
- *A signature over each request,* in the Standard Webhooks format that Behemoth signs its own posts with ([ADR-0017](0017-posting-mail-and-sms-as-signed-webhooks.md)). The key never travels. Every service needs signing code for every call, and a gateway can't sign. Fails driver 4.
- *Mutual TLS.* No secret to send. It needs a certificate authority, and a proxy that ends TLS in front of Behemoth has to pass the certificate on in a header that Behemoth then trusts.
- *A token from the platform,* such as a Kubernetes service account token, which Behemoth verifies against the platform's key set. Nobody distributes a key. It works only where the platform issues such tokens.

### Where the keys are kept

- *In a table,* as hashes, created and deleted through an API. Keys change without touching a configuration. Creating the first key needs an authenticated call, which needs a key.
- *In the configuration, with each key in a secret source* ([ADR-0015](0015-reading-secrets-from-files-or-the-environment.md)). The keys arrive the way every other secret does. A new service needs a configuration change and a restart.

### What a service may do

- *Every admin permission,* as a system caller has. Fails driver 1.
- *A role per kind of use,* such as `introspect` or `manage`. Behemoth would have to define the roles, and a plugin's permissions would belong to none of them.
- *A list of permissions per service,* by the names that core and the plugins declare.

### How a transport tells a key from a session token

- *A header of its own,* such as `X-Service-Key`. It can't be mistaken for a session token. Proxies and log redaction know `Authorization` and don't know this header.
- *Per route:* the routes for services read a key, and all others read a session token. A second transport has to repeat the list of routes, and a flow that both may call has no place.
- *By the key's form:* a fixed prefix and a fixed length, in `Authorization: Bearer`. Secret scanners can search for the prefix.

### When the keys are read

- *At each request.* A withdrawn key stops at once. Fails driver 6, and an anonymous client could cause the reads.
- *At `Boot`, and again when the source reports a change,* as the key manager does for the master secret.

## Decision

Chosen - a key per service, sent as a bearer token, with a list of permissions in the configuration and the key in a secret source.

The settings are a map in `BootConfig`, by the service's name:

```yaml
services:
  orders:
    key: { dir: /run/secrets/orders }
    permissions: ["session:introspect"]
```

The key:

- `bhsvc_` and 32 random bytes in lowercase hex, 70 characters in all. `behemoth secret generate -service` prints one.
- Every version that the source holds is accepted. Which version the source calls current makes no difference.
- `Boot` loads the keys and keeps their SHA-256 digests in memory. A presented key is hashed and looked up by its digest.
- A source that can be watched (`crypto.WatchableSecretSource`, such as `secretsource.Dir`) is watched until `Instance.Close`. An update that holds no key, a malformed key, or a key of another service is refused and logged, and the service keeps the keys it had.

The caller:

- Its principal is `PrincipalService` with the service's name as the ID, which the audit log records as the actor. It has no delegate and no session.
- Its grant holds the listed permissions and nothing else. Only admin permissions can be listed, since a service has no account for a self-service permission to act on.
- `RequireAdmin` passes when the grant holds the permission. `RequireUser`, `RequireFreshUser`, and `OptionalUser` refuse a service with `insufficient_scope`, as `DefaultAccess` does already.

The transport:

- A bearer value in the form of a service key becomes a credential of the new kind `CredentialService`, under every delivery, before the token carrier looks for a session token. A cookie in the same request is then ignored.
- An unknown key makes the caller anonymous with the `401` error `service_key_invalid`. It never falls back to a session. A metric counts these refusals.
- One function recognizes the form, for every transport.

`Boot` fails on:

- a service without a key or without a permission
- a name that isn't lowercase snake case of at most 64 characters
- a malformed key, or one key in two services
- a permission that nobody declared, or a self-service one

## Rationale

A bearer key meets driver 4, which signing doesn't, and it works on every platform. Mutual TLS and platform tokens give stronger credentials where the infrastructure for them exists. Either can be added later as another credential kind that builds the same service caller, and no flow would change.

The configuration fits the deployments of today: a few services, known when Behemoth is deployed. A table needs an authenticated way to create keys, and the management API is the first place for it.

The permission list meets driver 1 with names that exist already. ADR-0006 planned for partial grants, and every admin operation names its permission, so a service that may introspect is refused `user:set_password` without a change to that flow.

The key's form meets driver 2. A session token is 43 characters of base64url, so no session token has the length of a key. A header of its own would meet it too, and would lose the redaction and the client support that `Authorization` has.

Accepting every version meets driver 3. The operator adds the new key to the source, moves the service to it, and removes the old one. The watch lets this happen without a restart, and the digests in memory meet driver 6. A plain hash is enough for the digest, because 32 random bytes can't be guessed the way a password can. The lookup compares digests, so its timing says nothing useful about a key.

## Consequences

- **Gains:**
  - Introspection and the management API share one credential and one check.
  - The audit log names the service behind each operation it records.
  - Grants can list permissions, which a personal API key or an agent will need too.
- **Costs and risks:**
  - The key is in every request. Without TLS on the whole path, whoever reads one request holds the key.
  - A withdrawn key keeps working until the source is read again: `Dir.Interval` after the files change, plus the time the platform takes to change them.
  - Emptying a service's directory doesn't cut the service off, since an update without a key is refused. To withdraw its only key, replace the key, or remove the service from the configuration and restart.
  - A key from `file` or `env` is one key, read at `Boot`. Replacing it takes a restart, and the service and Behemoth have to switch together. Only `dir` allows a replacement without refused calls.
  - A `Dir` built by `secretsource.Decode` logs no failed read. A directory that can't be read would leave a withdrawn key working with nothing in the log.
  - Adding a service or changing its permissions takes a restart.
  - A service's calls come from its own address, so a per-address rate limit counts all of its users together.
- **Follow-up work:** in this order:
  1. Grants that list permissions, the service caller, and the new credential kind.
  2. The settings, the keys, the watch, and `secret generate -service`. After it, a `Dir` built by `secretsource.Decode` also logs each failed read.
  3. Introspection, the first flow that requires a service's permission.
  4. Docs: an API page for services, and `docs/internal/plans/caller.md`, where services and partial grants are then built.

## Invariants

- Within Behemoth, only package `auth` builds a service caller, as with a signed-in one. Otherwise a middleware could give itself permissions. `TestOnlyAuthBuildsSignedInCallers` checks Behemoth's own code. An application's code could build one, and is trusted anyway, since it runs in the same process.
- A service's grant never holds a self-service permission. If it did, a flow could act on an account that doesn't exist.
- A value in the form of a service key is never looked up as a session, and never appears in a log line or an error.
- The prefix and the length of a key don't change. Deployed keys depend on them.

## Revisit when

- Keys have to be created or withdrawn at runtime, for example one per customer. A table of keys would then join the configured ones.
- A deployment can't let a secret travel in requests. Add platform tokens or mutual TLS then, as another credential kind.
- A service should act for a user, with that user's permissions. That is a delegate, which `docs/internal/plans/caller.md` describes.

## References

- `core/authenticator.go`: `Credential` and `Authenticator`
- `auth/authenticator.go` and `auth/access.go`: the authenticator and the permission checks
- `identity/identity.go`: the caller, its principal, and its grant
- `httpapi/authenticate.go` and `httpapi/token_carrier.go`: where a request's credential is read
- [ADR-0006](0006-requiring-declared-permissions.md): permissions and partial grants
- [ADR-0015](0015-reading-secrets-from-files-or-the-environment.md): the secret sources
- [ADR-0017](0017-posting-mail-and-sms-as-signed-webhooks.md): signed requests in the other direction
- [`../plans/caller.md`](../plans/caller.md): principals and delegates
- [`../plans/session_tokens.md`](../plans/session_tokens.md): introspection next to session tokens
- [RFC 6750](https://www.rfc-editor.org/rfc/rfc6750): bearer tokens in the `Authorization` header
