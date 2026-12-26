# 0033. Send links and codes through the application's senders

- **Status:** Proposed
- **Date:** 2026-12-26. Each decision was made earlier, when its component was built.
- **Affects:** `messaging`, `core`, `auth`, `plugins/emailpassword`, `plugins/magiclink`, `plugins/phonenumber`, `plugins/emailverification`, `plugins/twofactor`

## Context and problem

Several plugins send a link or a one-time code: to sign in, to confirm an address, or to reset a password. Applications have their own mail and text providers and their own templates. The answer of such a flow must not tell a stranger whether an account exists.

This record holds the decisions about the senders, where a code lives, what a link points at, and what a reset does. [`mailer.md`](../mail/mailer.md) and [`codes.md`](../codes/codes.md) describe the shared parts.

## Decision drivers

In priority order:

1. Nobody learns from an answer whether an account exists.
2. The application wires a provider once.
3. A mail scanner that follows a link uses nothing up.
4. A reset after a compromise locks the intruder out.

## Decisions

### One sender for every plugin

**Context:** The magic link plugin took a `SendLink` callback in its own options. Email verification needed to send too, and so did password reset later.

**Options considered:**

- *A callback per plugin.* No shared surface. Every plugin adds an option to wire, and each defines its own message type.
- *A mailer interface in core with SMTP and provider adapters.* Works out of the box. A large surface that every application replaces with its own provider and templates.
- *One sender the application provides, behind a `Mailer` on the `AuthContext`.* Wired once. Core composes no message: it passes a kind, an address, a link and metadata.

**Decision:** Chosen - one sender the application provides, behind a `Mailer` on the `AuthContext`. `MailKind` tells the sender which template to use, and a plugin can define its own kind.

**Revisit if:** a plugin needs a channel other than email. `MailMessage` is shaped for a link sent to an address. Text messages were the first such case, and got a sender of their own: see *A sender per channel, not one message type*.

### The sender is synchronous; not waiting is the plugin's choice

**Context:** A sender that calls SMTP or a provider's API directly takes hundreds of milliseconds. Called inside a request, it holds the request for that long.

**Options considered:**

- *Synchronous only; tell the application to enqueue.* The simplest contract. The simplest sender is a direct SMTP call, so the common case is the slow one.
- *Always in the background.* No request waits. A failure can't be returned, so the magic link plugin could not revoke a link that was not sent, and an application with a real queue gets a weaker in-memory queue in front of it.
- *A synchronous sender contract, with `Send` and `SendAsync` on the mailer.* The plugin decides per operation whether a failure is worth waiting for.

**Decision:** Chosen - a synchronous sender contract, with `Send` and `SendAsync` on the mailer. Whether to wait depends on the operation and not on the application: an idempotent send whose failure costs a retry (email verification) does not wait, and one whose failure the plugin acts on (a magic link by default) does. The magic link plugin exposes the choice as an option because both answers are reasonable there.

**Revisit if:** applications need retries from the built-in pool. That is a job queue, and should be a separate component with storage.

### A sender per channel, not one message type

**Context:** The phone number plugin needed to send a code by text message.

**Options considered:**

- *Widen `MailMessage` with a channel and a code, and send everything through `MailSender`.* One interface for the application. A mail has a link and a URL, a text has a code and neither; each sender would switch on the channel and ignore half the fields. Applications usually have different providers for the two.
- *A second sender, `SMSSender`, with its own message.* Two small interfaces. The queue code would exist twice.
- *A second sender over a shared generic queue.* Two interfaces, one implementation of background sending.

**Decision:** Chosen - a second sender, `SMSSender`, over a shared generic queue.

### Only the instance closes the queues

**Context:** `core.Mailer` and `core.SMS` had a `Close`, which stops the queue from taking background sends and waits for the queued ones, and the application called both at shutdown. `Boot` now returns an `engine.Instance`, whose `Close` closes both queues. Every plugin gets the `AuthContext` in `Init`, and with it the same `Close`.

**Options considered:**

- *Keep `Close` on the interfaces.* Nothing changes for callers. Any plugin can stop a queue that every plugin sends through, and from then on every `SendAsync` is refused, the other plugins' too.
- *Take `Close` off the interfaces, and keep it on `DefaultMailer` and `DefaultSMS`.* The instance holds the concrete types and is the only caller, and only the composition root holds the instance. No implementation loses anything: `Boot` always builds the mailer and the SMS sender, and the application can't give its own.
- *Also hide `Close` from the value on the `AuthContext`,* behind a wrapper that has only the interface's methods. A plugin could then not reach `Close` through a type assertion either. It adds a type that guards against code that already holds the store and the database.

**Decision:** Chosen - take `Close` off the interfaces, and keep it on `DefaultMailer` and `DefaultSMS`. The queues serve every plugin, so the instance, which owns what `Boot` started, is what stops them. A plugin that type-asserts the mailer to reach `Close` goes around the contract on purpose. Plugins are trusted code, and the interface says who owns the queues.

**Revisit if:** the application can give `Boot` a mailer or an SMS sender of its own. The instance would then need a way to close it, such as an optional `Close` that it checks for.

### One-time codes have a table of their own

**Context:** A one-time code needs a place to live between being sent and being typed.

**Options considered:**

- *Columns on `users`.* No new table. A code often exists for something that is not on the user yet (a number being added), a user can have several at once, and each needs its own attempts and expiry.
- *Rows of `tokens`.* The table has a kind, a subject, a hash, metadata, and an expiry already. A token is found by `lookup_hash`, which is unique per kind and required; a code has no such value. It would also need an attempts column that means nothing for a token, and "one per subject" contradicts how tokens are used.
- *A table of its own.* One more core table. Each column has one meaning.

**Decision:** Chosen - a table of its own.

**Revisit if:** a third kind of short-lived secret appears and the three tables turn out to share most of their columns.

### A link points at the application, and verifying is a `POST`

**Context:** Mail servers and clients open the links in a message to scan or preview them. A link that signs in on a `GET` is consumed by the scanner, and the user finds it already used.

**Options considered:**

- *A `GET` route that verifies and redirects.* The shortest path: the link is the whole flow. Scanners use the link up.
- *A `GET` route that serves a confirmation page and a `POST` that verifies.* Scanner-proof, and Behemoth would serve HTML, which it does nowhere else.
- *The link points at a page of the application, which posts the token.* Scanner-proof, and the page is the application's to design. The application has to build that page.

**Decision:** Chosen - the link points at a page of the application, which posts the token. `Options.LinkURL` names the page. Behemoth stays an API.

**Revisit if:** applications without a front end of their own (a server-rendered site with no script) need the flow. A confirmation page could be added as an option.

### A link that was not sent is a result

**Context:** `RequestLink` returned `ErrNoAccount` for an unknown email, and an error for a failed send, which only a known email can have. `handleRequest` hid both. Another wrapper that returned the flow's error told a client which emails have an account.

**Options considered:**

- *A second method for wrappers that hides these outcomes.* `RequestLink` keeps its behavior. A wrapper is safe only when its author picks the right method.
- *A result that says whether a link went out and why not, as the phone number plugin's `SendCode` returns.* A wrapper that passes the error on is safe. A caller in code that checks only the error takes an unsent link for a sent one.

**Decision:** Chosen - a result that says whether a link went out and why not, as the phone number plugin's `SendCode` returns. A caller who forgets to check `Sent` does not notice that no message went out. That does less harm than showing strangers who has an account. The phone number plugin already works this way.

**Revisit if:** callers in code need the cause of a failed send. `LinkResult` could then carry it.

### Password reset is part of the email and password plugin, and off by default

**Context:** The docs expected reset to be a plugin of its own that depends on the email and password plugin (`emailpassword`). A reset sets a password, and the password rules (`validatePassword`) and the traced hash (`hashPassword`) are private to that package.

**Options considered:**

- *A `passwordreset` plugin that depends on `emailpassword`.* An application without reset carries none of it. `emailpassword` would have to export a `SetPassword` for it, and an application wires two plugins for what users see as one feature.
- *Part of `emailpassword`, always on.* Nothing to wire. Every application with passwords would then need a mail sender and the `tokens` table, and `emailpassword.New(Options{})` would stop working without them.
- *Part of `emailpassword`, on when `Options.Reset.LinkURL` is set.* The rules stay private, and an application that does not set the URL sees no change.

**Decision:** Chosen - part of `emailpassword`, on when `Options.Reset.LinkURL` is set. The link URL is required for reset anyway, so it doubles as the switch and no separate `Enabled` field can disagree with it.

**Revisit if:** reset by link should become a plugin of its own. `SetPassword` now exists (the phone number plugin needed it), so such a plugin has what it would call.

### A reset ends the user's sessions and does not start one

**Context:** After the password is set, the flow could hand back a session, as a magic link does.

**Options considered:**

- *Sign the user in.* One step fewer for the user. The reset link becomes a sign-in credential with a one hour life, and the flow would have to fire the `auth.signIn.*` points to keep a second factor in the path.
- *Set the password, end every session, create none.* The user signs in with the new password through the normal flow, second factor included.

**Decision:** Chosen - set the password, end every session, create none. Ending the sessions is the point of a reset after a compromise, and `RevokeAllForUser` takes no exception here because the caller has no session.

**Revisit if:** applications ask for the shorter path. It would be an option that runs the sign-in flow after the reset.

### Following a link marks the email verified, with an opt-out

**Context:** A reset link and a magic link are both sent to the account's address, so using one shows the user controls it. Both flows set `email_verified` for that reason. An application may want the flag to mean only that the user passed the application's own verification flow, for example when it records consent there.

**Options considered:**

- *Always mark.* No option. The application can't keep the flag for its own flow.
- *Never mark.* With `RequireVerified`, a user who reset their password by email would still be told to verify that same address.
- *Mark by default, with `LeaveEmailUnverified` on both plugins.* The zero value keeps the earlier behaviour.

**Decision:** Chosen - mark by default, with `LeaveEmailUnverified` on both plugins, as `ResetOptions.LeaveEmailUnverified` and `magiclink.Options.LeaveEmailUnverified`. The field is phrased as the opt-out so that the zero value is the default.

## Consequences

Gains:

- A new plugin that sends needs no option for a sender.
- A mail scanner can open a link without using it up.
- A wrapper that passes on the error of a flow reveals nothing.

Costs and risks:

- The application builds the pages that the links open.
- A caller in code has to read the result to see that no message went out.
- A user signs in again after a reset.
- The background queue is in memory and doesn't retry.

## Invariants

- Only the engine's instance closes the send queues. They serve every plugin, and a closed queue refuses the messages of all of them.
- No `GET` uses up a link.
- A password reset ends every session of the user and starts none, so a reset link never becomes a way to sign in.

## References

- [ADR-0017](0017-posting-mail-and-sms-as-signed-webhooks.md): the senders that post to a URL
- [`emailpassword.md`](../plugins/emailpassword.md) and [`magiclink.md`](../plugins/magiclink.md)
