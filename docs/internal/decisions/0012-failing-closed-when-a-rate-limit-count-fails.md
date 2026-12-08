# 0012. Fail closed when a rate-limit count fails or is slow

- **Status:** Accepted
- **Date:** 2026-12-07
- **Affects:** `core` (`RateLimitConfig`, `FailureMode`, a new `RuleConfig`), `ratelimit` (`DefaultRateLimiter`), `errs` (the doc of `CodeServerBusy`), `engine` (Boot's checks and warnings), and every application, through the new default

## Context and problem

A rate-limit rule counts each attempt in the key-value storage of `BootConfig.KV` when it can count atomically (the Redis adapter), and otherwise in the `rate_limits` table. When the count fails, `RateLimitConfig.FailureMode` decides what happens to the request (`handleStoreFailure` in `ratelimit/limiter.go`):

- `FailOpen`, the default, logs a warning and lets the request through. An outage of the counter store turns off every limit, the sign-in limits included.
- `FailClosed` refuses the request with `429 rate_limited`, the error of a request over its limit, without `Retry-After`.
- Any other value fails open. The code compares the mode with `FailClosed`, and Boot doesn't check it, so a typo turns the limits off.

The table's counter gives up on a key after losing 32 concurrent updates in a row (`store/rate_limits.go`). That happens during a flood on the key, and under `FailOpen` the requests that give up pass.

The `FailClosed` refusal is a rejection (`errs.IsRejection`). When a hook rule refuses, the flow passes the error to `core.FailIfRejected`, which fires the flow's failed point. During an outage, each refused sign-in is recorded as an audited `auth.signIn.failed`. The client is told it sent too many requests, and alerts on 5xx answers see nothing.

Nothing bounds how long a count takes. Behemoth sets no request deadline, and net/http cancels a request's context only when the client goes away. A go-redis client respects a context's deadline only when `ContextTimeoutEnabled` is set, an option of the client the application builds. Otherwise it waits for a reply up to its `ReadTimeout`, 5 s by default. The table's counter can make 32 rounds of a read and a write. A slow store costs more than a failed one: each waiting request holds a goroutine, and with the table, a connection from the pool that sign-in's own queries use.

One mode covers every rule, so an application can't refuse sign-ins during an outage and let cheaper requests through. Every rule behemoth declares, except `username.available.route`, is a hook rule. A hook rule holds however the flow is reached, and one request can pass several: a magic link request counts `magiclink.request.address` and `magiclink.request.email`.

## Decision drivers

In priority order:

1. A limit holds when its store fails or slows down, unless the application chose to fail open for the rule.
2. A request waits a bounded time for each count.
3. An outage shows as one: a server error that 5xx alerts see, with no failed point and no audit event.
4. The application sets each rule's behavior by name, with data a file can carry, and Boot refuses a value it doesn't know.
5. A rule has as few settings as the drivers above allow.

## Options considered

### The default mode

- *Keep `FailOpen`.* Requests keep flowing during an outage. Fails driver 1: a Redis outage, or a flood that exhausts the table's counter, turns the sign-in limits off.
- *Make the mode a required setting.* Boot fails until the application picks a mode. Every application writes one more line, and a file that leaves the mode out doesn't start.
- *Fail closed for the rules a plugin marks as security rules, and open for the rest.* The plugin's author decides how the application behaves in an outage, and a rule nobody marked fails open.
- *Make `FailClosed` the default.* Fails when the application would rather serve unlimited requests during an outage than refuse them. It then sets `FailOpen`, for every rule or for some.

### The refusal

- *`429 rate_limited`, as today.* A rejection, with the costs above.
- *`503` with a new code,* such as `rate_limiter_unavailable`. A client handles it as it handles `server_busy`. The code tells every caller, an attacker included, that the limits are down.
- *`503 server_busy`,* the refusal of [ADR-0010](0010-bounding-concurrent-password-hashes.md), whose category, `unavailable`, is not a rejection. The code shipped in v0.2.0 for a busy password hasher, so its meaning widens.

### Where the mode is set

- *Per route.* A hook rule also runs when a flow is called from code, the CLI or another plugin, and those calls have no route to carry the setting. A route can also pass several rules.
- *On the rule, by the plugin that declares it.* With fail closed as the default, a plugin would only ever declare fail open, which is the application's decision.
- *Per rule, in two more maps,* `FailureModes` and `Timeouts`, next to `Limits` and `Disabled`. Breaks nothing. A rule's settings are spread over four maps with the same keys.
- *Per rule, in one map of rule settings* that replaces `Limits` and `Disabled`. One entry holds everything about a rule. Breaks applications that set `Limits` or `Disabled`.

### A slow store

- *No timeout in behemoth.* The store's client bounds the wait. Fails driver 2: a go-redis client waits 5 s by default, and nothing bounds the table's counter.
- *A timeout with its own action, per rule,* so that a rule can fail open on an error (the store is down) and closed on a timeout (the store is overloaded). Each rule then needs two modes, where one covers every case known today.
- *A timeout that applies the rule's mode,* so that a slow store is handled as a failed one. An application can't fail open on an error and closed on a timeout.

## Decision

Chosen - `FailClosed` as the default, a `503 server_busy` refusal, a mode and a timeout per rule in one map that replaces `Limits` and `Disabled`, and the rule's mode applied to a timeout as to an error.

```go
type RateLimitConfig struct {
	FailureMode FailureMode   // empty: FailClosed
	Timeout     time.Duration // zero: 500 ms, and Boot warns
	Rules       map[string]RuleConfig
}

// RuleConfig changes the rule that its key in RateLimitConfig.Rules names.
type RuleConfig struct {
	Limit       Limit         // zero: the limit the rule declares
	Disabled    bool
	FailureMode FailureMode   // empty: RateLimitConfig.FailureMode
	Timeout     time.Duration // zero: RateLimitConfig.Timeout
}
```

- Only `FailOpen` lets a request through after a failed or late count.
- The refusal is an unavailable error with `CodeServerBusy` and `Retry-After: 1`. A new `errs.NewServerBusy` builds it, and the hasher uses it too, so both refusals carry one message. The doc of `CodeServerBusy` widens to an operation the server can't take now.
- `evaluate` bounds its wait for `Limiter.Allow`, so the bound covers both counter stores and a rule's own limiter. The count runs under a context that ends at the deadline, and `evaluate` stops waiting at the deadline even when the store ignores the context.
- A count that stops because the caller's own context ended returns that context's error. No mode applies, and the metric counts it as `result="canceled"`, apart from store errors.
- `behemoth.ratelimit.checks` counts a timeout as `result="timeout"`, and the limiter logs it with a message of its own.
- Boot fails on a name that no rule has, a mode it doesn't know, a negative timeout, and a `Limit` other than zero without a positive `Max` and `Window`.
- Boot logs a Warn line while `RateLimitConfig.Timeout` is zero, the default for every rule without a timeout of its own. The line names the 500 ms default and asks for a value measured against the store. Setting the timeout, even to 500 ms, removes the line. A second Warn line names each rule the application set to fail open or disabled.

## Rationale

`FailClosed` meets driver 1 for every rule, with nothing for the application to write. A required setting also meets it, at the price of a line in every application. Marking security rules in the plugins puts the choice with the plugin's author and leaves every unmarked rule open.

`503 server_busy` meets driver 3: the router logs it at Warn, clients and alerts see a server error, and no failed point fires. For a client, the code keeps the meaning it shipped with, as [`http_contract.md`](../guidelines/http_contract.md) requires: the server can't take the request now, so wait for `Retry-After` and try again. Only the cause on the server widens. A separate code would tell an attacker which part is down.

The settings are per rule because the rule is what behemoth names and checks: `Limits` and `Disabled` are keyed by rule name, and a hook rule has no route. One map keeps all of a rule's settings in one entry, which is also how a configuration file would list them. The break costs less now than later, because the next release already breaks compatibility with `Boot`'s return type and the removal of `Mailer.Close`.

One mode for errors and timeouts keeps a rule's failure handling to one setting. A flood is the usual cause of a slow store, so failing open on a timeout would turn the limit off during the flood. The timer is needed besides the context's deadline because the application's go-redis client may ignore the deadline. The default of 500 ms is far above a healthy store's latency and far below go-redis's 5 s.

## Consequences

- **Gains:**
  - A failed or slow store no longer turns the limits off unless the application chose that, and a flood that exhausts the table's counter is refused.
  - A request waits at most the rule's timeout for each count.
  - An outage shows as `503`s and Warn lines, with no failed point and no audit event.
  - Each rule can have its own limit, mode and timeout, set by name with data.
- **Costs and risks we accepted:**
  - Removing `Limits` and `Disabled` breaks applications that set them.
  - Applications that set `FailClosed` in v0.2.0 get `503 server_busy` in place of `429 rate_limited`. Applications that kept the default now fail closed.
  - A deployment whose counter store doesn't work refuses every request a rule covers, from the first one, and Boot doesn't detect it. Before, it ran without limits.
  - `server_busy` no longer tells a client's developer which part is busy. The server's logs do.
  - An attempt that the store writes after the deadline still counts, so a refused request can use one attempt of its key's budget.
  - Each count runs in a goroutine of its own. When the store ignores the context, the goroutine and its connection stay busy after the deadline, until the store's own timeout: 5 s for a go-redis client.
  - A request that passes several rules can wait one timeout for each. During an outage, every request a rule covers waits the full timeout before its mode applies.
  - A timeout set too tight refuses users when the store is only busy.
  - Boot warns on every start until the application sets `RateLimitConfig.Timeout`, even when every rule has a timeout of its own: the default still covers the rules a plugin added later.
- **Follow-up work:**
  - A separate action for a timeout, per rule, for an application that wants to fail open on an error and closed on a timeout. It doubles a rule's failure settings, so it waits for an application that needs it.
  - A circuit breaker in each replica: after several failed or late counts in a row, skip the store for a few seconds and apply the mode at once. It removes the waits during an outage.
  - A probe of the counter store in a readiness check, so a missing table shows before the first sign-in.
  - Check the 500 ms default against measurements under load.

## Invariants

- A refusal after a failed or late count is `CategoryUnavailable`, never `CategoryRateLimited`. As a rejection it would fire the flow's failed point, and an outage would be audited as refused sign-ins.
- A request passes a failed or late count only when the rule's mode is `FailOpen`. A comparison with `FailClosed` would make any value that Boot missed fail open.
- Every count goes through the bound in `evaluate`. A count outside it can wait without limit.

## Revisit when

- An application needs a timeout to act differently from an error.
- Measurements show the default timeout refusing requests under normal load.
- Outages happen often enough that waiting the full timeout on each request matters. Build the circuit breaker then.
- The standalone service's file format can't carry `Rules` as it is.

## References

- `ratelimit/limiter.go`: `NewDefaultRateLimiter`, `evaluate`, `handleStoreFailure`, `countCheck`
- `core/ratelimit.go`: `RateLimitConfig`, `FailureMode`, `Limiter`
- `store/rate_limits.go`: `IncrementRateLimit`, `rateLimitAttempts`
- `errs/errors.go`: `IsRejection`, `CodeServerBusy`, `NewUnavailable`
- `core/plugins.go`: `FailIfRejected`
- [`../ratelimit/rate_limiter.md`](../ratelimit/rate_limiter.md)
- [ADR-0010](0010-bounding-concurrent-password-hashes.md): `CategoryUnavailable` and the `server_busy` refusal
- [`../guidelines/http_contract.md`](../guidelines/http_contract.md): a shipped code keeps its meaning and its status
- [`../guidelines/service_ready_components.md`](../guidelines/service_ready_components.md): settings as data, and a wrong value fails at start
