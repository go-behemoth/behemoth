# Webhooks plugin

This document explains how `plugins/webhooks` sends hook points to other services: how a callout changes or stops an operation, how an event is stored and delivered, and how several replicas share the work. It also covers what the plugin needed from the rest of Behemoth.

**Status:** built, as of 2026-12-24. The API page, [`../../api/webhooks.md`](../../api/webhooks.md), marks the plugin experimental: its options and the request bodies can still change.

[ADR-0021](../decisions/0021-calling-hook-handlers-over-http.md) has the design and the options that were rejected. This page covers the code and the choices that came up while it was built. The signature and the envelope of the requests come from [ADR-0017](../decisions/0017-posting-mail-and-sms-as-signed-webhooks.md).

The code lives in:

- `plugins/webhooks/webhooks.go`: the options, `Validate`, and the methods of `core.Plugin`
- `plugins/webhooks/factory.go`: `Factory`, which builds the plugin from a configuration file. It is in `service.Builtin`
- `plugins/webhooks/visible.go`: what a receiver sees of a payload
- `plugins/webhooks/callout.go`: the callouts, and the `envelope` of every request
- `plugins/webhooks/events.go`: the handlers that store events
- `plugins/webhooks/event_data.go`: the body of an event
- `plugins/webhooks/outbox.go`: the table and its statements
- `plugins/webhooks/sender.go`: `RunBackground`, the senders, and the clean-up

This page uses these terms:

| Term | Meaning |
| --- | --- |
| callout | a handler on a before point. It posts the payload and waits for the answer |
| event | a request about an after or a failed point. No operation waits for it |
| receiver | the service that gets the requests |
| target | an entry of `Options.Events`: a name, a URL, a secret, and the points it wants |
| outbox | the table `webhook_outbox`, with one row for each event and target |

## What the plugin contributes

| `core.Plugin` method | Result | Why |
| --- | --- | --- |
| `Meta` | name `webhooks`, no dependency, no mount path | it works with the points of any plugin, and needs none of them |
| `Declare` | the table `webhook_outbox`, with any options | a table that came and went with the options would need a migration for each change of the file |
| `Register` | one handler for each point of a callout or an event | an owner can have only one handler on a point |
| `Init` | checks the options, loads each secret once, and reads the outbox when there is a target | what can't work fails the start |
| `RunBackground` (`core.BackgroundPlugin`) | the senders and the clean-up | `Boot` starts it last, and `Close` waits for it |

The plugin has no routes. `Declare` also keeps the hook catalog, because `Register` looks up each point after every plugin has declared its own.

## Checks at start

The checks run in this order:

1. The factory calls `Options.Validate`, which needs no I/O. `config validate` therefore reports these problems without a secret or a database.
2. `Register` checks each point against the catalog.
3. `Init` calls `Validate` again, for an application that uses `New`. It then loads the secrets and reads the outbox.

| Check | Where |
| --- | --- |
| a URL that `outbound.CheckURL` accepts, and a secret source | `Validate` |
| a callout isn't on a point that starts with `data.` | `Validate` |
| `Timeout` isn't negative, and `OnFailure` is `refuse` or `continue` | `Validate` |
| a target's name matches `^[a-z0-9][a-z0-9_-]{0,63}$` | `Validate` |
| a target has points, none of them empty or named twice | `Validate` |
| no key in `RedactKeys` is empty. An empty key is the end of every key, so it would leave out the whole payload | `Validate` |
| an event isn't on `data.user.afterCreate`, `afterUpdate`, or `afterDelete`. The error names the committed point to use | `Validate` and `Register` |
| the point is declared | `Register` |
| a callout is on a before point, and an event isn't | `Register` |
| the secret can be loaded and has the right form (`Poster.CheckSecret`) | `Init` |
| the table exists, when there is a target | `Init` |

A change has to keep these details:

- `Register` runs before `Init`. An application that calls `New` with `data.user.afterCreate` meets `Register` first, so both give the hint.
- A plugin that isn't in use declares no points, so the catalog can't tell a missing plugin from a mistyped name. `pointOwners` maps the start of a point's name to its plugin, and the error names that plugin. Add an entry when a plugin declares points under a new prefix.
- Target names are lowercase because MySQL and SQL Server compare the `target` column without regard to case. `CRM` and `crm` would share their rows.
- An error doesn't quote a URL, which can hold a secret in its query.
- `Init` calls no receiver, so one that is down doesn't fail the start.
- `Init` runs under `BootConfig.CheckOnly` too, so it only reads.

`Init` posts through a copy of `AuthContext.HTTPClient` with `Timeout` set to 0. The application's transport is kept, and the context of each request bounds it. A callout with a timeout of 30 seconds would otherwise end at the client's own timeout.

## What a receiver sees of a payload

`visible` returns the payload without its credentials. A key matches as in the telemetry redactor: `password`, `token`, `secret`, `hash`, `cookie`, and `authorization`, as the whole key or as its end, in any case. `RedactKeys` adds names. The email address stays in, because a receiver needs it.

It works in these steps:

1. Leave out each of the payload's own keys that matches.
2. Turn every other value into JSON and back. The checked keys are then the ones the receiver would see, also for a struct, a `map[string]string`, or a type that writes its own JSON. Numbers keep their digits (`UseNumber`).
3. Leave out each matching key inside the value, at any depth and also in lists.

The result has two lists of what was left out:

- `redacted` goes to the receiver. It holds paths, such as `metadata.items[0].token`.
- `partial` holds the payload's own keys that the receiver saw only in part, or not at all. `merge` refuses an answer that sets one of them.

A value that can't be written as JSON fails the callout. The error names the key and not the value. `visible` never changes the payload it gets, since the operation goes on with it.

Matching goes by key alone. A password that a client sends as `pw` reaches the receiver until `RedactKeys` has the name.

## Callouts

### The handler

Callouts on one point share a handler, which runs them in the order of the options. Each gets the payload that the one before it left. The first rejection or refusal ends the chain.

The handler has `core.PriorityLow`. A handler in the process with a normal priority runs first, so one that refuses saves the network call. The callout also sees what that handler changed: on `auth.signIn.credentialsVerified`, the two-factor plugin has already set `requireStepUp`.

A callout can't be on a point that starts with `data.`, because the store fires those inside the write's transaction. The transaction and its locks would stay open while Behemoth waits for the receiver.

### The request

The body is the `envelope` that events use too: `type` (the point), `timestamp`, and `data`. The `data` of a callout has these keys:

- `payload`: what `visible` returned
- `redacted`: the names of what was left out. It is a list even when it is empty
- `caller`: `type`, `id`, `ip_address`, and `user_agent`, from `identity.Caller`. Without a principal, `type` is `anonymous`

The address and the user agent are sent even with `AuditConfig.OmitIPAndAgent`, since a fraud check needs them. That option keeps them out of what Behemoth stores, and a callout isn't stored.

### Attempts

`send` makes up to 3 attempts. The whole callout ends after `Timeout`, 5 seconds by default.

| Outcome of an attempt | Next |
| --- | --- |
| `200`, and the whole body arrived | the answer is read |
| no answer | another attempt |
| `429` or `503` | another attempt |
| `200`, and the rest of the body didn't arrive | another attempt |
| `200`, and the body is over 200 KiB | failure |
| any other status, a redirect included | failure |
| the secret can't be used (a configuration error) | failure, since it would stay wrong |

The wait before the second attempt is 100 ms, and it doubles after that. Up to half is added at random, so that callouts which failed together don't come back together. When the wait would outlast the timeout, `sleep` returns at once: the callout can't succeed anymore, and the user is waiting.

All attempts have the same body and `webhook-id`. Each has its own timestamp and signature.

### The answer

`parseAnswer` takes one of three bodies: `continue`, `continue` with a `payload`, or `reject` with a `code` and a `message`. An unknown key is a failure. Otherwise a mistyped `paylod` would look like a plain `continue`.

Only a `200` can reject. A `403` can come from a proxy and a `404` from a wrong path, and neither is a decision of the receiver.

A rejection becomes `errs.NewForbidden` with the receiver's code and message, and the client gets both. The code has the form `^[a-z][a-z0-9_]{0,63}$`, like Behemoth's own codes. The failed point then fires with `rejected_by_hook`, as for any handler ([ADR-0001](../decisions/0001-reporting-a-hook-refusal.md)).

`merge` applies a changed payload to a copy of the original. A key in the answer replaces its value or is added, and every other key stays. It is shallow, so a returned `metadata` replaces the whole map. These answers fail the callout:

- One that sets a key which names a credential, also when the payload had none. A receiver could otherwise set a password it was never shown.
- One that sets a key in `partial`. The new value would drop what was left out of the old one.
- One that sets `requireStepUp` on `auth.signIn.credentialsVerified` to anything but a boolean. The sign-in flows read such a value as false, which would turn a second factor off.

On that point, `requireStepUp: false` changes nothing when a plugin already asked for a second factor.

### When a callout fails

A failure is everything that isn't one of the three answers. `run` counts it, logs a warning, and goes by `OnFailure`:

- `refuse` returns an `errs.CategoryUnavailable` error with the code `hook_unavailable`, a `503` with `Retry-After: 1`. It isn't a rejection, so the failed point doesn't fire.
- `continue` returns the payload as it was before this callout.

No error or log line holds a value from the payload or from the answer, because an answer can repeat what the request held. The log has the URL without its query.

## Events

### When an event is stored

| Point | The handler is on | Its row is written | A crash loses it |
| --- | --- | --- | --- |
| `data.user.created` | `data.user.afterCreate` | in the transaction of the write | no |
| `data.user.updated` | `data.user.afterUpdate` | same | no |
| `data.user.deleted` | `data.user.afterDelete` | same | no |
| any other after or failed point | the point itself | after the operation | yes, between the operation and the insert |

The option names the committed point, and `register` puts the handler on its counterpart inside the transaction (`committedPoints`). A handler on `data.user.created` itself would run after the commit, and a crash between the two would lose the event.

`inTransaction` writes through `HookContext.Tx`, so the rows commit or roll back with the user:

- An insert that fails also fails the user write. An event is then never missing for a user that exists.
- It returns the insert's error unwrapped. MongoDB's driver reads from the error whether to run the transaction again. A second run calls the handler again, and the rows of the first run are gone with it.
- It wakes the senders with `Tx.AfterCommit`. A sender that woke up earlier wouldn't see the row.

`write` stores all other events. The operation is over by then, so it goes on when the request's context has ended, for up to 10 seconds. It runs the insert again after a deadlock. When the insert still fails, the event is lost, and the dispatcher logs the error. The other targets still get theirs.

Both use `core.PriorityLowest`, so a user event is written after the handlers that can still fail the write.

Each target gets its own row and its own `webhook-id`. A target that is down then keeps only its own rows waiting. The rows of one event have the same body.

A row is due from the start. Its time is cut to milliseconds, because some databases round it. One that rounds up would make the row due just after the wake-up, and it would wait for the next poll.

### What an event says

`resultData` and `failureData` pick every value by name, so a field that is added to a model later stays in the process until someone adds it here:

| Result | `data` |
| --- | --- |
| `*models.User` | `user`, the public view of the row (`AuthContext.Public`). `data.user.updated` adds `changed`, the names of the changed columns |
| `*models.Session` | `session`: `id`, `user_id`, `state`, `expires_at`, `revoked_reason` |
| `*models.Token` | `token`: `id`, `kind`, `subject`, `expires_at` |
| `*core.SignInResult` | `user`, `session`, and `method` |
| a failure (`core.FailureReason`) | `code`, `cause_code`, `subject`, and `metadata` without its credentials |
| anything else, or no result | `subject`: a `type` and an `id`, or null |

`subjectData` finds the subject of the last row. It takes `core.AuditSubject`, then a model's table and key, then the user ID in the operation's `Values`.

These rules apply to the bodies:

- `changed` names private columns too, such as one the application declared. The name says that something changed, and the value isn't in the public view.
- `auth.signIn.after` fires when the password was right and a second factor is still missing. The event is sent all the same, with the session's `state` as `pending`.
- `auth.signOut.after` has no result. Its event has the user's ID as its subject.
- An event has no IP address and no user agent. Its row is stored, and `AuditConfig.OmitIPAndAgent` promises that they aren't.

`TestNoEventHoldsACredential` takes every after and failed point from the catalog and fires it with a marker in each field of the result. A new point, or a field that starts to reach a receiver, fails the test until `eventResults` says that it may.

## The outbox

### The table

| Column | Type | Holds |
| --- | --- | --- |
| `id` | string, 36 | the `webhook-id` of every attempt |
| `target` | string, 64 | the target's name in the options |
| `point` | string, 128 | the hook point, as long as `audit_log.event_type` |
| `body` | text | the body as it is sent |
| `attempts` | integer | the attempts that were started |
| `next_attempt_at` | timestamp, nullable | when the row is due. NULL once the last attempt has failed, so the row is never due again |
| `created_at` | timestamp | when the event was stored |

- `body` is text because a database can store a JSON column in a form of its own, with the keys in another order.
- The signature isn't stored. It covers the time of the attempt, so each attempt is signed with the versions that the secret has by then.
- There is no foreign key to `users`. The event of a deleted user is delivered after the user is gone.

The index is on `(target, next_attempt_at)`. Each target has its own sender, whose query filters by target. [An index that starts with the target](#an-index-that-starts-with-the-target) has the measurement.

### Claiming a row

Every replica runs senders over the same rows. `Due` can return a row to several of them, and `Claim` gives it to one:

```sql
UPDATE webhook_outbox
SET attempts = 3, next_attempt_at = <now + 1 minute>
WHERE id = 'msg_...' AND attempts = 2
```

`UpdateOne` checks the condition as it writes, on every adapter ([Single-row writes](../database/adapters/single_row_writes.md#the-contract)). Of several senders that read the row with two attempts, one writes, and the others get `NotFound`.

The new `next_attempt_at` is the end of the sender's lease. While the lease runs, nobody else finds the row due. If the sender dies, the row becomes due again by itself, so no replica has to notice the death.

| Method | Guard | Effect |
| --- | --- | --- |
| `Due` | none | reads the due rows of a target, the longest waiting first |
| `Claim` | `attempts` | counts the attempt, and sets the lease |
| `Reschedule` | `attempts` | sets the time of the next attempt, or NULL |
| `Delivered` | none | deletes the row. Whoever holds it by now, the receiver has the event |
| `DeleteOlder` | none | deletes rows by age |

`Reschedule` has the claim's guard, so a sender that comes back after its lease can't change a row that another one holds.

The time of the next attempt couldn't be the guard. MongoDB, and Bun on SQL Server (`docs/ongoing.md`, L101), store milliseconds, so a time that is read back can differ from the one that was written.

These statements run again after a deadlock, up to five times (`retryDeadlock`). On SQL Server, `Due` locks the index and then the row, and `Claim` the row and then the index, so the two can deadlock. Call these methods outside a transaction: a deadlock ends the whole transaction, and a second try would hide that.

## The sender

`RunBackground` runs a loop for each target and one for the clean-up. The loops share nothing, so a slow target doesn't delay another.

### The times

| Constant | Value | Reason |
| --- | --- | --- |
| `pollInterval` | 5 s | the longest wait for a row that another replica wrote, or whose retry is due |
| `maxSends` | 8 | requests at once for each target and replica, so that a slow receiver can't hold every connection |
| `sendTimeout` | 15 s | one request, the answer included |
| `statementTimeout` | 10 s | each read and write. SQL Server can take 5 seconds to end a deadlock |
| `lease` | 1 min | the claim, the request, and the write of the result take 35 seconds at most. The rest is for replicas whose clocks differ |
| `stopGrace` | 5 s | how long a request may go on after a stop |
| `keepEvents` | 7 days | the attempts end after about three days, which leaves an operator the rest of the week to look at the rows |
| `cleanUpInterval` | 1 h | |

Raise `lease` when you raise `sendTimeout` or `statementTimeout`. A lease that ends during a request makes a second replica send the event too.

### The loop

A sender reads up to 8 due rows. For each one, it waits until it has fewer than 8 requests in progress, claims the row, and posts it in a goroutine. It waits for room before the claim, so the lease doesn't run while a row waits its turn.

It then rests until the next poll or a wake-up. It reads again at once when it got 8 rows and claimed one of them, since there may be more. Rows that it can't claim don't keep it busy.

`wake` puts a value into a channel of size 1, so it never blocks a request, and several wake-ups count as one. Only the replica that wrote the row wakes up. If its sender is busy or the process ends, another replica finds the row at its next poll.

### The result of an attempt

| Outcome | What happens to the row |
| --- | --- |
| any `2xx`, also when the rest of the answer can't be read | deleted |
| any other status, or no answer | due after the next wait |
| the tenth attempt failed | `next_attempt_at` is NULL, and the row stays until it is 7 days old |
| a stop cut the attempt short | due at once. The attempt counts |
| the result couldn't be stored | unchanged, so it is due when the lease ends |

`retryWaits` is the example schedule of the Standard Webhooks specification: 5 s, 5 min, 30 min, 2 h, 5 h, 10 h, 14 h, 20 h, and 24 h. Up to a tenth is added to each wait at random. The 10 attempts then span 76 to 83 hours.

A row that is due with all 10 attempts used is one whose sender died during the last attempt. The next sender claims it and ends it without a request, since the receiver may have the event. The claim makes one replica report the end.

A receiver can get an event twice: when its answer is lost, when a sender dies after the request, and when the delete of a delivered row fails. The `webhook-id` is the same each time.

### Stopping and failing

Once the context ends, a sender claims no more rows. The requests in progress get 5 more seconds, and their results are stored on a context that outlives the stop. A claim in progress isn't interrupted: the database may have made it already, and the row would then wait for its lease. Its event is still sent, within the same 5 seconds.

`Close` therefore takes a little over 5 seconds when a receiver hangs. It takes longer only when the database is slow too.

A database that fails stops nothing. The sender logs a warning and tries again at the next poll. `caught` turns a panic into an error, for example one in the application's secret source. Without it, `Boot` would log the panic and the plugin's work would stay stopped until the process restarts.

### Rows of an unknown target

A sender reads only the rows of its own target. The rows of a target that this replica doesn't know stay, because during a rolling update another replica may know it. When no replica does, they stay until they are 7 days old.

## The clean-up

Every hour, each replica deletes the rows older than 7 days, whatever their target is and whether or not they have attempts left. The first run comes at a random point in the first hour, so that replicas which started together rarely delete at the same moment.

It runs without a target too. The rows of a target that was taken out of the options hold personal data, and nothing else deletes them. A plugin with callouts only therefore also has background work.

An event that the clean-up takes before its last attempt is neither counted nor logged. This can only happen to the rows of an unknown target, or when no sender ran for days.

`Store.Purge` deletes rows with one statement. `DeleteOlder` can't: a sign-up adds a row for each target inside its transaction, and a failed insert fails the sign-up. `DeleteOlder` reads 500 old rows at a time, deletes each by its key, and waits after each delete for as long as the delete took. The single deletes are for MySQL, and the pause is for SQLite.

### One delete for each row: MySQL

A `DELETE` over a range locks the rows it passes and the gaps between them, at MySQL's default isolation level. The deadlock then needs two inserts in one transaction:

1. The sign-up inserts the row of its first target.
2. The clean-up locks a gap, comes to that row, and waits for the sign-up to commit.
3. The sign-up inserts the row of its second target. The row belongs in the locked gap, so the sign-up waits for the clean-up.

MySQL ends one of the two. When that is the sign-up, a user can't sign up because old events were being deleted.

This was measured on 2026-12-24 with the contract `WebhookOutboxConcurrentEvents`, in 9 runs each:

| Targets | Runs without a lost user write |
| --- | --- |
| 1 | 9 of 9 |
| 3 | 1 of 9, with 58 user writes lost in the other 8 |

One statement for a batch of keys (`DELETE ... WHERE id IN (...)`) deadlocks too. The contract failed in 4 of 6 runs on MySQL, with batches of 40 keys and of 500. It passed on the other databases, and on SQLite it was the fastest way, with 0.4 seconds for 20,000 rows. The plugin can't tell which database it runs on.

The audit log is written in the transaction of a user write too, and `Store.Purge` deletes it over a range. The same probe with `Store.Purge` lost none of 400 transactions.

### The pause: SQLite

SQLite has one write lock for the whole database, and no queue for it. A write that finds the lock taken tries again after a wait that grows to 100 ms. The clean-up takes the lock again right after each delete, so a user write can miss every short moment in which it is free. The write fails when `busy_timeout` ends.

Without the pause, a clean-up of 20,000 rows took 82 seconds. Of 13 user writes in that time, 6 failed after a `busy_timeout` of 10 seconds. The median write took 9 seconds, against 9 ms without a clean-up.

These pauses were compared on 2026-12-24, each for the same time, with four writers and a `busy_timeout` of one second:

| Pause, as a share of the delete's time | Failed user writes | Slowest user write | Rows deleted |
| --- | --- | --- | --- |
| none | 10 of 32 | 1.2 s | 1,734 |
| 0.1 | 0 of 217 | 833 ms | 794 |
| 0.25 | 0 of 265 | 233 ms | 726 |
| 0.5 | 0 of 275 | 184 ms | 695 |
| 1 (built) | 0 of 291 | 38 ms | 485 |
| 2 | 0 of 295 | 46 ms | 347 |

A longer pause than the built one made user writes no faster. The clean-up deletes fewer rows in the same time, and no request waits for it. Because the pause follows the time of the delete, it is longer on a slow disk and hardly noticeable on a database without this problem.

The other probes had these results:

- With a `busy_timeout` of 200 ms, 48 of 77 writes failed without the pause, and none of 287 with it.
- With two clean-ups at once, 9 of 31 failed without it, and none of 289 with it.
- With eight writers, 23 of 48 failed without it, and 2 of 335 with it. Without any clean-up, 1 of 369 failed. That is SQLite's own limit under so many writers.

## Logs, metrics, and traces

| Level | Message | When |
| --- | --- | --- |
| Warn | `callout failed` | a callout failed, whatever `on_failure` says. Fields: `point`, `url`, `attempts`, `on_failure` |
| Warn | `webhook event not delivered` | an attempt failed and another one follows. Fields: `target`, `point`, `webhook_id`, `attempt`, `next_attempt_at` |
| Error | `webhook event given up after its last attempt` | the tenth attempt failed. Only the sender that stored the end logs it, so there is one line for all replicas |
| Warn | `webhook events couldn't be read or claimed; trying again at the next poll` | the database failed |
| Warn | `the result of a webhook event's attempt couldn't be stored; the event may be sent again` | same |
| Warn | `old webhook events couldn't be deleted; trying again at the next interval` | same, in the clean-up |

No line has the body of an event, which holds personal data.

`behemoth.webhook.callouts` counts each callout once by `point` and `result`: `continue`, `reject`, or `error`. `behemoth.webhook.deliveries` counts each attempt by `target` and `result`: `delivered`, `retry`, or `failed`. The names of points and targets come from the options, so the number of series is bounded.

### One trace for each attempt

With a tracer, an attempt to deliver an event is one trace:

```
behemoth.webhook.deliver      target, point, webhook_id, attempt, result
  behemoth.store.update_one     the claim
  behemoth.outbound.request     the request, with the receiver's status
  behemoth.store.delete         the result: update_one after a failure
```

`sender.start` starts the span before the claim, and the goroutine of the request ends it. The span is started from `batch.sending`, the context that ends 5 seconds after a stop, because the request has to end with it. The claim and the write of the result also use the values of this context, but `statement` keeps them from ending with it.

| What happened | `result` | The span |
| --- | --- | --- |
| the receiver answered `2xx` | `delivered` | not failed |
| the attempt failed | `retry`, or `failed` for the last one | failed, with the reason |
| the result couldn't be stored | the result of the request | failed, with the database's error |
| another sender claimed the row first | `skipped` | not failed. It has no `attempt`, and the metric doesn't count it |
| the claim failed or panicked | none | failed |

`sender.count` sets `result` on the span and counts it in the metric, so the two agree.

The log lines of an attempt are written with the span's context. A logger with `behemothotel.WithTraceIDs`, such as the service's, then adds the trace's ID to `webhook event not delivered`.

The polls and the clean-up have no spans (`telemetry.ContextWithoutSpans`). A poll runs every 5 seconds for each target, and the clean-up deletes one row at a time, so each statement would be a trace of its own. [Spans are held back through the context](../telemetry/tracing.md#spans-are-held-back-through-the-context) has the options that were rejected. The read in `Init` keeps its span.

## What the plugin needed elsewhere

These changes are useful outside the plugin:

| Change | Where | Why the plugin needs it |
| --- | --- | --- |
| `Poster.Send` posts under a given ID, and returns the status and the answer | `webhook/poster.go` | a retry keeps its ID, and a callout reads the answer |
| `telemetry.RedactsKey` returns the check of a key alone | `telemetry/redact.go` | logs, audit metadata, and receivers go by one list of names |
| the redactor looks inside lists | same | it copied a list as it was, so a password in a list of a request's own fields reached the logs |
| `core.BackgroundPlugin` | `core/background.go`, `engine/background.go` | a sender has to run for as long as the process does |
| `telemetry.ContextWithoutSpans` keeps spans from being started | `telemetry/tracer.go` | a poll every 5 seconds would be a trace each time |
| a list read that ends early is an error | every storage adapter | `Due` returned no rows after a lost deadlock on SQL Server |

`Send` has these rules:

- Any status comes back without an error, so the caller decides what it means.
- An answer over the limit comes back as its status with `outbound.ErrTooLarge`. A sender counts such a `2xx` as delivered, and a callout as a failure.
- It refuses an ID with a dot, which would make the signed text ambiguous.
- No error of it is a rejection (`errs.IsRejection`), so a failed call can't pass for a receiver's decision.

`Boot` starts the work of a `core.BackgroundPlugin` after everything else has succeeded, and starts none under `CheckOnly`. [What is started can be stopped](../guidelines/service_ready_components.md#what-is-started-can-be-stopped) has the rules. The method returns no error, so the plugin logs its own.

### Reads that ended early

`Due` showed a bug that was older than the plugin. With `database/sql`, `Rows.Next` returns false after the last row and also when the read fails. Only `Rows.Err` tells which it was. The plain PostgreSQL, SQL Server, and SQLite adapters, and the MongoDB adapter, didn't ask. A list that failed halfway came back short and without an error.

A caller acts on rows that aren't there. On SQL Server, a sign-in whose read of the two-factor methods failed got an active session after the password alone. `FindMany` and `Count` now return the error on every adapter, and the contract in `storage.go` says so. The CHANGELOG has the fix under *Security*.

## Invariants

- No body, log line, or error holds a credential from a payload or a result. The bodies go to other services, and event bodies are stored.
- No callout runs inside a database transaction. It would hold the locks for as long as the receiver takes.
- A user event is written through `HookContext.Tx`. Through another connection, it would survive a rollback. On SQLite, the insert would also wait for the lock that its own transaction holds.
- Every attempt has the same `webhook-id`. A receiver can't drop a repeated request otherwise.
- `lease` is longer than a claim, a request, and the write of its result together. Two replicas send the same event when it is shorter.
- A sender claims a row before it posts it, and `Reschedule` keeps the claim's guard. Without the guard, a sender that comes back late moves a row that another one is sending.
- The clean-up deletes each row by its key, with a pause. Without this, user writes fail on MySQL and on SQLite.
- A key of a body is never renamed or removed. Receivers depend on it. Add keys, and add them to `docs/api/webhooks.md`.

## Design decisions

ADR-0021 has the decisions about the design as a whole. The following ones came up while it was built, on 2026-12-24 unless noted.

### An index that starts with the target

**Context:** A sender looks for the due rows of one target. The plan had an index on the time of the next attempt alone.

**Options considered:**

- *An index on `next_attempt_at`.* It has one column. When a target is down, its waiting rows are due and come first, and every other target's query reads past them.
- *An index on `(target, next_attempt_at)`.* It starts at the target's own rows.

**Decision:** The second, chosen by the maintainer. On PostgreSQL 17, with 100,000 due rows of another target, a query for 8 rows took 12 ms with the first index and read all 100,000. With the second, it took 0.03 ms and read 8.

### A start fails without the table

**Context:** An operator can add a target to the file and forget the migration.

**Options considered:**

- *Log a warning, and store no events.* Sign-ups work, and nobody notices that the events are missing.
- *Start, and let the inserts fail.* A user event is written in the transaction of the user, so every sign-up fails.
- *Fail the start.*

**Decision:** The third, chosen by the maintainer. The error says to generate and apply the migration. The service finds a missing table before `Boot` does, with `migration.MissingTables`. Callouts don't use the table, so an application with callouts only starts without it.

### An attempt that a stop cuts short counts

**Context:** A rolling update stops senders in the middle of a request. The receiver may have the event or not.

**Options considered:**

- *Give the attempt back.* An event whose request always outlasts the grace period would never use up its attempts. The write would also need to lower the number that the claims are guarded by.
- *Count it, and wait as after a failure.* The ninth attempt would wait a day because of an update.
- *Count it, and make the event due at once.*

**Decision:** The third. When it was the last attempt, the event ends there.

### Private columns are named in `changed`

**Context:** An update of a private column has no visible change in `user`.

**Options considered:**

- *Name public columns only.* A receiver gets an update with an empty `changed`, and can't tell what happened.
- *Name every changed column.* The name of a private column leaves the process.

**Decision:** The second, chosen by the maintainer. The value of the column is never sent.

### A sign-in that waits for its second factor is an event

**Context:** `auth.signIn.after` fires after the password was right, also when a second factor is missing.

**Options considered:**

- *Hold the event back until the second factor passed.* The plugin would need rules of its own about sign-ins. `auth.twoFactor.afterVerify` already says that the factor passed.
- *Send it with the session's state.*

**Decision:** The second, chosen by the maintainer. The API page says that `pending` isn't a finished sign-in.

### The outbox belongs to the plugin

**Context:** The data hooks have an in-memory queue after the commit. [Its decision](../models/models.md#after-commit-data-hooks-use-an-in-memory-queue) says to look at an outbox in core again when webhooks become a feature.

**Options considered:**

- *An outbox in core, which any plugin can put work into.* Mail and SMS could use it (L22). It would need a general form for the work, and a way for a plugin to run its part.
- *A table of the plugin.*

**Decision:** The second. The handlers on `data.user.after*` give the plugin the transaction, so it needs nothing new from the store. Applications without the plugin get no table.

**Revisit if:** a second feature needs guaranteed delivery. The claim, the lease, and the clean-up could then move to a package that both use.

## Change the plugin

To add a field to an event:

1. Add it in `event_data.go`, by name.
2. Add it to the table in `docs/api/webhooks.md`.
3. Run `TestResultData` and `TestNoEventHoldsACredential`. Both fail until they list the field.

To add a hook point in core or in a plugin:

1. Give the result a type that `resultData` knows, or implement `core.AuditSubject` on it. A receiver otherwise learns only which user it was about.
2. Add the point to `eventResults` in `tests/plugins/webhook_events_test.go`.
3. If its name has a new prefix, add the prefix to `pointOwners`.

To add an after point that runs inside a transaction, add it and its committed counterpart to `committedPoints`. A handler on it would otherwise use a second connection for the event.

## The example

`examples/service` runs a receiver next to the service. It answers a callout on `auth.signUp.before`, which refuses the addresses of one domain, and takes the event `data.user.created`. The maintainer chose JavaScript without packages for it on 2026-12-24, so that it shows the signature check in full and shows that a handler needs no Go.

The receiver uses the network of `serve` (`network_mode: service:serve`), because `outbound.CheckURL` allows plain `http` to a loopback address only. CI checks the Compose file with `docker compose config -q` and doesn't start it. `TestExampleReceiver` runs the receiver alone.

## Limits

- Events of flows can be lost. A crash between the operation and the insert loses the event, and so does an insert that fails. Closing this gap needs a transaction around each flow.
- Events can arrive out of order. One that is sent again comes after newer ones.
- Each event costs an insert for each target. `auth.signIn.failed` fires for every wrong password that the rate limits let through.
- The outbox holds personal data until delivery, or for up to 7 days, also after the user is deleted.
- A receiver on plain `http` has to be on a loopback address, because of `outbound.CheckURL`. A receiver in its own container needs `https`, or the network namespace of the service. `examples/service` uses the second.
- The trace of a delivery has no link to the request that caused the event. A link needs a column for the trace's ID, and a way to add links to `telemetry.Span`. Until then, the `webhook_id` connects the attempts of one event.
- The table stays when the plugin is removed, as every table does ([ADR-0018](../decisions/0018-migrating-without-a-migration-folder.md)).

Deferred:

- a broker as a second kind of target
- rules in CEL, for checks that need no receiver
- a command that sends a failed event again
- mail and SMS through an outbox (`docs/ongoing.md`, L22)

## Tests

The tests of the schedule, the lease, the waits, and a stop run in virtual time (`testing/synctest`) with a table in memory. The contracts in `tests/store` run on all 13 backends.

| Test | File | Covers |
| --- | --- | --- |
| `TestOptionsValidate`, `TestFactory`, `TestOptionsKeys` | `plugins/webhooks/options_*_test.go` | each refused option, the section of a file, and the names of its keys |
| `TestRegisterChecksThePoint` | `plugins/webhooks/webhooks_test.go` | points of the wrong phase, inside a transaction, or not declared |
| `TestSecretIsCheckedAtStartAndLoadedAgain`, `TestCalloutUsesTheApplicationsClient` | same | what `Init` sets up |
| `TestCalloutRequest`, `TestCalloutRequestHasEveryKey`, `TestCalloutPayloadWithoutJSON` | same | the body, and no credential in it at any depth |
| `TestCalloutChangesThePayload`, `TestCalloutRejects`, `TestCalloutStepUp`, `TestCalloutsOnOnePoint` | same | the answers, and several callouts in order |
| `TestCalloutFailures`, `TestCalloutTakesAnAnswerAtTheLimit`, `TestCalloutIsSentAgain`, `TestCalloutTimeout` | same | the failures and the attempts |
| `TestCalloutWaitsBetweenAttempts`, `TestCalloutHasATimeoutByDefault`, `TestSleepReturnsAtOnceWithoutTheTime` | `plugins/webhooks/callout_internal_test.go` | the waits, the default timeout, and no wait that would outlast it |
| `TestResultData`, `TestFailureData` | `plugins/webhooks/event_data_internal_test.go` | the whole `data` of each kind of result |
| `TestEventHandlers`, `TestUserEventsShareTheTransaction`, `TestEventsAfterTheOperation`, `TestEventIsDueAtOnce` | `plugins/webhooks/events_internal_test.go` | where and when a row is written |
| `TestOutboxRowMatchesItsTable`, `TestDeclareAddsTheOutbox`, `TestOutboxStatementsThatFail` | `plugins/webhooks/outbox_internal_test.go` | the table, and the retry after a deadlock |
| `TestDeleteOlderReadsInBatches`, `TestDeleteOlderPauses`, `TestDeleteOlderPausesAfterADeadlock`, `TestDeleteOlderStopsInAPause` | same | the clean-up's batches and pauses |
| `TestInitReadsTheOutbox` | `plugins/webhooks/sender_internal_test.go` | the error that says to migrate |
| `TestSenderDelivers`, `TestSenderGivesUpAfterTheSchedule`, `TestRetryWaitHasJitter`, `TestSenderFollowsTheSecret` | same | one delivery, ten attempts, and a rotated secret |
| `TestSlowTargets`, `TestSenderWakesUp`, `TestSenderRestsWithoutAClaim` | same | the loop |
| `TestRowOfADeadSender`, `TestEndOfAnEventIsReportedOnce` | same | the lease, and one report for each end |
| `TestDeliveryIsOneTrace`, `TestClaimThatPanics`, `TestPollsAreNotTraced` | same | the spans of each outcome, and none for the polls and the clean-up |
| `TestSenderStops`, `TestSenderStopsDuringAStatement` | same | a stop during a request, a read, and a claim |
| `TestSenderOutlivesTheDatabase`, `TestSenderStatementsHaveALimit` | same | a database that fails, panics, or hangs |
| `TestCleanUpRunsWithoutTargets`, `TestCleanUpsAreSpread`, `TestCleanUpStopsInAPause` | same | the clean-up's timer |
| `WebhookOutbox`, `WebhookOutboxClaims`, `WebhookOutboxRemoval` | `tests/store/webhook_*_contract_test.go`, run by `TestStoreContract` | the statements on every backend |
| `WebhookOutboxSenders` | same | several replicas: each event arrives once |
| `WebhookOutboxEvents`, `WebhookOutboxConcurrentEvents` | same | a row for each target after a commit and none after a rollback, also while two replicas send and the clean-up runs |
| `TestWebhookCleanUpLeavesRoomForWrites` | `tests/store/webhook_clean_up_test.go` | user writes on SQLite during a clean-up of thousands of rows. Its database syncs to disk, as an application's does |
| `TestWebhooksRejectionStopsASignUp`, `TestWebhooksReceiverIsDown`, `TestWebhooksChangesASignUp`, `TestWebhooksStepUp` | `tests/plugins/webhooks_test.go` | callouts on real flows |
| `TestWebhooksBootChecksTheCallouts`, `TestWebhooksBootChecksTheTargets`, `TestWebhooksBootNeedsTheOutboxForEvents` | same | what fails a `Boot` |
| `TestWebhooksNamesThePluginOfAMissingPoint`, `TestWebhooksRefusesEveryTransactionPoint` | same | `pointOwners` and the `data.` rule against the real catalog |
| `TestWebhooksSendEventsUntilClose` | same | `Boot` and `Close` around the sender |
| `TestNoEventHoldsACredential`, `TestWebhooksSendTheEventsOfFlows` | `tests/plugins/webhook_events_test.go` | every after and failed point of core and the plugins, and the events of real flows |
| `TestWebhooks` | `tests/service/webhooks_test.go` | the built program on PostgreSQL. `CalloutsAndEvents` has two replicas and a receiver that goes down. `AReplicaIsKilled` waits for the real lease, about a minute |
| `TestCommands/*/Traces` | `tests/service/traces_test.go` | the built program sends a delivery over OTLP as one trace, and its log line has the trace's ID |
| `TestExampleReceiver` | `tests/image/receiver_test.go` | the receiver of `examples/service`, in the image that `compose.yaml` names |

The changes elsewhere have tests of their own:

| Test | File | Covers |
| --- | --- | --- |
| `TestPosterSendsAMessageAgainUnderItsID`, `TestPosterSendReturnsTheAnswer`, `TestPosterSendLimitsTheAnswer`, `TestPosterSendRefusesAnUnusableID`, `TestPosterSendWithoutAnAnswer` | `webhook/poster_test.go` | `Poster.Send` |
| `TestRedactionLooksInsideLists`, `TestRedactsKeyAgreesWithRedact` | `telemetry/telemetry_test.go` | the redactor |
| `TestContextWithoutSpans` | same | `ContextWithoutSpans` |
| `TestBackgroundWorkRunsUntilClose` and the other tests of the file | `tests/engine/background_test.go` | `core.BackgroundPlugin` |
| `TestAReadThatFailsPartwayIsAnError` | `tests/storage/broken_reads_test.go` | every SQL adapter, over a driver whose reads fail partway |
| `ReadsThatEndEarly` | `tests/store/ended_read_contract_test.go` | the same on each database |
| `TestFlowsRefuseAListTheyCannotRead` | `tests/plugins/broken_reads_test.go` | sign-ins and revokes |

`TestWebhooks` was checked against four breaks of the program, and failed for each: an event written outside the transaction, no redaction, a shorter lease, and a new `webhook-id` for each attempt.

The contracts open SQLite with `_synchronous=OFF`. With a sync for each commit, the test machine's disk held the write lock long enough to fail a contract that has nothing to do with the disk.
