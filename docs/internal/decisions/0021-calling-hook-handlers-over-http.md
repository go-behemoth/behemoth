# 0021. Call hook handlers in other processes over HTTP, and deliver events from an outbox

- **Status:** Accepted
- **Date:** 2026-12-23
- **Affects:** `plugins/webhooks` (new), `webhook` (`Poster`), `core` (an optional plugin interface), `engine` (`Boot`, `Instance.Close`), and `service` (the plugin's factory)

## Context and problem

A hook handler is a Go function. A plugin registers it, or the application does through `BootConfig.Hooks`. The standalone service has no application code, so its operator can't refuse a sign-up, add a claim to a session token, or tell another system that a user was created. The only way today is a custom build of the service with a plugin written in Go.

A handler does one of two jobs, and they need different things from a network:

- A handler on a before point decides. The operation waits for its answer, which can change the payload or stop the operation.
- A handler on an after or failed point reacts. The operation doesn't need its answer, and the handler must not miss what happened.

These facts about the current code limit the design:

- The `data.user.before*` and `data.user.after*` points run inside the write's database transaction. The flow points (`auth.*`, `token.*`) run outside any transaction, and so do `data.user.created`, `data.user.updated`, and `data.user.deleted`, which fire after the commit.
- Payloads and results hold credentials. `auth.signUp.before` and `auth.signIn.before` carry the plaintext password, and the result of `auth.signIn.after` carries the raw session token.
- `webhook.Poster` ([ADR-0017](0017-posting-mail-and-sms-as-signed-webhooks.md)) signs and posts a body. It gives every call a new `webhook-id`, and it doesn't return the answer.
- No plugin starts background work, and the instance has no way to stop a plugin's.

## Decision drivers

In priority order:

1. No password, session token, or other credential leaves the process in a callout or an event.
2. A receiver's refusal stops the operation. When a receiver doesn't answer, the operator's setting decides what happens, and the default refuses.
3. The event of a user write is delivered if the write commits, and never if it rolls back. A crash or a receiver that is down doesn't lose it.
4. No network call runs inside a database transaction.
5. A handler can be written in any language, and the operator deploys it without rebuilding Behemoth.
6. It works on every database Behemoth supports, with several replicas, and with no further infrastructure.
7. A library application can use it too.

## Options considered

### How code outside the binary handles a hook

- *An HTTP request to a URL.* Ory Kratos, ZITADEL's Actions v2, Supabase Auth, and Kubernetes admission webhooks do this. The handler is isolated from the server and can use any language. Each call adds a round trip, and the receiver can be down.
- *A message broker,* such as Kafka or NATS. Authula publishes its events to one of several. Many consumers can read an event. A broker can't answer a before point, and it is one more system to run, against driver 6.
- *Scripts in an embedded engine.* PocketBase runs JavaScript in goja. There is no round trip and no receiver to run. The script's API, its limits, and its sandbox become Behemoth's to maintain. ZITADEL's Actions v1 used goja too. ZITADEL is retiring it for HTTP calls, and names the shared memory, the limits of the process, and the single language as reasons.
- *Rules in an expression language (CEL),* as in Kubernetes' validating admission policies. They are fast, run in the process, and fit a check such as an email's domain. They can't call another system, so they can't replace a handler that does.
- *Functions in the database.* Supabase Auth offers them next to HTTP. They are written for one database, against driver 6.
- *WebAssembly modules,* which Traefik loads. They are sandboxed and can be written in several languages. The operator needs a toolchain that compiles to WebAssembly, and Behemoth has to define and maintain the functions that a module can call.
- *A plugin in a subprocess,* as HashiCorp's `go-plugin` runs one. A crash there leaves the server running. The plugin's binary has to be in the container next to `behemothd`, and Behemoth has to start and supervise the process.
- *Code loaded into the server,* as Keycloak loads JAR files. Go's `plugin` package needs the plugin and the server built with the same toolchain and from the same source of every shared dependency, so each release of Behemoth would mean rebuilding every plugin.

### Which points a callout can answer

- *Every before point.* A callout on `data.user.beforeCreate` would hold a transaction, and its locks, open during a network call. Fails driver 4.
- *The before points of flows.*

### How a receiver refuses

- *With a 4xx status,* as with Ory Kratos. A wrong path answers 404 and a proxy in front of the receiver answers 403, and both would look like a decision.
- *With a 200 and a body that says so.* Every other answer is a failure of the call.

### How credentials are kept out

- *Marshal the payload or the result, and redact by key.* A result struct would send whatever fields it has, and a field added later would leave the process without anyone deciding that it should.
- *Redact payloads by key, and build events from listed fields.* A payload is a map that holds the request's own fields, so no list can cover it. A result has a known type, so its event can name each field.

### How an event reaches its receiver

- *Post it when the point fires.* The request waits for the receiver, and an event is lost when the receiver is down. Fails driver 3.
- *Post it from a queue in memory.* The request doesn't wait. A crash loses the queue.
- *Write it to an outbox table and post it from there.* The row of a user write joins the write's transaction. It costs a table, an insert per event, and a sender.

### How replicas share the outbox

- *Elect one sender.* It needs a lock that outlives a crash, on every database.
- *`SELECT ... FOR UPDATE SKIP LOCKED`.* SQLite and MongoDB don't have it, and neither does the `Database` interface.
- *Claim each row with a guarded update.* `Database.UpdateOne` checks its condition in the write on every adapter, so one replica wins.

### Who runs the sender

- *The plugin starts it in `Init` and gets a `Close` method.* `Boot` calls `Init` under `BootConfig.CheckOnly` too, so a check of the configuration would start to deliver events. Each plugin would write its own start and stop.
- *The plugin offers a method that runs until its context ends, and `Boot` starts it,* as `Boot` does with the secret watch and the purges.

## Decision

Chosen - an ordinary plugin, `webhooks`, that sends before points to a URL as synchronous callouts, and delivers after and failed points as events from an outbox table. Both are signed as Standard Webhooks.

```yaml
plugins:
  webhooks:
    callouts:
      - point: auth.signUp.before
        url: https://hooks.example.com/sign-up
        secret: { file: /run/secrets/hooks }
        timeout: 5s
        on_failure: refuse
    events:
      crm:
        url: https://crm.example.com/behemoth
        secret: { file: /run/secrets/crm }
        points: [data.user.created, data.user.deleted, auth.signIn.failed]
```

### Callouts

A callout is a handler on a before point. Callouts on one point run in the order of the list, and the first refusal ends the chain. Their priority is low, so a handler in the process with a normal priority refuses first and saves the call.

The request has the envelope of ADR-0017, with the point as its `type`. Its `data` holds:

- `payload`: the point's payload without its credentials
- `redacted`: the names of the keys that were left out
- `caller`: the caller's type and ID, IP address, and user agent. `AuditConfig.OmitIPAndAgent` doesn't remove the last two, since a fraud check needs them.

The receiver answers with status 200 and one of these bodies:

```json
{ "action": "continue" }
{ "action": "continue", "payload": { "firstname": "Ada" } }
{ "action": "reject", "code": "disposable_email", "message": "Use another email address." }
```

A returned payload is merged into the original:

- A key it holds replaces the original value, and every other key stays.
- An answer that names a redacted key fails the call.
- `requireStepUp` can be turned on and never off, so a receiver can't skip a second factor that a plugin asked for.
- As with a handler in Go, the flow reads back only the keys that `docs/api/hooks.md` lists for the point.

A rejection becomes a `forbidden` error with the receiver's code and message, which the client gets. The code is snake case. The failed point and the audit event record it as [ADR-0001](0001-reporting-a-hook-refusal.md) describes.

Any other answer is a failure: another status, a body that isn't one of the three, a body over 200 KiB, or no answer in time. `on_failure` decides what follows:

- `refuse`, the default: the operation fails with a `503` and the code `hook_unavailable`. It isn't a rejection, so no failed point fires.
- `continue`: the operation goes on with the payload it had.

Both log a warning and count in a metric.

`timeout` bounds the whole callout, 5 seconds by default. Within it, the plugin tries again after a connection error, a 429, or a 503, up to three attempts in all, under the same `webhook-id`.

### Events

An event target names the after and failed points it wants. For each event, the plugin writes one outbox row per target, so a target that is down doesn't delay the others.

When the row is written depends on the point:

- For `data.user.created`, `data.user.updated`, and `data.user.deleted`, the plugin's handler runs on the matching point inside the transaction, such as `data.user.afterCreate`, and writes through `HookContext.Tx`. The row commits or rolls back with the user. Its priority is the lowest, so it runs after the handlers that can still fail the write.
- For every other point, the handler writes the row after the operation. A crash between the two loses the event, and a failed insert is logged and loses it too.

An event's `data` is built from listed fields:

| Result | Fields |
| --- | --- |
| a user | the public view of the row, and for an update the names of the changed columns |
| a session | its ID, user ID, state, expiry, and the reason it was revoked |
| a token | its ID, kind, subject, and expiry |
| a sign-in | the user, the session, and the method |
| a failure | its code, the code of its cause, its subject, and its metadata without credentials |
| any other result | the type and ID of its subject (`core.AuditSubject`) |

No event carries the caller's IP address or user agent, because its row is stored.

### The outbox

The plugin declares the table, so the migrations create it like any plugin's table. A row holds its ID, the target, the point, the body, the number of attempts, the time of the next attempt, and when it was created.

- The row's ID is the `webhook-id` of every attempt. A receiver may get an event more than once, and drops the second by this ID. Events can arrive out of order.
- A sender claims a due row with an update guarded by the number of attempts. The same update counts the attempt and moves the next one ahead by a lease longer than the request's timeout. The row of a sender that crashed becomes due again when the lease ends.
- The request is signed when it is sent, with the current time and the current versions of the secret.
- A `2xx` answer deletes the row. After any other, the row waits for its next attempt: 10 attempts over about three days, on the example schedule of the Standard Webhooks specification, with jitter.
- After the last attempt, the failure is logged as an error and counted, and the row stays for an operator to look at. The sender deletes any row older than 7 days.
- A replica leaves the rows of a target that its configuration doesn't have. During a rolling update, another replica may know it.

### The sender

A new optional interface in `core` lets a plugin offer background work as a method that runs until its context ends. `Boot` starts it once everything else has succeeded, and starts nothing under `CheckOnly`. `Instance.Close` ends the context, waits for the method to return, and names the plugin if it didn't return in time.

The sender posts up to 8 events at once to each target, and a slow target doesn't delay another. It polls the table every 5 seconds. A commit in its own process wakes it earlier.

### Checks at start

`Boot` fails on:

- a point that nobody declared
- a callout on an after or failed point, and an event on a before point
- a callout on a `data.` point, because those run inside a transaction
- an event on `data.user.afterCreate`, `afterUpdate`, or `afterDelete`, with an error that names the committed point to use
- a URL that `outbound.CheckURL` refuses
- a missing or malformed secret

## Rationale

HTTP is the one option that meets driver 5 for both jobs: it can answer a before point, and the operator deploys a receiver like any other service. ZITADEL is the closest precedent. It is written in Go, it shipped embedded scripts first, and it replaced them with HTTP calls. Behemoth also has the parts already: the client, the signature, and the secret sources.

The other options lose on these points:

- A broker can only carry events. With the outbox in place, it could become a second kind of target.
- Scripts and WebAssembly avoid the round trip. In return, Behemoth would maintain a runtime and an API for it, for handlers that mostly call another system anyway.
- CEL suits simple rules and can be added next to callouts. It doesn't replace them.
- Database functions need one version per database.
- Subprocesses and loaded code both put the operator's binary into Behemoth's container. A custom build of the service does that already, with the compiler checking the plugin against Behemoth.

Refusing by default meets driver 2. An operator adds a callout to enforce something, and a check that is skipped whenever its receiver is down doesn't enforce it. Kubernetes has the same default for its admission webhooks. The setting is per callout, so one that only enriches a payload can use `continue`.

Leaving out the credentials meets driver 1, and it costs the receiver any check of the password itself. A handler in Go can still make one.

The outbox meets drivers 3 and 4 with the database that every deployment has. Only user writes get the full guarantee, because only their points offer the transaction. Giving the flows the same guarantee would mean a transaction around each flow, session and token writes included.

A guarded update to claim rows meets driver 6. Two senders that see the same row cost one failed update.

Letting `Boot` start the sender keeps one owner for all background work, and a `Boot` that fails or only checks starts none.

## Consequences

- **Gains:**
  - An operator of the service can refuse, change, and observe operations with a receiver in any language.
  - Other systems follow the life of a user from events, without reading the `users` table.
  - A plugin can have background work that `Boot` starts and `Close` stops.
- **Costs and risks:**
  - A callout adds its receiver's response time to the operation, up to its timeout. Several callouts on one point add up.
  - With `refuse`, a receiver that is down stops the operation for everyone. On `auth.signOut.before`, users can't sign out.
  - A receiver that can change a payload is trusted. On `auth.signUp.before`, it can change the email address.
  - Redaction of payloads goes by the names of the keys. A password that a client sends as `pw` reaches the receiver. An option adds names to the list.
  - The telemetry redactor doesn't look inside lists, so a password in a list of a request's own fields would pass. Its fix comes before the plugin.
  - Events of flows can be lost in a crash. The API docs have to say which events have the full guarantee.
  - Each event costs an insert per target. `auth.signIn.failed` fires on every wrong password, so an attack fills the table as fast as the rate limits let it.
  - The outbox holds personal data, such as an email address, until the event is delivered or 7 days old, even after the user is deleted.
  - The bodies are a contract, as in ADR-0017.
  - The API docs use `webhooks` as the name of an example plugin in a custom build, and need another name there.
- **Follow-up work:** in this order:
  1. `webhook.Poster`: post under a given ID, and return the answer.
  2. Redaction that looks inside lists, shared by the plugin and the telemetry redactor.
  3. The plugin with its options and callouts, and its factory in `service.Builtin`.
  4. The optional interface in `core`, and its start and stop in `engine`.
  5. The outbox table and the sender, with a contract test of the claim on every database.
  6. The events.
  7. Docs: an API page for operators and authors of receivers, the hooks pages, *What is started can be stopped* in the guidelines, and the CHANGELOG.
- **Not part of this:** a broker as a target, CEL rules, and a command that sends a failed event again.

## Invariants

- No body, log line, or error of the plugin holds a credential from a payload or a result. A test sends each kind of result and checks the body.
- No callout runs inside a database transaction. It would hold locks for as long as the receiver takes.
- An event of a user write is written through `HookContext.Tx`. Through any other connection, it would survive a rollback.
- `webhook-id` stays the same for every attempt of one callout or one event.
- A field joins an event only when it is added to the list for its type.

## Revisit when

- Events have to reach several consumers that Behemoth can't name in its configuration, or in order. Add a broker as a target then.
- Operators run receivers only for simple rules. Add CEL then.
- Lost events of flows cause trouble in practice. The flows would then need a transaction to write the event in.
- The outbox's inserts or its polling show up in the load tests.
- A receiver has to see a password, for example to move users from another system at their first sign-in.

## References

- `core/plugins.go`: `HookContext`, the handler types, and the plugin interface
- `dispatch/dispatcher.go` and `dispatch/datahooks.go`: how each point is dispatched, and which ones run in a transaction
- `storage.go`: the guarantee of `Database.UpdateOne`
- `webhook/poster.go` and `telemetry/redact.go`: the signed post, and the redaction by key
- `engine/instance.go`: the work that `Close` stops
- [ADR-0001](0001-reporting-a-hook-refusal.md): how a refusal is reported
- [ADR-0013](0013-building-plugins-from-a-configuration-file.md): plugin options as data
- [ADR-0015](0015-reading-secrets-from-files-or-the-environment.md): the secret sources
- [ADR-0017](0017-posting-mail-and-sms-as-signed-webhooks.md): the envelope and the signature
- Standard Webhooks, [the specification](https://github.com/standard-webhooks/standard-webhooks/blob/main/spec/standard-webhooks.md): the retry schedule
- ZITADEL, [Migrate from Actions v1 to v2](https://zitadel.com/docs/guides/integrate/actions/migrate-from-v1)
- Ory, [webhooks](https://www.ory.com/docs/guides/integrate-with-ory-cloud-through-webhooks), and Supabase, [Auth Hooks](https://supabase.com/docs/guides/auth/auth-hooks)
- Kubernetes, [admission webhooks](https://kubernetes.io/docs/reference/access-authn-authz/extensible-admission-controllers/) and [validating admission policies](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/)
- [Authula](https://github.com/Authula/authula), read at commit ce2b3c0
- [PocketBase's JavaScript hooks](https://pocketbase.io/docs/js-overview/), [Traefik's plugins](https://doc.traefik.io/traefik/extend/extend-traefik/), [HashiCorp's `go-plugin`](https://github.com/hashicorp/go-plugin), and [Go's `plugin` package](https://pkg.go.dev/plugin)
