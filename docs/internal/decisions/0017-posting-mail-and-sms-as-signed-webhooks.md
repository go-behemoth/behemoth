# 0017. Post mail and SMS messages to a URL as Standard Webhooks

- **Status:** Proposed
- **Date:** 2026-12-18
- **Affects:** `webhook` (new), `messaging` (two senders), `internal/secretcmd` (`behemoth secret generate`), and later the hooks over the network of the standalone service

## Context and problem

Behemoth writes no text. A plugin that sends a link or a code hands a `core.MailMessage` or a `core.SMSMessage` to the application's sender (`core.MailSender`, `core.SMSSender` in `core/mail.go` and `core/sms.go`), and the sender writes the message and delivers it. The application implements both.

A standalone service has no application code, so it has no sender. A plugin that has to send then fails `Boot`: magic link, email verification, phone number, password reset in `emailpassword`, and the email and SMS methods of two-factor. Step 3b of the standalone service in `docs/plans.md` gives it a sender that needs no code: one that posts the message as JSON to a URL, where a service of the operator's writes and delivers it. Behemoth still writes no text. A sender with SMTP and templates can come later, for a deployment with nothing to receive the post.

The message holds a credential: the token of a link (`MailMessage.Token`, and in `URL`) or a one-time code (`Code`). Whoever can send the receiver a request that looks like Behemoth's can make it mail a link of their choice to any address. Whoever reads a request in transit can sign in as its user. The request has to be authenticated, and it has to travel over TLS.

The receiver is often written in another language than Go, since the service exists for such stacks. Step 5 of the standalone service, hooks over the network, posts signed requests too, and should sign them the same way.

The `outbound` client ([ADR-0003](0003-remote-jwt-verification-and-outbound-calls.md)) already gives every call a timeout, no redirects, a user agent, and bounded reads. The `secretsource` package ([ADR-0015](0015-reading-secrets-from-files-or-the-environment.md)) reads versioned secrets from mounted files or the environment.

## Decision drivers

In priority order:

1. A receiver can tell a request from Behemoth from any other, and a recorded request can't be replayed later.
2. No credential leaves the process except in the body of a request over TLS to the configured URL. No error or log line holds one.
3. A receiver in any language can check a request with a library that already exists.
4. The shared secret can be rotated without a moment in which the receiver refuses Behemoth's requests.
5. The body is a contract: a receiver's code depends on its keys.
6. Step 5 reuses the signing and the delivery.

## Options considered

### How a request is authenticated

- *A static bearer token in a header.* A recorded request can be replayed, and the body isn't covered.
- *Mutual TLS.* It needs a certificate authority and certificates on both sides, and many hosted endpoints can't ask for a client certificate.
- *An HMAC over the body, in a format of Behemoth's own.* Every receiver writes its own check.
- *The Standard Webhooks format (`v1`, HMAC-SHA256).* The id, the timestamp, and the body are signed together, and libraries exist for many languages.
- *The Standard Webhooks asymmetric format (`v2a`, ed25519).* The receiver holds only a public key, so a leak there can't forge requests. Its signed content includes an endpoint id, which the receiver has to be given too.

### Which secret signs

- *A key derived from the master secret,* as the other keys are. The receiver would need the master secret to check it.
- *A secret of its own, from a secret source, shared with the receiver.*

### How a rotation works

- *Sign with the current version only.* The receiver has to switch at the moment the sender does.
- *Sign with every version the source holds,* which the format allows: the header holds several signatures, and a receiver accepts the request when one matches.

### The body

- *The message as Go marshals it.* `User` would carry every column that a plugin contributes to the user's row (`Extension`), public or not, and a renamed Go field would rename a key.
- *An envelope (`type`, `timestamp`, `data`), as Standard Webhooks recommends, with documented snake_case keys, and the user as its public view:* the columns a sign-in response returns.

### Where the signing lives

- *In each sender.* Step 5 would copy it.
- *In a package of its own, with the signed delivery and a check for receivers.*

### What a failed delivery does

- *Retry in the sender.* A send the caller waits for, such as a magic link request, would wait through the retries. The background queue (`sendQueue`) doesn't retry either.
- *Report it as the send's error.* The caller decides, as with any sender today.

## Decision

Chosen - two senders that post the message to a URL in the Standard Webhooks `v1` format, signed with a secret of their own from a secret source, under every version the source holds. A new package, `webhook`, holds the signing, the delivery, and the check for receivers.

The request:

- `POST` to the configured URL, with `Content-Type: application/json`.
- `webhook-id`: `msg_` and 128 random bits in unpadded base64url, a new one for each message. It holds no dot, as the format asks.
- `webhook-timestamp`: the time of the attempt, in seconds since the Unix epoch.
- `webhook-signature`: `v1,` and the standard base64 of HMAC-SHA256 over `<id>.<timestamp>.<body>`, once for each version the source holds, the current one first, separated by spaces.

The secret:

- Each version is a Standard Webhooks secret: `whsec_` and the standard base64 of 24 to 64 random bytes. The HMAC key is the decoded bytes. A version in any other form fails the send, with an error that names the version and not the value.
- The sender loads the source at each send, as the OAuth plugin loads its client secret. A new version in a directory signs from the next send. `CheckSecret` loads it without posting, for a composition root to call before `Boot`, so that a missing secret stops the start.
- `behemoth secret generate -webhook` prints a secret in that form, from 32 random bytes.

The body is the envelope, with `data` holding the message:

```json
{
  "type": "mail.magic_link",
  "timestamp": "2026-12-18T10:15:00Z",
  "data": {
    "kind": "magic_link",
    "to": "ada@example.com",
    "url": "https://app.example.com/auth/magic?token=...",
    "token": "...",
    "code": "",
    "expires_at": "2026-12-18T10:30:00Z",
    "user": { "id": "...", "email": "ada@example.com" },
    "data": {},
    "metadata": {}
  }
}
```

- `type` is `mail.` or `sms.` and the kind, so a receiver routes on it, a plugin's own kind included.
- An SMS has `kind`, `to`, `code`, `expires_at`, `user`, and `metadata`.
- `user` is the public view of the declared schema, the same columns a sign-in response returns. The sender takes the view from the composition root, which builds it from `PreparedApp.Schemas`. A message without a user has `null`.
- A zero `expires_at` is `null`. An empty `url`, `token`, or `code` is an empty string.
- `data` and `metadata` pass through as objects. `metadata` comes from the client, and the receiver's docs say so.

The delivery:

- Through the `outbound` client: a timeout of 15 seconds by default, no redirects, bounded reads of the answer.
- A `2xx` answer is delivered. Any other answer, a redirect included, is the send's error, which names the status and quotes nothing of the body sent.
- No retry. A retry added later sends the same `webhook-id`, so the receiver can drop a duplicate.

The URL:

- `https`, or `http` to `localhost` or a loopback address for development. `Validate` refuses any other, without I/O.

The check for receivers:

- `webhook.Verify` takes the secret's versions, the three headers, the body as received, and the current time. It accepts the request when one signature matches under one version, compared in constant time, and the timestamp is within 5 minutes of the current time. The format names no tolerance, and 5 minutes is the common choice of its libraries.
- It refuses an id that holds a dot. The dots separate the parts of the signed text, so with one in the id, the same text could be split into another id, timestamp, and body, and a piece of `metadata` could pass as a body of its own.
- It doesn't remember ids. A receiver that has to refuse a replay within the 5 minutes keeps the ids it saw, as the format suggests.

## Rationale

The Standard Webhooks format meets drivers 1 and 3. It signs the id and the timestamp with the body, so a captured request can't be replayed outside the tolerance or changed, and a receiver checks it with a library the format's project publishes for many languages. A format of Behemoth's own would be as strong and would leave every receiver writing its check. A bearer token covers neither the body nor a replay. Mutual TLS asks for infrastructure that many receivers can't run.

The format recommends the asymmetric variant. `v1` wins here because the receiver is usually the operator's own service, the secret travels the way the platform delivers every other secret, and the receiver needs no endpoint id. `v2a` stays open if a receiver can't be trusted with a secret.

A secret of its own meets driver 2: the master secret never leaves Behemoth. Signing under every version meets driver 4. During a rotation the operator adds the new version to the source, moves the receiver to it, then removes the old version, and no request fails between the steps.

The envelope and documented keys meet driver 5. The public view keeps the user's private columns, a plugin's included, in the process, as it does for responses, and a receiver sees the same user a client does.

A package of its own meets driver 6. Step 5 signs a different body with the same headers, and its synchronous callouts use the same delivery.

No retry keeps the sender's contract as it is: `Send` returns once the message is delivered or refused. A retry belongs to a queue that outlives the process, which L22 in `docs/ongoing.md` records as missing.

## Consequences

- **Gains:**
  - A service, or a library application, delivers every mail and SMS kind with no code of its own.
  - A receiver checks each request with an existing library, and a rotation of the secret needs no outage.
  - Step 5 has its signing and its delivery.
- **Costs and risks:**
  - The operator runs a receiver that writes and sends the messages. Behemoth ships no templates.
  - The receiver holds a secret that can forge requests to itself. It can't forge anything Behemoth accepts.
  - The body holds the token or the code. A receiver that logs bodies leaks them, and its docs say so.
  - A replay within 5 minutes is refused only by a receiver that keeps ids.
  - A receiver that is down loses the messages sent meanwhile: a send the caller waits for returns the error, and a background send is logged and dropped.
  - Every send loads the secret source, which reads a file or a variable.
  - The body's keys are a contract: a key can be added, and renaming or removing one breaks receivers.
  - A configuration file names a single secret, through `secretsource.Decode` (`file` or `env`). To rotate it without a refused request, the receiver accepts the old and the new secret for a while. Signing under both waits until `Decode` takes a directory, with step 4 of the standalone service. A program can pass a `secretsource.Dir` today.
- **Follow-up work:** in this order:
  1. `webhook`: the secret's form, signing, `Verify`, and the signed delivery over `outbound`, with a known vector from the format's reference libraries.
  2. `behemoth secret generate -webhook`.
  3. The two senders in `messaging`, with options as data and `Validate`.
  4. Tests that receive every `MailKind` and `SMSKind` over TLS and check each request with `Verify`, and a request with a wrong signature.
  5. Docs: `mail.md`, `sms.md`, a page for receivers with the body and the check, the CHANGELOG, and the guideline.

## Invariants

- No error or log line of the senders or of `webhook` holds a token, a code, a secret, or the body.
- A request never follows a redirect: the body would reach a URL nobody configured.
- The body's keys are only added to.
- `webhook-id` is unique per message, and stays the same for every attempt to deliver it.

## Revisit when

- A receiver can't be trusted with a shared secret. Add `v2a` signatures then.
- Messages are lost often enough that a queue that outlives the process is needed (L22).
- A deployment has nothing to receive the post. Build the SMTP sender with templates then.
- The Standard Webhooks format changes `v1`.

## References

- `core/mail.go` and `core/sms.go`: the messages and the sender contracts
- `messaging/sendqueue.go`: the background queue, which doesn't retry
- `outbound/outbound.go`: the client of every outbound call
- `schema/public_view.go`: the public view of a row
- [ADR-0003](0003-remote-jwt-verification-and-outbound-calls.md): one client for outbound calls
- [ADR-0015](0015-reading-secrets-from-files-or-the-environment.md): the secret sources and `Decode`
- `docs/plans.md`: step 3b and step 5 of the standalone service
- Standard Webhooks, [the specification](https://github.com/standard-webhooks/standard-webhooks/blob/main/spec/standard-webhooks.md), version 1.0.0: the headers, the signed content, the secret's form, and several signatures for a rotation
