# 0034. Own the names of telemetry, and leave its backends to the application

- **Status:** Proposed
- **Date:** 2026-12-26. Each decision was made earlier, when its component was built.
- **Affects:** `telemetry`, `telemetry/adapters`, `dispatch`, `store`, `engine`

## Context and problem

Behemoth produces logs, audit events, metrics, and traces. Applications already have a stack for the three operational ones. The audit log records who did what, so it belongs in the database, with the data it describes.

This record holds the decisions about the interfaces, how reliable an audit event is, whom it names, and what may appear in a log. [`telemetry.md`](../telemetry/telemetry.md) describes the result.

## Decision drivers

In priority order:

1. An audit event and the write it describes agree.
2. The root module depends on the standard library alone.
3. Names stay the same whatever the backend.
4. Logs hold no email addresses by default.

## Decisions

### Telemetry is a thin taxonomy over external backends

**Context:** Behemoth needs logs, audit events, metrics, and traces, and applications already run a logging and observability stack of their own.

**Options considered:**

- *Depend on the OpenTelemetry API in the root module.* One standard interface for all three signals. Every user of Behemoth pulls in the OpenTelemetry dependency tree, including those who only want stdout logs.
- *Take a `*slog.Logger` directly and define nothing for metrics and traces.* No interface to maintain for logging. Leaves metrics and tracing without a seam, and call sites pick field names freely.
- *Define small interfaces and a naming taxonomy in core, with backends as adapters.* More code to maintain. The root module stays on the standard library, and the names (field keys, event types, metric names) are owned by Behemoth and stay the same across backends.

**Decision:** Chosen - define small interfaces and a naming taxonomy in core, with backends as adapters, the same split as the error taxonomy and the storage adapters. Core ships the slog-backed logger; OpenTelemetry lives in `telemetry/adapters/otel` with its own `go.mod`. Jaeger is reached through the OpenTelemetry adapter over OTLP and has no adapter of its own.

**Revisit if:** the interfaces start to mirror the OpenTelemetry API method for method, at which point depending on it directly is simpler.

### Audit is recorded by default

**Context:** `BootConfig.Telemetry == nil` used to mean a no-op audit recorder. An application that configured nothing had no audit trail, and no schema declared `audit_log`.

**Options considered:**

- *Opt-in.* Keeps the default as it was and adds no writes. An application finds out it has no audit trail when it first needs one.
- *On by default, with an opt-out.* `audit_log` is a core table and the database recorder is the default. Each audited action costs one extra insert, and the table grows until the application purges it.

**Decision:** Chosen - on by default. `audit_log` is declared by core and created by the migration engine like the other core tables. When `Telemetry.Audit` is nil, `Boot` uses the database recorder. An application opts out, or sends events elsewhere, by setting `Telemetry.Audit` to another recorder (a no-op recorder is exported for this).

**Revisit if:** the extra insert shows up as a measurable cost on the sign-in path.

### Audit rows for data writes commit with the write

**Context:** An audit event recorded after the commit is lost if the process stops between the commit and the callback. An event recorded before commit through a separate connection can describe a row that was rolled back.

**Options considered:**

- *Best effort everywhere.* One code path. A crash at the wrong moment loses the record of a user being created or changed.
- *In the transaction for data writes, best effort elsewhere.* The dispatcher records through the transaction-bound store (`hctx.Tx`) when there is one. Needs the recorder to accept a transaction-bound store, and `RunAfterTx` to record where it deliberately did not.
- *An outbox table drained by a worker.* Reliable for every event. Needs a background worker, which Behemoth does not run.

**Decision:** Chosen - in the transaction for data writes, best effort elsewhere. Events for data points are written inside the write's transaction and commit or roll back with the row. Events with no transaction (a failed sign-in, a rate-limit rejection, an applied migration) are best effort: a failed write is logged at Error and counted, and the request proceeds.

**Revisit if:** a compliance requirement needs every event to be durable, which would call for the outbox or a fail-closed mode.

### A failed in-transaction audit write fails the write

**Context:** The audit insert runs in the user write's transaction. It can fail on its own (a missing table, a full disk).

**Options considered:**

- *Log it and let the write commit.* The user is created and the audit row is not, which is the gap in-transaction recording exists to close. On PostgreSQL it is also not possible without a savepoint: a failed statement aborts the transaction.
- *Return the error.* The write fails with the audit insert. A broken audit table stops sign-ups.

**Decision:** Chosen - return the error. The data points promise that the row and its event commit together, and an audit log that silently misses writes is worse than a visible failure.

**Revisit if:** availability of sign-up has to outrank the audit trail, which would call for a configuration switch.

### The actor of a write is derived, not passed

**Context:** The dispatcher has to say who did something, and no firing site passes an actor.

**Options considered:**

- *Add an actor to `HookContext`.* Explicit. Every firing site and every caller of a flow would have to set it, and most have nothing to set: sign-in has no session until it succeeds.
- *Derive it from the request's session and the operation's subject.* No change at firing sites. The rule for unauthenticated success (the subject's user is the actor) is a convention and is wrong for an operation one user performs on another without a session on the request.

**Decision:** Chosen - derive it from the request's session and the operation's subject. With `RequireSession` on a route the actor is exact. Without a session the rule is right for the two flows that have none by nature.

**Revisit if:** an admin flow acts on other users through code paths that carry no session, at which point an explicit actor on the context is needed.

That point has come: the actor is now the caller on the context, which the authentication stage sets for a request and code sets with `identity.System`. The rule for unauthenticated success still applies to an anonymous caller. See the next decision.

### The delegate is two columns, and the actor stays the principal

**Context:** A caller can act for someone else: an impersonating user, or a job that runs a flow for a user (`identity.System(name).For(userID)`). The event has to say both who the action was done as and who did it.

**Options considered:**

- *The delegate as the actor, and the principal in `Metadata`.* No schema change. A query by `ActorID` for the user would miss what was done as them, and a key in `Metadata` can't be filtered on.
- *The principal as the actor, and the delegate in `Metadata`.* No schema change. The delegate can't be filtered on either, and `Metadata` is redacted like log fields.
- *Two nullable columns, `delegate_type` and `delegate_id`.* The principal stays the actor, as the session row stores the impersonated user in `user_id`, and the delegate is a value of its own. Both columns are additions, so the previous version of Behemoth keeps working against the new schema.

**Decision:** Chosen - two nullable columns. `AuditFilter` does not filter on the delegate yet; that is a field to add when a query needs it.

**Revisit if:** a caller chain longer than one delegate appears, such as an agent acting for a service acting for a user.

### Email addresses in logs

**Context:** Logs are often shipped to third-party services and kept under looser access control than the database. An email address identifies a person; a user ID does not without database access.

**Options considered:**

- *Log emails.* Easiest to debug from logs alone. Spreads personal data into every log sink.
- *Log user IDs only.* Logs hold no personal data by default. Debugging a sign-in problem for a known email needs a lookup of the ID first, or the audit log.

**Decision:** Chosen - logs carry user IDs only by default. Audit rows keep the email, because the audit log is in the application's database and is the record of who did what. A logging option lets an application allow emails in logs.

**Revisit if:** other personal fields (IP address, user agent) need the same treatment in logs.

### Counting flows in the dispatcher

**Context:** Sign-ins, sign-ups, sessions, and tokens have to be counted with their outcome. The code that produces them is spread over a plugin and two managers.

**Options considered:**

- *Count at each site.* The site knows everything, including which plugin it is. Every flow and every future plugin has to remember to count, in the same names, on every exit path.
- *A metric declaration on `HookPointDef`, like `AuditSpec`.* Plugins could have their own points counted. It adds to the hook declaration API for a need no plugin has yet.
- *A table in core from point to counter.* Every dispatch of a core point is counted once, whoever fired it, with no new API. Only core points are covered.

**Decision:** Chosen - a table in core from point to counter. The after and failed points already mark exactly the moments to count, and the audit events are produced at the same place from the same data.

**Revisit if:** plugins want their points in the catalog, which would turn the table into a declaration on the point.

## Consequences

Gains:

- An application that configures nothing has an audit trail.
- A user row and its audit event commit or roll back together.
- Every sign-in method is counted without code of its own.

Costs and risks:

- Each audited action costs an insert, and the table grows until the application purges it.
- A broken audit table stops sign-ups.
- Events without a transaction can be lost.
- Finding a user's log lines by email needs a lookup of the ID first.

## Invariants

- An event for a data point is written in the transaction of its write. Outside it, a crash loses the event, or the event describes a row that was rolled back.
- The actor of an event is the principal, and a delegate has columns of its own. A query for a user then finds what was done as them.
- A log carries user IDs and no email addresses unless the application allows them.

## References

- [ADR-0004](0004-carrying-the-caller-in-the-context.md): the caller
- [ADR-0014](0014-reporting-a-failed-session-cache-write.md): the failure of a cache write
- [`audit.md`](../telemetry/audit.md), [`metrics.md`](../telemetry/metrics.md), and [`plan.md`](../telemetry/plan.md)
