# Mailer

This document explains how plugins send messages: the `Mailer` on the `AuthContext`, the application's `MailSender` behind it, and the background pool that `SendAsync` uses.

The code lives in:

- `core/mail.go`: `MailMessage`, `MailKind`, `MailSender`, `MailConfig`, the `Mailer` interface
- `messaging/mailer.go`: `DefaultMailer`
- `messaging/post.go`: `MailPoster` and `SMSPoster`, the senders that need no application code
- `engine/init.go`: `Boot` builds it from `BootConfig.Mail`

---

## Two layers

| Layer | Who writes it | What it does |
| --- | --- | --- |
| `MailSender` | the application, or `MailPoster` | delivers one message: SMTP, a provider's API, its own queue |
| `Mailer` | core (`DefaultMailer`) | what plugins call. It adds the choice between waiting and not waiting, a metric, and the log line of a background failure |

A plugin never sees the sender. It builds a `MailMessage` and calls `ac.Mailer.Send` or `ac.Mailer.SendAsync`. This is the same split as hooks: plugins call the dispatcher and never see the handlers behind it.

`Boot` always sets `AuthContext.Mailer`, with or without a sender. `Configured()` says which, and a plugin that can't work without one returns a configuration error from `Init`.

## `Send` and `SendAsync`

```go
err := ac.Mailer.Send(ctx, msg)      // calls the sender, returns its error
err  = ac.Mailer.SendAsync(ctx, msg) // queues, returns; the error means "not queued"
```

The plugin chooses per operation, by what a failed send costs:

| Plugin | Call | Why |
| --- | --- | --- |
| `magiclink`, default | `SendAsync` | the sender's speed then does not show in the response time, which would tell a known email from an unknown one. A lost message costs a retry |
| `magiclink`, with `WaitForSend` | `Send` | a link that was not sent is revoked and the failed point fires with `send_failed` |
| `emailverification`, its links | `SendAsync` | the send is triggered by a sign-up or a profile update, which should not wait for a mail provider. A lost message costs a retry, and a repeated send is harmless |
| `emailpassword`, a password reset link, default | `SendAsync` | as for a magic link |
| `emailpassword`, the notice that a password was reset | `SendAsync` | the password is already set, so there is nothing to undo when the notice fails |
| `emailpassword`, with `Reset.WaitForSend` | `Send` | a link that was not sent is revoked and the failed point fires with `send_failed` |
| `emailverification`, the notice of an email change | `Send` | the notice is what lets the owner stop a change. If it can't be handed over, the request fails and no confirmation link is issued |

### What `SendAsync` does

`SendAsync` does the following:

1. Returns a configuration error when there is no sender, and `ErrMailerClosed` after `Close`.
2. Puts `{context.WithoutCancel(ctx), msg}` on a buffered channel. If the channel is full it counts `dropped` and returns `ErrMailQueueFull` without blocking.
3. On the first call, starts `Workers` goroutines that read the channel.

A worker runs `sender.Send` under `context.WithTimeout(queued.ctx, SendTimeout)`, where `queued.ctx` is the context `SendAsync` was given. It recovers a panic of the sender and treats it as an error. An error is logged at Error under the `mail` component with the message's kind, and counted. The address is left out of the log line.

The worker behaves as follows:

- **The context keeps its values and loses its cancellation.** The request is usually over by the time the worker runs, and its context is canceled then. The values stay so that the log line carries the request ID.
- **The lock is held across the channel send.** `SendAsync` and `Close` take the same mutex, and the send is non-blocking, so a message can't be written to a closed channel.
- **`Close` closes the channel and waits for the workers,** or for its context. Messages already queued are sent. `Instance.Close` closes both queues at shutdown, and a `Boot` that fails closes them before it returns. `Close` is a method of `DefaultMailer` and `DefaultSMS`, not of `core.Mailer` and `core.SMS`: see [Only the instance closes the queues](#only-the-instance-closes-the-queues).
- **A queue with nothing to send is not named.** `pending` counts the messages queued or being sent. `SendAsync` adds one in the same locked section as the channel send, and a worker removes it once the send is counted and logged. When it is zero, `Close` returns nil once the workers have seen the closed channel, without a select on its context. With a context that has already ended, a select would almost always pick the context, because the goroutine waiting for the workers has not run yet. Every call checks `pending`, not only the one that closes the channel.

### What it is not

The pool is a convenience for an application without a queue. It has no retry, no backoff and no persistence: a failed message is logged and gone, and queued messages are lost when the process dies. An application that needs more gives a `MailSender` that enqueues onto its own queue. `Send` and `SendAsync` then both return in the time an enqueue takes.

## The SMS sender

`AuthContext.SMS` (`core.SMS`, `DefaultSMS`) is the same component for text messages: `core.SMSSender` is the application's, `SMSMessage` carries a kind, a number and a code, and a plugin picks `Send` or `SendAsync` per operation. The phone number plugin is its one caller.

Both are thin types over `sendQueue[M]` (`messaging/sendqueue.go`), which holds what this document describes: the direct call, the bounded queue, the workers that start with the first background send, the timeout, the panic recovery, `Close`, and the metric. `DefaultMailer` and `DefaultSMS` each embed one and set its name, its metric and its errors.

| | Mail | SMS |
| --- | --- | --- |
| Config | `BootConfig.Mail` | `BootConfig.SMS` |
| Message | `MailMessage`: a link | `SMSMessage`: a code |
| Metric | `behemoth.mail.sent` | `behemoth.sms.sent` |
| Queue | its own | its own |

The queues are separate so that a slow mail provider does not delay a code that expires in five minutes.

## The senders that post to a URL

`MailPoster` and `SMSPoster` (`messaging/post.go`) are senders for a process without application code. Each turns its message into a JSON body and hands it to a `webhook.Poster`, which signs and posts it. [ADR-0017](../decisions/0017-posting-mail-and-sms-as-signed-webhooks.md) has the design, and [`message-posting.md`](../../api/message-posting.md) documents the request for a receiver's author.

| Piece | Where | Role |
| --- | --- | --- |
| `PostOptions` | `messaging/post.go` | the URL, the secret's source, the timeout, as data. `Validate` makes no I/O |
| `poster` | same | what the two senders share: the public view of the user, and the envelope |
| `envelope`, `mailBody`, `smsBody` | same | the body, as structs with JSON tags, so a renamed Go field can't rename a key |
| `Poster`, `Sign`, `Verify` | `webhook/` | the signature and the delivery. It knows nothing of messages, and [the `webhooks` plugin](../plugins/webhooks.md) sends its requests with it too |

Rules for a change:

- **The body's keys are a contract.** Add a key, and never rename or remove one. `messaging/testdata` holds the body of every kind, and a test compares each with what a receiver gets.
- **A new `MailKind` or `SMSKind` needs a saved body.** The test reads the kinds from the source of `core`, and fails for one without a body. Add the kind to the table in `message-posting.md` too.
- **`Data` and `Metadata` pass through unchanged.** A key that a plugin puts in `Data` is then a key of the body, so write it in snake case.
- **No error holds a part of the message, the URL's query, or the secret.** The queue logs the error of a background send.

The constructors don't load the secret, since they have no context. `CheckSecret` does, and a composition root calls it before `Boot`.

## Metrics

`behemoth.mail.sent{kind, result}`: `sent` and `error` are counted where the sender returns, in both modes. `dropped` is counted in `SendAsync` when the queue is full.

## Tests

| Test | File | Covers |
| --- | --- | --- |
| `TestMailerSendWaits` | `messaging/mailer_test.go` | no sender, the sender's error returned, the metric |
| `TestMailerSendAsync` | same | the send outlives the caller's canceled context, a failure and a panic are logged, a full queue refuses, `Close` drains and then refuses |
| `TestMailPosterPostsEachKind`, `TestSMSPosterPostsEachKind` | `messaging/post_test.go` | each kind `core` declares reaches an HTTPS receiver, signed, with its saved body and without the user's private column |
| `TestPostersKeepCredentialsOutOfErrorsAndLogs` | same | a refused post leaves no token, code, query, or secret in an error, a log line, or a span, although the receiver's answer repeats the message |
| `TestPostersCheckTheSecret`, `TestPostOptionsValidate` | same | a secret or an option that can't work is reported before any message |
| `TestPostedMessagesSignAUserIn` | `tests/messaging/post_test.go` | a magic link and an SMS code, posted by senders configured from a file, sign the user in |
| `TestAReceiverWithAnotherSecretRefusesTheMessages` | same | a receiver tells a wrong signature apart, and the flows report the failed send |
| `TestMagicLinkSendsInBackground` | `tests/plugins/magiclink_test.go` | the request returns while the sender is blocked, and a failed send leaves the link valid |
| `TestPasswordResetSendsInBackground` | `tests/plugins/passwordreset_test.go` | the same for a reset link |
| `TestEmailVerificationAfterSignUp` | `tests/plugins/emailverification_test.go` | a sign-up returns while the sender is blocked |
| `TestCloseWaitsForTheQueuedMessages` | `tests/engine/instance_test.go` | a `Close` whose deadline has passed names a queue with a message not yet sent, and a later `Close` waits for it |
| `TestCloseRightAfterBootNamesNothing` | same | a `Close` whose context has already ended names no queue that never held a message, over 100 runs |
| `TestCloseAfterEverythingStoppedNamesNothing` | same | the same for queues that were emptied, on a later `Close`, over 100 calls |

## Design decisions

### A sender per channel, not one message type

**Context:** The phone number plugin needed to send a code by text message.

**Options considered:**

- *Widen `MailMessage` with a channel and a code, and send everything through `MailSender`.* One interface for the application. A mail has a link and a URL, a text has a code and neither; each sender would switch on the channel and ignore half the fields. Applications usually have different providers for the two.
- *A second sender, `SMSSender`, with its own message.* Two small interfaces. The queue code would exist twice.
- *The second, over a shared generic queue.* Two interfaces, one implementation of background sending.

**Decision:** The third.


### One sender for every plugin

**Context:** The magic link plugin took a `SendLink` callback in its own options. Email verification needed to send too, and so did password reset later.

**Options considered:**

- *A callback per plugin.* No shared surface. Every plugin adds an option to wire, and each defines its own message type.
- *A mailer interface in core with SMTP and provider adapters.* Works out of the box. A large surface that every application replaces with its own provider and templates.
- *One sender the application provides, behind a `Mailer` on the `AuthContext`.* Wired once. Core composes no message: it passes a kind, an address, a link and metadata.

**Decision:** The third. `MailKind` tells the sender which template to use, and a plugin can define its own kind.

**Revisit if:** a plugin needs a channel other than email (SMS codes). `MailMessage` is shaped for a link sent to an address.

### The sender is synchronous; not waiting is the plugin's choice

**Context:** A sender that calls SMTP or a provider's API directly takes hundreds of milliseconds. Called inside a request, it holds the request for that long.

**Options considered:**

- *Synchronous only; tell the application to enqueue.* The simplest contract. The simplest sender is a direct SMTP call, so the common case is the slow one.
- *Always in the background.* No request waits. A failure can't be returned, so the magic link plugin could not revoke a link that was not sent, and an application with a real queue gets a weaker in-memory queue in front of it.
- *A synchronous sender contract, with `Send` and `SendAsync` on the mailer.* The plugin decides per operation whether a failure is worth waiting for.

**Decision:** The third. Whether to wait depends on the operation and not on the application: an idempotent send whose failure costs a retry (email verification) does not wait, and one whose failure the plugin acts on (a magic link by default) does. The magic link plugin exposes the choice as an option because both answers are reasonable there.

**Revisit if:** applications need retries from the built-in pool. That is a job queue, and should be a separate component with storage.

### Only the instance closes the queues

**Context:** `core.Mailer` and `core.SMS` had a `Close`, which stops the queue from taking background sends and waits for the queued ones, and the application called both at shutdown. `Boot` now returns an `engine.Instance`, whose `Close` closes both queues. Every plugin gets the `AuthContext` in `Init`, and with it the same `Close`.

**Options considered:**

- *Keep `Close` on the interfaces.* Nothing changes for callers. Any plugin can stop a queue that every plugin sends through, and from then on every `SendAsync` is refused, the other plugins' too.
- *Take `Close` off the interfaces, and keep it on `DefaultMailer` and `DefaultSMS`.* The instance holds the concrete types and is the only caller, and only the composition root holds the instance. No implementation loses anything: `Boot` always builds the mailer and the SMS sender, and the application can't give its own.
- *Also hide `Close` from the value on the `AuthContext`,* behind a wrapper that has only the interface's methods. A plugin could then not reach `Close` through a type assertion either. It adds a type that guards against code that already holds the store and the database.

**Decision:** The second. The queues serve every plugin, so the instance, which owns what `Boot` started, is what stops them. A plugin that type-asserts the mailer to reach `Close` goes around the contract on purpose. Plugins are trusted code, and the interface says who owns the queues.

**Revisit if:** the application can give `Boot` a mailer or an SMS sender of its own. The instance would then need a way to close it, such as an optional `Close` that it checks for.
