# Webhooks plugin

This document explains how `plugins/webhooks` sends hook points to other services: how a callout changes or stops an operation, what a receiver sees, and what the plugin needed from the rest of Behemoth. [`webhooks_events.md`](webhooks_events.md) covers how an event is stored and delivered, and how several replicas share the work.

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

These invariants hold:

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

### A start fails without the table

**Context:** An operator can add a target to the file and forget the migration.

**Options considered:**

- *Log a warning, and store no events.* Sign-ups work, and nobody notices that the events are missing.
- *Start, and let the inserts fail.* A user event is written in the transaction of the user, so every sign-up fails.
- *Fail the start.*

**Decision:** The third, chosen by the maintainer. The error says to generate and apply the migration. The service finds a missing table before `Boot` does, with `migration.MissingTables`. Callouts don't use the table, so an application with callouts only starts without it.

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
