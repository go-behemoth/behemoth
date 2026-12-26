# Architecture decision records

This directory holds the design decisions that shape Behemoth, in numbered files. A file holds one decision, or a group of related ones about the same component. The records answer the question "why is it built this way?", with the options that were rejected and the conditions under which a decision should change.

These instructions apply to every developer and contributor.

## Style

Behemoth records decisions as **Architecture Decision Records (ADRs)** in the Nygard/MADR style. The content follows the [Google developer documentation style guide](https://developers.google.com/style) (active voice, present tense, one idea per sentence, sentence-case headings). See [`docs_style_guide.md`](../../docs_style_guide.md) for the Behemoth-specific rules.

Behemoth adds three sections to the standard format: **Decision drivers**, **Invariants**, and **Revisit when**. See [Why these additions](#why-these-additions).

## When to write an ADR

Write an ADR when a decision meets any of these conditions:

- It is hard or expensive to reverse (for example, a file format, a public API shape, or a database schema).
- It affects more than one package or plugin.
- You considered more than one reasonable option.
- A future reader is likely to ask "why didn't we just do X?"
- It establishes a rule that other code depends on (an invariant).

Don't write an ADR for routine implementation choices, bug fixes, or decisions that are obvious from the code.

## Conventions

- One topic per file: keep each file in this directory, named `NNNN-short-title.md` (for example, `0007-ledger-snapshot-atomicity.md`). Numbers are sequential and never reused.
- Group related decisions. Before you add a file, look for a `Proposed` record on the same topic that the decision fits into. A decision with a long analysis, or one that others will cite by number, gets a file of its own.
- Keep small decisions out. A choice that concerns one file or one component, and that is cheap to change, stays in the "Design decisions" section of that component's page.
- Immutable once accepted. Never rewrite the substance of an accepted decision. Add a new record that supersedes it, and update the old record's status to `Superseded by NNNN`. You may fix typos and broken links in an accepted record.
- Status values: `Proposed`, `Accepted`, `Rejected`, `Deprecated`, `Superseded by NNNN`.
- Write for a reader with no context. That reader might be you in a year or a new contributor. Don't write "as discussed." Spell out the reasoning.
- Name the cost of the chosen option. A record that lists only benefits isn't trustworthy.
- Record rejected options too. Rejected ideas are the part most easily forgotten, and the part that stops someone from proposing them again.
- Link, don't copy. Link to code, issues, and other ADRs instead of pasting their contents.
- Submit it with the change. Include the ADR in the same pull request as the code that implements the decision, or in an earlier pull request with status `Proposed`.

## Template

Copy this into a new file named `NNNN-short-title.md`.

```markdown
# NNNN. Decision title (a short noun phrase or verb phrase)

- **Status:** Proposed | Accepted | Superseded by NNNN
- **Date:** YYYY-MM-DD
- **Affects:** packages or components, for example `core/migration`

## Context and problem

What situation forces a decision now? State the problem, not the solution.
Include the constraints and the current behavior. Link to the relevant code,
issues, or earlier decisions.

## Decision drivers

The criteria that matter, in priority order. For example:
- Never leave schema, ledger, and snapshot out of sync.
- Don't touch a developer's database unless they opt in.
- Keep the plugin API small.

## Options considered

### Option A: name
Short description.
- **Pros:** ...
- **Cons:** ...
- **Fails when:** the concrete scenario in which this option breaks.

### Option B: name
...

## Decision

Chosen - Option X.   (Open with "Chosen - ". Don't write "we chose" or "we accepted".)

## Rationale

Why X beats the others against the decision drivers. Address each rejected
option by name and say why it lost.

## Consequences

- **Gains:** ...
- **Costs and risks:** ...
- **Follow-up work:** issue links.

## Invariants (optional)

Rules that must stay true because of this decision, and what breaks if they don't.

## Revisit when

Concrete, observable triggers, not "someday." For example:
- A second database driver cannot provide full atomicity.
- Migration files regularly exceed N operations.
- Users ask for a one-step generate-and-apply flow.

## References

Links to code, issues, prior ADRs, external articles.
```

### Template for a group of decisions

A record that groups decisions keeps the header and the sections of the first template, except these: "Decisions" replaces "Options considered", "Decision", and "Rationale", and each decision has its own condition for a revisit.

```markdown
## Decisions

### A sentence that states the first decision

**Context:** What forces this decision.

**Options considered:**

- *Option one.* What it gives, and what it costs.
- *Option two.* ...

**Decision:** Chosen - option two. Why it beats the others.

**Revisit if:** A concrete trigger.

### A sentence that states the second decision
...
```

Refer to one decision of a group by the number and the heading: `See ADR-0025, "Data hooks run inside the write's transaction".`

## Why these additions

Behemoth's template extends the standard Nygard/MADR sections with the following.

- "Decision drivers" makes the criteria explicit and ranked. When two options both look reasonable, the ranking explains why one won, and lets a later reader check whether the priorities have changed.
- "Fails when" on each option forces a concrete reason an option was rejected. This is usually the detail you forget first, and the one that stops the same option from being re-proposed.
- "Invariants" suits Behemoth, where many decisions are rules that code elsewhere depends on (for example, "foreign keys are never inline in a create-table operation"). Recording what breaks if the rule is violated protects the rule from well-meaning refactors.
- "Revisit when" records the assumptions the decision depends on. Later, you can check whether those assumptions still hold, instead of guessing whether the decision is stale.

## Reference ADRs from code

Link code to its decision with a comment in this exact form:

```go
// See ADR-0007.
```

Add the reference where the decision shows up in the code, especially where the code looks surprising, restrictive, or inefficient. For example:

```go
// PathGenerateOnly is the default: Behemoth doesn't touch a developer's
// database unless they explicitly choose PathManaged. See ADR-0003.
cfg.Path = PathGenerateOnly
```

```go
// Foreign keys are always separate operations, never inline in
// CreateTable, to avoid circular table references. See ADR-0005.
bare.ForeignKeys = nil
```

Follow these rules:

- Use the format `ADR-NNNN` with four digits, so you can find every reference with a text search (`grep -r "ADR-0007" .`).
- Reference several records by listing them: `See ADR-0003, ADR-0005.`
- Keep the comment short. The comment states the constraint or the effect in one sentence, and the ADR holds the reasoning. Don't paste rationale into the comment.
- Put ADR references in comments on unexported code and in internal docs. Don't put them in doc comments on exported identifiers. API and website docs must stand alone, so state the observable behavior there and leave out the reference.
- Update references when a decision is superseded. When you supersede an ADR, search for its number and update the code comments that point to it, or add a pointer to the new record.

ADR references replace vague comments such as "per the earlier discussion" or "as decided previously," which a reader can't follow. A reference gives a stable, searchable link to the full reasoning.

## Index

Keep this list current, newest last.

| ADR | Title | Status |
|---|---|---|
| [0001](0001-reporting-a-hook-refusal.md) | Report a hook chain's error through one helper, with one code | Accepted |
| [0002](0002-deriving-external-jwt-keys.md) | Derive the signing keys of external JWTs from the master secret | Accepted |
| [0003](0003-remote-jwt-verification-and-outbound-calls.md) | Verify remote JWTs in `crypto` over a key source, and call other services through one client | Accepted |
| [0004](0004-carrying-the-caller-in-the-context.md) | Carry the caller of an operation in the context | Accepted |
| [0005](0005-treating-a-missing-caller-as-anonymous.md) | Treat a call without a caller as anonymous | Accepted |
| [0006](0006-requiring-declared-permissions.md) | Require a declared permission in every self-service flow and admin operation | Accepted |
| [0007](0007-layering-the-packages.md) | Lay out the packages in layers, with the plugin contracts in `core` | Accepted |
| [0008](0008-renewing-the-session-token-on-promotion.md) | Renew the session token when a pending session becomes active | Accepted |
| [0009](0009-recording-the-factors-of-a-session.md) | Record on each session the factors that authenticated it | Accepted |
| [0010](0010-bounding-concurrent-password-hashes.md) | Bound the password hashes that run at once in the hasher | Accepted |
| [0011](0011-ordering-session-cache-writes-by-row-version.md) | Order the session cache's writes by a version on the session row | Accepted |
| [0012](0012-failing-closed-when-a-rate-limit-count-fails.md) | Fail closed when a rate-limit count fails or is slow | Accepted |
| [0013](0013-building-plugins-from-a-configuration-file.md) | Build plugins from a configuration file through factories | Accepted |
| [0014](0014-reporting-a-failed-session-cache-write.md) | Report a revoke whose session cache write fails, and cap how long a session stays cached | Accepted |
| [0015](0015-reading-secrets-from-files-or-the-environment.md) | Read secrets from mounted files or the environment | Accepted |
| [0016](0016-retiring-a-version-of-the-master-secret.md) | Retire a version of the master secret once its owners have moved or dropped what depends on it | Proposed |
| [0017](0017-posting-mail-and-sms-as-signed-webhooks.md) | Post mail and SMS messages to a URL as Standard Webhooks | Accepted |
| [0018](0018-migrating-without-a-migration-folder.md) | Migrate a database without a migration folder | Proposed |
| [0019](0019-sizing-the-password-hash-bound-to-gos-memory-limit.md) | Size the default bound of password hashes to Go's memory limit | Accepted |
| [0020](0020-authenticating-services-with-keys.md) | Authenticate a calling service with a key that carries its permissions | Accepted |
| [0021](0021-calling-hook-handlers-over-http.md) | Call hook handlers in other processes over HTTP, and deliver events from an outbox | Accepted |
| [0022](0022-limiting-the-wait-for-the-session-cache.md) | Limit how long an operation waits for the session cache | Proposed |
| [0023](0023-refusing-a-deletion-that-cant-clear-the-session-cache.md) | Refuse a user's deletion that can't clear the session cache | Proposed |
| [0024](0024-migrating-the-schema.md) | Migrate the schema in reviewed steps, from declared tables | Proposed |
| [0025](0025-storing-models.md) | Write core tables through the store, inside one transaction with their hooks | Proposed |
| [0026](0026-running-hooks.md) | Give every hook point one phase, one owner, and one contract | Proposed |
| [0027](0027-serving-http-requests.md) | Keep HTTP a thin layer over flows, on a server the application owns | Proposed |
| [0028](0028-delivering-the-session-token.md) | Deliver the session token through a carrier in the HTTP layer | Proposed |
| [0029](0029-refusing-weak-settings.md) | Refuse a weak setting at start, and name each exception | Proposed |
| [0030](0030-limiting-rates.md) | Count attempts by named rules on the flows | Proposed |
| [0031](0031-signing-in-with-an-oauth-provider.md) | Trust an OAuth provider for the identity only, unless the application says more | Proposed |
| [0032](0032-identifying-users.md) | Let one plugin own each identifier, and store it only once confirmed | Proposed |
| [0033](0033-sending-links-and-codes.md) | Send links and codes through the application's senders | Proposed |
| [0034](0034-observing-behemoth.md) | Own the names of telemetry, and leave its backends to the application | Proposed |
| [0035](0035-running-behemoth-as-a-service.md) | Run the service as a program over the library, set up by one file | Proposed |
