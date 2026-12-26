# 0030. Count attempts by named rules on the flows

- **Status:** Proposed
- **Date:** 2026-12-26. Each decision was made earlier, when its component was built.
- **Affects:** `ratelimit`, `core`, `httpapi`, every plugin that declares a rule

## Context and problem

Sign-in and the routes like it need a limit of the form "at most N attempts per window for each key". The counters live in the application's database or its key-value storage, and several replicas share them. A flow can be called without HTTP, and its limit has to hold there too.

This record holds the decisions about the algorithm, where a rule is attached, what it counts by, and what a refusal records. [`rate_limiter.md`](../ratelimit/rate_limiter.md) describes the limiter.

## Decision drivers

In priority order:

1. A limit holds however the flow is reached.
2. Counting works on every database and on Redis with one small operation.
3. A refused attempt costs less than an accepted one.
4. A rule that Behemoth can't honor is refused at start.

## Decisions

### Fixed window first

**Context:** No algorithm counted. The limits core needs are "at most N attempts per window per key" on sign-in and similar routes.

**Options considered:**

- *Fixed window.* One counter per key. The counter existed already, tested on every database. Allows a burst across the boundary.
- *Sliding window counter.* No boundary burst. Two counters per key and a weighted sum, which is a new table shape and a Redis script.
- *Sliding window log.* Exact. One row per attempt, heavy on a database.
- *Token bucket.* A burst, then a steady rate. Fractional state and a timestamp per key, updated atomically: a Redis script and a new compare-and-swap on SQL.

**Decision:** Chosen - fixed window. For throttling password guesses, up to twice `Max` in a short span at a boundary is acceptable. `Limiter` stays an interface, so another strategy is a second implementation and a second name.

**Revisit if:** a limit has to hold exactly across a boundary, or an API-style limit needs smooth traffic.

### A rule names its algorithm; `Boot` builds the limiter

**Context:** Rules held a ready `Limiter` value and are declared during `Prepare`, before a store or key-value connection exists. A limiter that counts needs one.

**Options considered:**

- *Pass the counter to `Limiter.Allow`.* The smaller change. Every algorithm is then tied to the fixed-window counter's shape.
- *Rules name a strategy and `Boot` builds it.* `Prepare` stays free of connections, and each algorithm can take the storage it needs. Rules can't name a strategy core does not know.
- *Both a name and an optional `Limiter` on the rule.* The name for what core builds, the instance for what it doesn't.

**Decision:** Chosen - both a name and an optional `Limiter` on the rule. An empty name means the fixed window, so a rule that only sets a `Limit` works.

### A hook rule keys on `Values`, not on the payload

**Context:** `KeyFunc` receives the `HookContext`. On `auth.signIn.before` the email was in the payload only, so a rule could count per client address and not per account. An address-based key is also empty when the flow runs without a request, which is the case hook rules exist for.

**Options considered:**

- *Pass the payload to `KeyFunc`.* Every key in the payload becomes available with no code at the firing site. It changes the signatures of `KeyFunc` and `RateLimiter.CheckHookLimit`. Each rule reads untyped keys and has to normalize what it reads: two rules on sign-in could disagree on whether `Ada@Example.com` is `ada@example.com`. A renamed payload key turns a rule's key into `""` without an error.
- *The firing site publishes the values in `Values`.* No signature changes. The site normalizes once and decides what is safe to count per. A rule can only key on what a site chose to publish, so each site has a short published list to keep. The entries are visible to handlers and are copied into nested operations.

**Decision:** Chosen - the firing site publishes the values in `Values`. It is what `SignOut` and the data hooks already did with the session id and the row id, and the published list is small: one or two entries per site. The sites covered are the ones that create something a caller can ask for repeatedly: sign-up, sign-in, session create and token issue.

**Revisit if:** rules need payload fields that sites keep having to add one by one, or a plugin's own firing sites find publishing a burden. The payload can be passed as well; the two do not exclude each other.

### The limits per address are hook rules

**Context:** Core's limits per client address, and each plugin's, were route rules: matched by method and path, and applied by the router. A flow called from anywhere else, such as an application's GraphQL resolver or another transport's wrapper, ran without them. A hook rule could not count per address, because it had no resolved address: only the raw request, without the router's proxy settings.

**Options considered:**

- *Keep the route rules and document that an application exposing a flow itself limits it.* No change. Every wrapper has to repeat the limit, against the guideline that a protection belongs to the operation.
- *Hook rules on the flows' before points, keyed by the caller's address.* Every call of a flow counts, however it arrived. The authentication stage puts the address on the caller first. A hook rule runs after the input is decoded, where a route rule ran before.
- *Both.* Two counts for one HTTP request, and the hook rule alone for other transports.

**Decision:** Chosen - hook rules keyed by the caller's address, with `core.KeyByClientIP`, under names that end in `.address`. The old route rules are removed. A flow without a before point keeps its route rule (`username.available.route`). Sign-in has one core rule keyed by address and method in place of a route rule per plugin, so each method keeps a count of its own. Hook rules are cumulative and can't be overridden by a more specific rule, so `RateLimitConfig` changes any rule by name.

**Revisit if:** the cost of decoding before the limit matters, such as a flood of large bodies. A route rule with a higher limit in front would bound it.

### The route half counts through `CheckRule`

**Context:** `RateLimiter.CheckRouteLimit` took a `RouteRateLimitRule` and the `*http.Request`, and resolved the client's address itself. The rate limiter's package depended on HTTP, and the router's types could not leave `core` while the rate limiter's contract named them. A second transport that wanted a limit of its own had no way to count against a named rule.

**Options considered:**

- *Keep `CheckRouteLimit`, and move the rate limiter's route half to the HTTP package.* The HTTP package would repeat the counting: the limiter per algorithm, `RateLimitConfig`, the failure mode, the metric, and the audit event.
- *A counting call that takes a rule's name and a key.* The router matches the request and computes the key, and the rate limiter counts as it does for hook rules. The rule's counting part is declared under its name, so names, `HasRule`, and `RateLimitConfig` cover every rule.

**Decision:** Chosen - a counting call that takes a rule's name and a key: `RateLimitRule`, `RateLimitCatalog.DeclareRule` and `Rule`, and `RateLimiter.CheckRule`. Part 2 of [`../plans/package_layout.md`](../plans/package_layout.md) moved the route rules to `httpapi`, which declares their counting part through `DeclareRule`.

**Revisit if:** a transport needs a key that the rate limiter computes, such as one that reads the counter store. Today every transport has its key before it counts.

### Lockout is declared and rejected

**Context:** `ActionLockout` was documented as blocking a key for `LockoutFor`, whatever the window does. `evaluate` only replaced the retry-after it returned with `LockoutFor`. Nothing was stored, so with a 1-minute window and a 15-minute lockout a client that ignored the header was let in after a minute. The lockout held only for clients that obeyed it. No core rule used the action.

**Options considered:**

- *Build it.* A second key per rule key, `lockout:<key>`, that lives for `LockoutFor`. It needs a "set if absent, with expiry" on both counter backends, which `AtomicIncrementer` does not have, and one more read on every attempt. Nothing needs a lockout yet.
- *Remove the action and `LockoutFor`.* Nothing can ask for what it does not get. The rule types change now and again when the lockout is built.
- *Keep the types and reject the rule.* `checkRateLimitRule` refuses `ActionLockout` at `Prepare`, so the mistake is found at startup and not in production. The rule types keep their shape.

**Decision:** Chosen - keep the types and reject the rule. The same check refuses an action it does not know, which before was treated as a rejection without a word. The retry-after swap is removed from `evaluate`; its `action` and `lockoutFor` parameters stay, unread, so the call sites don't change when the lockout is built.

**Revisit if:** a rule needs a penalty longer than its window. Decide the key with it: a lockout per account lets anyone lock a user out for the whole `LockoutFor`, which is worse than the same trade for a plain limit (see [`rate_limiter.md`](../ratelimit/rate_limiter.md#what-a-hook-rule-can-key-on)).

### One audit event per window

**Context:** `evaluate` recorded a `ratelimit.exceeded` event for every refused attempt. With the database recorder, the default, that is one insert into `audit_log` per refused request. A client that kept sending past its limit made Behemoth write at the rate it sent, which the limit was meant to prevent, and filled the table with identical rows. `behemoth.ratelimit.checks{result="limited"}` already counted every refusal.

**Options considered:**

- *Drop the event.* The metric counts refusals, but by rule only. The audit log would no longer say which address or account was limited, and when.
- *Sample the refusals.* Fewer rows, but which ones are kept is chance, and a query can't tell a limited client from one that was not sampled.
- *Record the first refusal of each window.* One row per rule, key, and window, however many attempts follow. The counter already tells: its count is `Max+1` exactly once per window, on every replica. `Limiter.Allow` returned only a boolean and a retry-after, so the answer needed a field for it.

**Decision:** Chosen - record the first refusal of each window. `Allow` returns a `core.LimitDecision` with `FirstRefusal`, which `FixedWindow` sets when the count is `Max+1`. The signature changed before any release had the interface. The lockout, when it is built, sets its key on the same signal.

**Revisit if:** an application needs the number of refusals per key, not per rule. The event could then carry the count when the window ends, which needs a sweep that nothing schedules today.

## Consequences

Gains:

- An application changes any rule by its name.
- A second transport counts against the same rules.
- A flood past a limit adds one audit row per window.

Costs and risks:

- A client can send up to twice the maximum across the boundary of two windows.
- A request's body is decoded before a hook rule counts it.
- A rule can only count by a value that its firing site publishes.
- There is no penalty longer than a window yet.

## Invariants

- A protection of an operation is a hook rule on its flow. As a route rule it would be missing on every other transport.
- A firing site publishes a value in the form a rule counts by, such as a normalized email. Two spellings would otherwise get two counts.
- A rule with an action that isn't built fails `Prepare`.

## References

- [ADR-0012](0012-failing-closed-when-a-rate-limit-count-fails.md): what happens when a count fails
- [`transport_neutral_flows.md`](../guidelines/transport_neutral_flows.md)
