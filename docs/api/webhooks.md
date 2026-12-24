# Webhooks

The `webhooks` plugin sends hook points to your own services over HTTP, so you can write a hook handler in any language and deploy it on its own. It works in an application that imports Behemoth and in [the service](service.md), which has no code of yours in its process.

Experimental: the options and the request bodies can still change.

A **callout** is a handler on a before point. Behemoth posts the point's payload to your URL and waits for the answer. Your service, the **receiver**, lets the operation go on, changes its payload, or rejects it.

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

The plugin adds one table, `webhook_outbox`. Generate and apply a migration after you add the plugin. On MongoDB, run `EnsureIndexes`. The table holds events, which are the after and failed points sent to a service of yours. Events aren't built yet: nothing writes a row, and a target in the `events` option gets nothing. Callouts don't use the table.

`behemoth secret generate -webhook` prints a secret to sign with. The receiver holds the same secret. Don't use the master secret for it.

| Option | File key | Default | Meaning |
| --- | --- | --- | --- |
| `Callouts` | `callouts` | none | the callouts, in the order they run |
| `Events` | `events` | none | the targets of events, by name, each with a `url` and a `secret`. Nothing is sent to them yet |
| `RedactKeys` | `redact_keys` | none | more keys whose values are [left out of a request](#what-is-left-out) |

Each callout has these options:

| Option | File key | Default | Meaning |
| --- | --- | --- | --- |
| `Point` | `point` | required | the before point |
| `URL` | `url` | required | where to post. It is `https`, or `http` to a loopback address. Behemoth logs its host and path, so keep secrets out of them |
| `Secret` | `secret` | required | the [source](secrets.md) of the signing secret: `file`, `dir`, or `env` in a file |
| `Timeout` | `timeout` | `5s` | how long the callout may take, with all its attempts |
| `OnFailure` | `on_failure` | `refuse` | [what happens when the callout fails](#when-a-callout-fails): `refuse` or `continue` |

`Boot` fails when a point isn't declared or isn't a before point, and when a secret can't be loaded. It doesn't call the receiver.

A callout can't be on a point that starts with `data.`. Those points run inside a database transaction, which would stay open while Behemoth waits. Use the before point of the flow, such as `auth.signUp.before`.

## The request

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

The request is signed in the Standard Webhooks format. Check the signature before you read the body. [Write the receiver](message-posting.md#write-the-receiver) shows how, in JavaScript and in Go.

### What is left out

Behemoth leaves credentials out of a request, and recognizes them by their keys. It leaves out the value of a key that is, or ends with, `password`, `token`, `secret`, `hash`, `cookie`, or `authorization`, in any case. This also holds for a key inside another value, which `redacted` names by its path, such as `device[0].password`.

A credential under another name, such as `pin`, does reach the receiver. Add such names to `RedactKeys`. A CAPTCHA answer sent as `captcha_token` is left out too. If the receiver checks it, send it under another name, such as `captcha`.

## The answer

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

Several callouts can be on one point. They run in the order of the list, each with the payload that the one before it left. The first rejection ends the chain. Handlers in the process with a normal priority run before the callouts.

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
