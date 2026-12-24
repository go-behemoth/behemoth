# Webhooks

The `webhooks` plugin sends hook points to your own services over HTTP, so you can write a hook handler in any language and deploy it on its own. It works in an application that imports Behemoth and in [the service](service.md), which has no code of yours in its process.

Experimental: the options and the request bodies can still change.

The plugin sends two kinds of request to a service of yours, the **receiver**:

- A **callout** is a handler on a before point. Behemoth posts the point's payload and waits for the answer. The receiver lets the operation go on, changes its payload, or rejects it.
- An **event** says that something has happened: an after or a failed point fired. No operation waits for it. Behemoth stores the event and sends it again until the receiver has it, for about three days.

[Hooks](hooks.md) explains the points, and what each one carries.

## Set up a callout

In a configuration file:

```yaml
plugins:
  webhooks:
    callouts:
      - point: auth.signUp.before
        url: https://hooks.example.com/sign-up
        secret: { file: /run/secrets/hooks }
        timeout: 5s
        on_failure: refuse
```

In code, pass the plugin to `engine.Prepare` with your other plugins:

```go
webhooks.New(webhooks.Options{
	Callouts: []webhooks.Callout{{
		Point:  hooks.HookSignUpBefore,
		URL:    "https://hooks.example.com/sign-up",
		Secret: secretsource.File{Path: "/run/secrets/hooks"},
	}},
})
```

## Send events

Name each service that gets events, and the points it wants:

```yaml
plugins:
  webhooks:
    events:
      crm:
        url: https://crm.example.com/behemoth
        secret: { file: /run/secrets/crm }
        points: [data.user.created, data.user.deleted, auth.signIn.failed]
```

In code:

```go
webhooks.New(webhooks.Options{
	Events: map[string]webhooks.EventTarget{"crm": {
		URL:    "https://crm.example.com/behemoth",
		Secret: secretsource.File{Path: "/run/secrets/crm"},
		Points: []core.HookPoint{hooks.HookUserCreated, hooks.HookUserDeleted, hooks.HookSignInFailed},
	}},
})
```

The events wait in the table `webhook_outbox`. Generate and apply a migration after you add the plugin. On MongoDB, run `EnsureIndexes`. Callouts don't use the table.

On SQLite, open the database with `_txlock=immediate`. Behemoth sends events in the background and writes to the table as it does so. Without that setting, a request at the same moment can fail with "database is locked".

## Options

`behemoth secret generate -webhook` prints a secret to sign with. The receiver holds the same secret. Don't use the master secret for it.

| Option | File key | Default | Meaning |
| --- | --- | --- | --- |
| `Callouts` | `callouts` | none | the callouts, in the order they run |
| `Events` | `events` | none | the targets of events, by name, each with a `URL`, a `Secret`, and its `Points` |
| `RedactKeys` | `redact_keys` | none | more keys whose values are [left out of a request](#what-is-left-out) |

Each callout has these options:

| Option | File key | Default | Meaning |
| --- | --- | --- | --- |
| `Point` | `point` | required | the before point |
| `URL` | `url` | required | where to post. It is `https`, or `http` to a loopback address. Behemoth logs its host and path, so keep secrets out of them |
| `Secret` | `secret` | required | the [source](secrets.md) of the signing secret: `file`, `dir`, or `env` in a file |
| `Timeout` | `timeout` | `5s` | how long the callout may take, with all its attempts |
| `OnFailure` | `on_failure` | `refuse` | [what happens when the callout fails](#when-a-callout-fails): `refuse` or `continue` |

Each target of events has a name of up to 64 lowercase letters, digits, hyphens, and underscores. Events that wait are stored under the name, so a target that you rename doesn't get the ones stored before. A target has these options:

| Option | File key | Default | Meaning |
| --- | --- | --- | --- |
| `URL` | `url` | required | where to post, under the same rules as a callout's |
| `Secret` | `secret` | required | the source of the signing secret, as for a callout |
| `Points` | `points` | required | the after and failed points whose events the target gets |

`Boot` doesn't call a receiver. It fails in these cases:

- A point isn't declared.
- A callout isn't on a before point, or an event is on one.
- A secret can't be loaded.
- There is a target for events, and the table `webhook_outbox` doesn't exist.

A callout can't be on a point that starts with `data.`. Those points run inside a database transaction, which would stay open while Behemoth waits. Use the before point of the flow, such as `auth.signUp.before`.

For events of users, use `data.user.created`, `data.user.updated`, and `data.user.deleted`. An event can't be on `data.user.afterCreate`, `data.user.afterUpdate`, or `data.user.afterDelete`, which fire before the change has committed.

### Reach a receiver in a container

Plain `http` works only to a loopback address, such as `http://127.0.0.1:3000`. A receiver in a container of its own has another address, so it needs one of these:

- `https`, with a certificate that the container running Behemoth trusts.
- The network of the container that runs Behemoth, where it can listen on `127.0.0.1`. In Docker Compose, set `network_mode: service:SERVICE` on the receiver, where `SERVICE` is the name of the Compose service that runs Behemoth. On Kubernetes, run the receiver as a second container in the same pod.

[`examples/service`](../../examples/service) does the second under Docker Compose.

### Rotate the signing secret

Behemoth loads the secret again for each request, and signs under every version that a directory (`dir`) holds. [Rotate the signing secret](message-posting.md#rotate-the-signing-secret) has the steps. An event that waited is signed with the secret as it is when the event is sent.

## The request of a callout

Behemoth sends a `POST` with a JSON body:

```json
{
  "type": "auth.signUp.before",
  "timestamp": "2026-12-23T10:15:00.123456Z",
  "data": {
    "payload": { "email": "ada@example.com", "firstname": "Ada" },
    "redacted": ["password"],
    "caller": { "type": "anonymous", "id": "", "ip_address": "203.0.113.7", "user_agent": "Mozilla/5.0" }
  }
}
```

- `type`: the hook point.
- `payload`: the point's payload. The [hook point reference](hooks.md#hook-point-reference) lists the keys of each point.
- `redacted`: the names of what was left out of the payload.
- `caller`: who the operation runs for. `type` is `anonymous`, `user`, `service`, or `system`. The request has the address and the user agent even when `AuditConfig.OmitIPAndAgent` keeps them out of the audit log. They are empty when the operation didn't come from a request.

The request is signed in the Standard Webhooks format. Check the signature before you read the body. [Write the receiver](message-posting.md#write-the-receiver) shows how, in JavaScript and in Go. The receiver in [`examples/service`](../../examples/service/receiver/receiver.mjs) answers a callout and takes an event. It is one JavaScript file without packages.

### What is left out

Behemoth leaves credentials out of a request, and recognizes them by their keys. It leaves out the value of a key that is, or ends with, `password`, `token`, `secret`, `hash`, `cookie`, or `authorization`, in any case. This also holds for a key inside another value, which `redacted` names by its path, such as `device[0].password`.

A credential under another name, such as `pin`, does reach the receiver. Add such names to `RedactKeys`. A CAPTCHA answer sent as `captcha_token` is left out too. If the receiver checks it, send it under another name, such as `captcha`.

## The answer to a callout

Answer with status `200` and one of these bodies.

To let the operation go on:

```json
{ "action": "continue" }
```

To change the payload:

```json
{ "action": "continue", "payload": { "firstname": "Ada" } }
```

To reject the operation:

```json
{ "action": "reject", "code": "disposable_email", "message": "Use another email address." }
```

A changed payload follows these rules:

- A key you return replaces that key's value, or adds it. Every other key stays as it was, so return only what you change.
- You can't return a key that names a credential, or a value that something was left out of. The callout fails.
- Behemoth uses only the changes that a Go handler on the point could make. The hook point reference says which keys each point reads back.
- On `auth.signIn.credentialsVerified`, `"requireStepUp": true` asks for a second factor. `false` doesn't turn off one that a plugin asked for.

A rejection reaches the client as a `403` with your `message` and `code`. The code is in snake case, with up to 64 characters. The operation's failed point fires with the code `rejected_by_hook`, as for a handler in the process.

Several callouts can be on one point. They run in the order of the list, each with the payload that the one before it left. The first rejection ends the chain. The user waits for all of them, so their times add up. Handlers in the process with a normal priority run before the callouts.

## When a callout fails

Any other answer is a failure:

- a status other than `200`, a redirect or a `4xx` included
- a body that isn't one of the three above, or that has a key they don't have
- a body over 200 KiB
- no answer within the timeout

`OnFailure` decides what happens to the operation:

- `refuse`: Behemoth refuses the operation with a `503` and the code `hook_unavailable`. The failed point doesn't fire, because nobody rejected the operation.
- `continue`: the operation goes on with the payload it had. Use it for a callout that only adds data, since a check with `continue` is skipped while its receiver is down.

With `refuse`, a receiver that is down stops the operation for everyone. On `auth.signOut.before`, users then can't sign out.

After a connection error, a `429`, or a `503`, Behemoth sends the request again, up to three times in all and within the timeout. Every attempt has the same `webhook-id`, so a receiver that isn't safe to repeat can recognize one it has handled.

Behemoth logs each failed callout as a warning, with the point, the URL without its query, and the number of attempts. The metric `behemoth.webhook.callouts` counts callouts by `point` and `result`: `continue`, `reject`, or `error`.

## The request of an event

Behemoth sends a `POST` with a JSON body, signed like a callout:

```json
{
  "type": "data.user.updated",
  "timestamp": "2026-12-24T10:15:00.123456Z",
  "data": {
    "user": { "id": "5b0c...", "email": "ada@example.com", "firstname": "Ada" },
    "changed": ["firstname"]
  }
}
```

The example shows a few of the user's columns. `type` is the hook point, and `timestamp` is when it fired. The keys of `data` depend on what the point is about:

| The point is about | Keys of `data` |
| --- | --- |
| a user, such as `data.user.created`, `auth.signUp.after`, and `auth.passwordReset.after` | `user`: the public columns of the user. `data.user.updated` adds `changed`, the names of the changed columns |
| a session, such as `auth.session.afterRevoke` | `session`: its `id`, `user_id`, `state`, `expires_at`, and `revoked_reason` |
| a token, such as `token.afterIssue` | `token`: its `id`, `kind`, `subject`, and `expires_at`, never the token itself |
| a sign-in, such as `auth.signIn.after` | `user`, `session`, and `method`, the name of the plugin that signed the user in |
| a failure, such as `auth.signIn.failed` | `code`, `cause_code`, `subject`, and `metadata` |
| anything else, such as `auth.signOut.after` | `subject`: the `type` and `id` of what the operation was about, usually `users` and the user's ID. It is `null` when nothing is known |

`changed` also names private columns, such as one that your application added. Their values are never sent.

`auth.signIn.after` also fires when the user still has to give a second factor. The session's `state` is then `pending`, and not `active`. `auth.twoFactor.afterVerify` fires once the user has given it.

For a failure, `code` says why the operation failed, and `cause_code` is the code of the error behind it, such as the one a callout rejected with. `metadata` says what was tried when there is no user to name, such as the email address or the phone number of a sign-in.

An event holds no credential. Behemoth leaves a credential out of `metadata` [by its key](#what-is-left-out), as it does for a callout. An event doesn't have the caller's address or user agent either, because it is stored.

## How events are delivered

Answer with any `2xx` status once you have the event. The body of the answer doesn't matter. Answer within 15 seconds: store the event first, and work on it later.

After any other answer, or none, Behemoth sends the event again. It makes up to 10 attempts over about three days, and the time between them grows from 5 seconds to a day. After the last one it logs an error, and the target doesn't get the event. A target that is down doesn't delay the others.

A receiver can get the same event twice, for example when its answer is lost. Both requests have the same `webhook-id`. Keep the IDs of the events you have handled for a week, and skip an event whose ID you know.

Events can arrive out of order, because one that is sent again comes after newer ones. Compare the `timestamp` in the body before you overwrite newer data. The header `webhook-timestamp` has the time of the attempt instead.

A crash of Behemoth can lose some events:

- The event of a created, updated, or deleted user is stored in the same transaction as the change, so it isn't lost.
- Any other event is stored after its operation. A crash between the two loses it. It is also lost when the database fails at that moment, which Behemoth logs as an error.

Every replica sends events, and each event is sent by one of them at a time. When Behemoth stops, a request in progress gets 5 more seconds. An event that wasn't delivered by then is sent by another replica, or after the next start.

## Watch the events

The metric `behemoth.webhook.deliveries` counts the attempts by `target` and `result`: `delivered`, `retry`, or `failed`. The log has these lines, each with the `target`, the `point`, the `webhook_id`, and the number of the `attempt`:

- `webhook event not delivered`, a warning: an attempt failed. `next_attempt_at` is the time of the next one.
- `webhook event given up after its last attempt`, an error: the target doesn't get this event.

With [tracing](telemetry.md#tracing), each attempt is a trace. Its first span, `behemoth.webhook.deliver`, has the same four fields and the `result`, and the spans under it show how long the receiver and the database took. A `result` of `skipped` means that another replica had already taken the event, so there was no attempt. To find every attempt to deliver one event, search for its `webhook_id`, which is the `webhook-id` header that the receiver gets.

A delivered event is deleted from `webhook_outbox` at once. Behemoth deletes the others when they are 7 days old. Until then, an event that was given up has no `next_attempt_at`, and you can list these events:

```sql
SELECT id, target, point, created_at, body FROM webhook_outbox WHERE next_attempt_at IS NULL;
```

These limits apply:

- When you remove or rename a target, the events that wait for its old name aren't sent anymore. Behemoth deletes them when they are 7 days old. It doesn't log or count an event that it deletes this way.
- The table holds personal data, such as email addresses. A stored event stays for up to 7 days, also after its user was deleted.
- Each event is a row for each target that wants it. `auth.signIn.failed` fires for every wrong password that the [rate limits](hooks.md#rate-limits-on-hook-points) let through, so a password-guessing attack adds a row for each guess.
