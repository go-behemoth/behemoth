# Rate limiter

This document explains how rate limiting works: how a rule becomes a check, what a rule does when its count fails or is slow, the fixed-window algorithm, and what is not built. [`counters.md`](counters.md) covers the two places counters are kept, Redis and the `rate_limits` table.

The code lives in:

- `core/ratelimit.go`: `RateLimitAlgorithm`, `Limiter`, `LimitDecision`, `Limit`, `RateLimitRule`, `HookRateLimitRule`, `KeyByValues`, `KeyByClientIP`, `FailureMode`, `DefaultRateLimitTimeout`, `RateLimitConfig`, `RuleConfig`, `AtomicIncrementer`, `RateLimiter`
- `httpapi/ratelimit.go`: `RouteRateLimitRule`, `DeclareRouteRules`, `BestRouteMatch`
- `ratelimit/fixed_window.go`: `FixedWindow`, the one algorithm
- `ratelimit/limiter.go`, `ratelimit/catalog.go`: `DefaultRateLimiter`, `NewDefaultRateLimiter`, `DefaultRateLimitCatalog`, `resolveRateLimitStore`, `dbCounterStore`
- `httpapi/router.go`: `Router.ApplyRateLimiting` and `rateLimitWrap`, which apply route rules
- `engine/init.go`: `CoreDeclareRateLimitRules`
- `store/rate_limits.go`: `IncrementRateLimit`, `PurgeExpiredRateLimits`
- `storage/adapters/redis/redis.go`: `RedisAdapter.Increment`
- `models/rate_limit.go`: the `rate_limits` table

## Status

| Piece | State |
|---|---|
| Rule declaration and matching (`RateLimitCatalog`, `BestRouteMatch`) | works |
| `DefaultRateLimiter.evaluate`: refusal, a wait bounded by the rule's timeout, the failure mode, one audit event per window | works |
| Fixed-window algorithm (`ratelimit.FixedWindow`) | works |
| Database counter (`Store.IncrementRateLimit`) | works; used when no key-value storage can count |
| Redis counter (`RedisAdapter.Increment`) | works; used when Redis is the configured key-value storage |
| Core rules | three hook rules per client address: sign-in and sign-up, each 10 attempts a minute per method, and session token issues, 30 a minute |
| Changing a rule by name (`RateLimitConfig.Rules`): its limit, whether it is off, its failure mode and its timeout | works, for route and hook rules |
| Lockout (`ActionLockout`) | Not built. The catalog rejects a rule that asks for it; see [Building the lockout](#building-the-lockout) |
| Sliding window, token bucket | Not built |
| Removal of old database counters | built: `Store.Purge`, on a timer when `BootConfig.Purge` has an interval |

## How a check flows

A check passes through these steps:

1. A rule is declared at `Prepare` time: a `HookRateLimitRule` (attached to a before-phase hook point), which a plugin declares in `Declare`, or an `httpapi.RouteRateLimitRule` (matched by method and path), which a plugin returns from `httpapi.RouteRulesPlugin`. `Prepare` declares a route rule's counting part, a `RateLimitRule`, under its name (`httpapi.DeclareRouteRules`; see [A transport counts its own rules](#a-transport-counts-its-own-rules)). Each carries a `Limit{Max, Window}`, the name of an algorithm, and an action. The catalog rejects an unknown algorithm name, a limit without a positive `Max` and `Window`, and any action other than `ActionReject` (the empty value means `ActionReject`).
2. At `Boot`, `NewDefaultRateLimiter` checks `RateLimitConfig` (`checkRateLimitConfig`): the names in `Rules` against the catalog (`HasRule`), each limit, each failure mode, and each timeout. It picks the counter storage (`resolveRateLimitStore`), and builds one `Limiter` per algorithm over it (`newLimiters`).
3. At request time `DefaultRateLimiter` (`CheckHookLimit`, or `CheckRule` for a route rule) applies `RateLimitConfig` to the rule (`settingsFor`). It skips a rule whose entry in `Rules` turns it off. The limit, the failure mode, and the timeout come from the entry, else from `RateLimitConfig`'s defaults, else from Behemoth's: the declared limit, `FailClosed`, and `DefaultRateLimitTimeout`. It builds the key as `<rule name>:<KeyFunc result>`, for example `core.signin.address:1.2.3.4|emailpassword`, and `limiterFor` picks the rule's limiter. A hook rule's `KeyFunc` also returns whether the rule applies; when it does not, the rule is skipped and the steps below don't run for it.
4. `evaluate` calls `limiter.Allow(ctx, key, limit)` through `allowWithin`, which waits no longer than the rule's timeout. `Allow` returns a `core.LimitDecision`: whether the attempt is allowed, the retry-after, and whether it is the window's first refusal.
5. If the attempt is not allowed, it returns a `rate_limited` error with a retry-after: the time left in the window. The router answers `429` and sets `Retry-After` to that time in whole seconds, rounded up. On the window's first refusal (`FirstRefusal`) it also records a `ratelimit.exceeded` audit event (outcome `denied`, best effort) with the rule's name, the counter key, and the client address. The later refusals of the window are counted in `behemoth.ratelimit.checks` and not recorded; see [ADR-0030](../decisions/0030-limiting-rates.md). With `AuditConfig.OmitIPAndAgent` the event has neither the address nor the key, which for a rule per address is the address.
6. If `Allow` fails, or takes longer than the rule's timeout, the rule's failure mode decides (`countFailed`): `FailClosed`, the default, refuses the request with `server_busy`, and `FailOpen` lets it through. If the caller's context ends first, the check returns the context's error and no mode applies. See [A failed or slow count](#a-failed-or-slow-count).

Route rules and hook rules differ in one way. For a route, the single most specific matching rule applies. For a hook point, every declared rule is evaluated and all must pass.

### A transport counts its own rules

A route rule has two halves. Matching a request to a rule, and computing what the request counts per, need the request: the method, the path, and `KeyFunc(r, ip)`. Counting needs only the rule's name, its limit and strategy, and a key. The router does the first half and the rate limiter the second:

```go
type RateLimitRule struct { // core: what the rate limiter counts with
	Name       string
	Limit      Limit
	Algorithm  RateLimitAlgorithm
	Limiter    Limiter
	Action     RateLimitAction
	LockoutFor time.Duration
	Disabled   bool
	Owner      string
}

DeclareRule(rule RateLimitRule) error                 // RateLimitCatalog
Rule(name string) (RateLimitRule, bool)               // RateLimitCatalog
CheckRule(ctx context.Context, name, key, ip string) error // RateLimiter
```

- `httpapi.DeclareRouteRules` declares each route rule's `RateLimitRule` (`RouteRateLimitRule.RateLimitRule`) under the same name, so names stay unique across hook and route rules, and `HasRule` and `RateLimitConfig` know every rule. `Prepare` keeps the route rules on `PreparedApp.RouteRules` for the router.
- `rateLimitWrap` resolves the client's address, calls `KeyFunc`, and passes the rule's name, the key and the address to `CheckRule`. `CheckRule` looks the rule up, skips it when it is declared `Disabled` or turned off in `RateLimitConfig.Rules`, and evaluates it like a hook rule. An undeclared name is a configuration error.
- The address is passed for the audit event. A route rule runs before the authentication stage, so the request has no caller yet to read it from.

`ratelimit` holds no HTTP type, and another transport that limits calls by a rule of its own declares a `RateLimitRule` and calls `CheckRule` the same way.

### A rule names its algorithm

```go
type RouteRateLimitRule struct {
	// ...
	Algorithm RateLimitAlgorithm // "" means AlgorithmFixedWindow
	Limiter   Limiter            // optional: the rule's own, used instead
}
```

A `Limiter` needs somewhere to count, and rules are declared before any connection exists. So a rule holds a name, and `Boot` builds the limiter. `Limiter` on the rule is the way out for a strategy core does not have: it is used as it is, has to bring its own storage, and its `Limit` is not checked.

### The fixed window

`FixedWindow.Allow` is one call and one comparison:

```go
count, resetAt, err := l.counter.Increment(ctx, key, limit.Window)
// allowed while count <= limit.Max; otherwise retry after resetAt - now,
// and the attempt counted limit.Max+1 is the window's first refusal
```

With a limit of 10 a minute, a client's attempts look like this:

| Time in the window | Attempt | Count | Result | Retry-after |
| --- | --- | --- | --- | --- |
| 0s | 1st | 1 | allowed; opens the window | |
| 20s | 10th | 10 | allowed | |
| 50s | 11th | 11 | refused; the first refusal, audited | 10s |
| 55s | 12th | 12 | refused | 5s |
| 61s | 13th | 1 | allowed; opens a new window | |

- A refused attempt is counted. The count keeps rising, but the window ends when it was going to. A client that keeps trying is not punished with a longer wait, and does not get through earlier.
- Retry-after is the time left, from the `resetAt` the counter returns. It is capped at the window's length and never negative, because the counter's clock may not be this process's.
- One attempt per key and window is the first refusal. The database counter never returns the same count twice in a window (see [`IncrementRateLimit(ctx, key, ttl)`](counters.md#incrementratelimitctx-key-ttl)), and Redis's `INCR` is atomic. So only one attempt sees `Max+1`, whichever replica counts it. On Redis, none may: see [The Redis counter](counters.md#the-redis-counter).

### The core rules

`CoreDeclareRateLimitRules` declares three hook rules, keyed by client address with `core.KeyByClientIP`:

| Rule | Constant | Point | Key | Limit | What it bounds |
| --- | --- | --- | --- | --- | --- |
| `core.signin.address` | `RuleSignInAddress` | `auth.signIn.before` | address and method | 10 a minute | password and code guesses from one client, per sign-in method |
| `core.signup.address` | `RuleSignUpAddress` | `auth.signUp.before` | address and method | 10 a minute | accounts created, and passwords hashed, by one client |
| `core.session_token.address` | `RuleSessionTokenAddress` | `auth.sessionToken.beforeIssue` | address | 30 a minute | session tokens issued to one client |

- Every call of the flow counts, whatever reached it: the route, another transport's wrapper, a plugin calling in. The address is the caller's (`identity.Peer.IPAddress`), which the authentication stage resolved with `RouterConfig.TrustedProxies`, like a session's. Code in the process has no address, and is not counted.
- The key includes the rule's name, so the rules count separately: a client that used up its sign-ins can still sign up.
- Sign-in counts each method apart. Every sign-in plugin fires `auth.signIn.before`, and each publishes its name under `hooks.HookValueMethod` first: `emailpassword`, `username`, `magiclink`, `oauth`, `phonenumber`. A client that used up its password attempts can still follow a magic link. Before, each plugin had a route rule on its own sign-in path with the same limit; one rule keyed by method keeps that, and covers a sign-in method added later. Sign-up is keyed the same way, so the sign-up inside an OAuth sign-in counts apart from the email sign-up.
- The sign-in rule is keyed by address and not by email on purpose. A per-account limit lets anyone lock a user out by failing on that user's email. The cost is that an attacker with many addresses is not slowed per account.
- The plugins' limits per address follow the same pattern, with names that end in `.address`, on their flows' before points. `username.available.route` stays a route rule: `Available` fires no hook point. The email verification send rule counts only the sends a caller asks for (`SendVerification` marks them), not the plugin's own sends for a new user, so that a busy address can't leave a new user without a link.

An application changes any rule by its name, route or hook, with `RateLimitConfig.Rules`:

```go
engine.BootConfig{
	RateLimit: core.RateLimitConfig{
		Rules: map[string]core.RuleConfig{
			engine.RuleSignInAddress: {Limit: core.Limit{Max: 20, Window: time.Minute}},
			engine.RuleSignUpAddress: {Disabled: true},
		},
	},
}
```

`Boot` fails on a name no rule has and on a limit that is set without a positive `Max` and `Window`. A disabled route rule leaves its routes without a limit, like a rule declared with `Disabled`. A route rule declared with `Disabled`, or a more specific one for the same path, still works for route rules; a hook rule can be changed only through the configuration.

### What a hook rule can key on

A route rule's `KeyFunc` gets the request and the client address. A hook rule's gets the `HookContext`, because a hook point also fires without a request: from a CLI, a job, another plugin, or another transport. That is the reason to use one. The caller is on `hctx.Ctx` (`hctx.Caller()`), with the address the transport resolved, which `core.KeyByClientIP` keys on. "Five invite tokens a minute per team" as a route rule covers one path; as a rule on `token.beforeIssue` it covers every caller of `TokenManager.Issue`.

The payload is not passed to `KeyFunc`. The firing site publishes what a rule may count per in `hctx.Values`, before its first dispatch:

| Point | Entry in `Values` | Published by |
| --- | --- | --- |
| `auth.signUp.before` | `HookValueEmail`: the email, normalized; `HookValueMethod` | `Plugin.SignUp` (`publishEmail`); `oauth.Plugin.Complete`, for the sign-up of a new user |
| `auth.signIn.before` | `HookValueEmail`: the email, normalized; `HookValueMethod`: the plugin's name | `Plugin.SignIn` (`publishEmail`), `Plugin.SignInWith` (the method and the identifier), `magiclink.Plugin.Verify` (the email, when the token names one), `oauth.Plugin.Complete`, `phonenumber.Plugin.SignInWithCode` |
| `auth.phoneNumber.beforeSend` | the number, and `purpose` | `phonenumber.Plugin` (`send`) |
| `auth.magicLink.beforeRequest` | `HookValueEmail`: the email, normalized | `magiclink.Plugin.RequestLink` |
| `auth.passwordReset.beforeRequest`, `.before` | `HookValueEmail`: the email, normalized | `emailpassword.Plugin.RequestPasswordReset`; `ResetPassword`, when the token names one |
| `auth.emailVerification.beforeSend`, `.beforeVerify` | `HookValueEmail`: the email, normalized | `emailverification.Plugin` (`sendVerification`, `Verify`) |
| `auth.emailChange.beforeRequest`, `.beforeConfirm`, `.beforeRevert` | `HookValueUserID`: the user whose address changes | `emailverification.Plugin` (`RequestChange`, `readChangeToken`) |
| `auth.oauth.beforeBegin` for a link, `auth.oauth.beforeLink`, `.beforeUnlink` | `HookValueUserID`: the user whose provider account changes; `oauth.HookValueProvider` on the link and unlink points | `oauth.Plugin.BeginLink`, `Complete` for a link (`finishLink`) and for a sign-in that links by a verified email (`linkByVerifiedEmail`), `Unlink` |
| `auth.session.beforeCreate` | `HookValueUserID`: the user's id as a string | `DefaultSessionManager.create` |
| `token.beforeIssue` | `HookValueTokenKind`, `HookValueTokenSubject` | `DefaultTokenManager.issue` |
| `auth.signOut.before` | `HookValueSessionID`, `HookValueUserID` | `CallerSessions.SignOut` |
| `data.user.beforeUpdate`, `.beforeDelete` | `HookValueUserID`: the row's id | `dataHooks` (it predates this, for handlers) |

```go
ic.RateLimits.DeclareHookRateLimitRule(core.HookRateLimitRule{
	Name:    "myplugin.signin.email",
	Point:   hooks.HookSignInBefore,
	KeyFunc: core.KeyByValues(hooks.HookValueEmail),
	Limit:   core.Limit{Max: 5, Window: time.Minute},
})
```

- The email is normalized once, at the site (`store.NormalizeEmail`: trimmed and lowercased). `Ada@Example.com` and `ada@example.com` are one count, and no rule has to repeat the step.
- It is the value the caller sent. The check runs before the handlers, and the entry is not updated when a before handler rewrites the payload. A handler that maps an alias to an account does not move the attempt to the account's count.
- The rule counts attempts. It runs before the flow, so a sign-in that succeeds is counted like one that fails. A limit on failures only would have to count at the failed point, which is not built.
- A nested operation inherits the entries. The session create inside a sign-in sees the sign-in's `HookValueEmail` next to its own `HookValueUserID`, because a nested operation starts from a copy of the outer `Values`. A rule on `auth.session.beforeCreate` can key on the email when the session comes from a sign-in, and gets no email when `SessionManager.Create` is called directly.
- Handlers see the entries too, on every point of the operation. Nothing else reads them: the audit event takes its subject from `HookValueUserID` only as a last fallback (see `auditEvent`), and does not copy the email.
- A per-account limit lets anyone lock a user out by spending the account's attempts. Core's own sign-in rule stays per client address for that reason. An application that keys on the email is making that trade.

### When a hook rule does not apply

```go
KeyFunc func(hctx *HookContext) (key string, ok bool)
```

A hook rule's `KeyFunc` returns the key and whether the rule applies to the call. `CheckHookLimit` skips a rule that returns `false`: no counter is touched, the call is not limited by that rule, and the point's other rules are still checked.

| `KeyFunc` returns | What happens |
| --- | --- |
| `"ada@example.com", true` | counted under `<rule>:ada@example.com` |
| `"", true` | counted under `<rule>:`, one count for every caller. This is a limit on the operation as a whole |
| anything, `false` | skipped; `behemoth.ratelimit.checks{result="skipped"}` counts it |

Two cases need the second value. A rule per client address has no address when the flow runs from a CLI or a job (`core.KeyByClientIP` returns `false` then). A rule per email has no email when a sign-in arrives without one. Before the second value existed, both returned `""` and every such caller shared one count, so unrelated callers refused each other.

`core.KeyByValues(keys...)` builds the usual `KeyFunc`: the named `Values` entries joined with `|`, and `false` when one is missing or empty. The firing sites cooperate by not publishing an empty value. `publishEmail` removes the entry for a call without an email, and `DefaultTokenManager.issue` removes the subject entry for a token without a subject. They remove it, and don't only skip the write, because the map may hold an entry copied from an enclosing operation that belongs to another call.

A route rule's `KeyFunc` keeps its single return value. It always has a request and a resolved client address, so it has no call it does not apply to.

### A failed or slow count

A count fails when the counter storage returns an error, and is late when it takes longer than the rule's timeout. The rule's failure mode treats both alike:

| Mode | The request | Warn line under `ratelimit` | `result` in `behemoth.ratelimit.checks` |
| --- | --- | --- | --- |
| `FailClosed`, the default | refused with `errs.NewServerBusy`: `503 server_busy`, `Retry-After: 1` | `rate limit store unavailable`, or `rate limit count timed out` | `error` or `timeout` |
| `FailOpen` | let through without a count | the same | the same |

- The refusal is not a rejection. `CategoryUnavailable` is outside `errs.IsRejection`, so `core.FailIfRejected` does not fire the flow's failed point, and an outage is not audited as failed sign-ins. The router logs the refusal at Warn. Its message is the password hasher's, so a client can't tell which of the two refused.
- `allowWithin` bounds the wait in two ways. `Allow` runs in a goroutine, under a context that ends at the deadline, which stops a store that honors it. The limiter waits on that context too, so it returns at the deadline when the store ignores it. A go-redis client does unless `ContextTimeoutEnabled` is set, and then waits up to its `ReadTimeout`, 5 s by default. The goroutine ends when the store answers, and the answer is dropped.
- A late answer still counts. The store writes the attempt after the limiter stopped waiting, so a refused request can use one attempt of its key's window.
- A caller that gives up is not a store failure. When the caller's context ends first, the check returns that context's error, applies no mode, and is counted as `canceled`.
- The settings are per rule. `RateLimitConfig.FailureMode` and `Timeout` apply to every rule, and an entry in `Rules` changes them for one. Their zero values mean `FailClosed` and `DefaultRateLimitTimeout`, 500 ms. `checkRateLimitConfig` refuses an unknown mode and a negative timeout at `Boot`.
- `Boot` warns on every start (`logBootSummary`): while `RateLimitConfig.Timeout` is zero, and with the names of the rules that are turned off or set to fail open (`weakenedRateLimits`).

The reasoning, and the options that lost, are in [ADR-0012](../decisions/0012-failing-closed-when-a-rate-limit-count-fails.md).

## Limits to know

These limits apply:

- There is no lockout. `ActionLockout` and `LockoutFor` exist on the rule types, and a rule that uses the action fails at `Prepare`. A refused key is let in again when its window ends.
- A burst across the window boundary: a client can make `Max` attempts at the end of one window and `Max` at the start of the next.
- Sign-up's limit equals sign-in's. Sign-ups are rarer than sign-ins, so a lower number would fit; 10 a minute was chosen to match. The password reset routes have rules of their own, declared by the email/password plugin when reset is on.
- A deployment without the `rate_limits` table and without Redis refuses every request a rule covers. The counter fails, and under the default `FailClosed` the request gets `503 server_busy`, with a Warn line under the `ratelimit` component. `behemoth.ratelimit.checks{result="error"}` counts it. `Boot` does not check the counter storage, so this shows at the first request.
- Rules wait one after another. The rules of a hook point are checked in turn, so a request that two rules cover can wait twice the timeout. During an outage, every request a rule covers waits the full timeout before its mode applies. Deferred: a circuit breaker in each replica, which skips the store for a while after several failed or late counts in a row, would cut both waits.
- A hook rule keys on what its point publishes. `HookRateLimitRule.KeyFunc` receives the `HookContext` and not the payload. The firing sites in [What a hook rule can key on](#what-a-hook-rule-can-key-on) publish values for it in `hctx.Values`. On any other point a rule has the caller and whatever an enclosing operation published.
- A hook rule runs after the input is decoded. A route rule refused a request before its body was read; a hook rule on the flow's before point runs once the wrapper has decoded the body and the flow has started. A flood of requests now costs a decode each, and for the magic link and OAuth completions a token read, before it is refused. Malformed input that a flow refuses before its before point, such as a phone number that does not parse, is not counted.
- A skipped hook rule does not limit the call. That is the point of skipping, and it means a rule attached to a point that never publishes what it reads limits nothing. `result="skipped"` in `behemoth.ratelimit.checks` shows it.
- An empty key from a route rule is still one shared count. Only a hook rule's `KeyFunc` can say it does not apply.
- A plugin can't add an algorithm by name. `knownAlgorithms` is fixed. A rule's own `Limiter` is the extension point.
- Old database counters are not removed unless `BootConfig.Purge` has an interval, or the application schedules `Store.Purge` or `PurgeExpiredRateLimits` ([`counters.md`](counters.md#removing-old-counters)).
- A refusal still writes the counter. Only the audit event is limited to one per window. With the counters in the `rate_limits` table, each refused attempt is one update of the key's row, which does not grow the table.
- A rule's own `Limiter` decides what is audited. One that never sets `FirstRefusal` gets no `ratelimit.exceeded` event; its refusals are still counted in the metric.
- A lower limit can skip a window's event. When `RateLimitConfig.Rules` lowers a rule's `Max` at a restart, a key whose count in the current window is already past the new `Max+1` gets no event until that window ends.

## Tests

| Test | File | Covers |
| --- | --- | --- |
| `TestFixedWindow` | `ratelimit/fixed_window_test.go` | allowed up to `Max`, refused after, only the attempt counted `Max+1` is the first refusal, retry-after from the window's end and its caps, a failing counter |
| `TestRateLimitRulesNameTheirAlgorithm` | `ratelimit/limiter_test.go` | what the catalog accepts, and `limiterFor`. `ActionLockout` and an unknown action are rejected on the rules of `DeclareRule` and on hook rules, also when the rule has its own `Limiter` |
| `TestRateLimiterMetrics` | `ratelimit/limiter_test.go` | `evaluate`: `allowed`, `limited` and `error`, a failed count refused with `server_busy` by default, an audit event for the first refusal and none for a later one |
| `TestRateLimitFailureModeIsPerRule` | same | a failed count gets the rule's mode, else `RateLimitConfig.FailureMode`, else `FailClosed`. The refusal is `server_busy` with a `Retry-After` of one second and is not a rejection |
| `TestRateLimitCountTimesOut` | same | a count later than the rule's timeout gets the rule's mode, from a store that ignores its context, one that gives up at the deadline, and one that answers late. A rule's own timeout replaces `RateLimitConfig`'s. Each is counted as `timeout` and logged |
| `TestRateLimitCheckStopsWithItsCaller` | same | a caller whose context is cancelled, or whose deadline passes, gets the context's error and no mode, also under `FailOpen`, and the check counts as `canceled` |
| `TestStoreContract/*/RateLimits` | `tests/store/contract_test.go` | the database counter on every backend: concurrent counts, the window's end, the reset |
| `TestRedisIncrement` | `tests/storage/kv_storage_test.go` | the Redis counter: concurrent counts, the expiry, the reset, a counter without an expiry |
| `TestHookRateLimitRulesKeyOnPublishedValues` | `tests/plugins/emailpassword_test.go` | hook rules under a real `Boot`, without a request: per email on sign-up and sign-in (normalized, and not moved by a handler's rewrite), per user on session create, per kind and subject on token issue. A sign-in without an email and a token without a subject are not counted |
| `TestHookRuleIsSkippedWhenItDoesNotApply` | `ratelimit/limiter_test.go` | `CheckHookLimit`: a rule whose `KeyFunc` returns `false` is skipped and counted as `skipped`, the point's other rules still run, `"", true` is counted |
| `TestKeyByValues` | `core/ratelimit_test.go` | the joined key, and `false` for a missing, nil or empty entry |
| `TestKeyByClientIP` | same | the caller's address with the named entries, and `false` for a caller without an address or a missing entry |
| `TestRateLimitConfigChangesRulesByName` | `ratelimit/limiter_test.go` | `Rules` replaces the limit of a hook rule and of a rule declared with `DeclareRule`, turns both off, and keeps the declared limit for an entry that sets only the failure handling. An unknown name, a limit that can't count, an unknown mode, and a negative timeout are configuration errors |
| `TestCheckRuleCountsWhatTheTransportPasses` | same | `CheckRule`: the key under the rule's name, the transport's address in the refusal's event, a rule declared `Disabled` counts nothing, an undeclared name is a configuration error |
| `TestRateLimitRefusalOmitsTheAddressWhenConfigured` | same | with `AuditConfig.OmitIPAndAgent` the refusal's event has neither the address nor the key |
| `TestSignInRouteIsRateLimited` | `tests/plugins/emailpassword_test.go` | sign-in and sign-up through the router: the 11th attempt is a `429` with `Retry-After`, another address is not affected, the two flows count separately, a refused sign-up creates nothing, three refusals in a window are one audit event and three counts in the metric |
| `TestSignInLimitsHoldForEveryTransport` | same | sign-in called with another transport's caller is refused at the 11th attempt, another method counts apart, a system caller is not counted, a limit and a rule turned off through `Rules` and `Boot`, an unknown name fails `Boot` |
| `TestSignInIsRefusedWhenItsCountFails` | same | a sign-in whose counter fails, or answers after the timeout, gets `503 server_busy` with `Retry-After: 1` through the router, and no `auth.signIn.failed` is audited. A rule set to fail open lets the sign-in reach the flow |
| `TestBootWarnsAboutWeakenedRateLimits` | `tests/engine/ratelimit_test.go` | the warning while `RateLimitConfig.Timeout` is unset, none once it is set to the default, and the one that names the rules turned off or set to fail open |
| `TestBootRefusesRateLimitSettingsItCantApply` | same | an unknown mode, a negative timeout, an undeclared name, and a limit without a window fail `Boot` |

## Design decisions

[ADR-0030](../decisions/0030-limiting-rates.md) holds these decisions:

- Fixed window first
- A rule names its algorithm; `Boot` builds the limiter
- A hook rule keys on `Values`, not on the payload
- The limits per address are hook rules
- The route half counts through `CheckRule`
- One audit event per window

The decisions below concern this page alone.

### A hook rule's `KeyFunc` says whether the rule applies

**Context:** The counter key is `<rule name>:<KeyFunc result>`. A `KeyFunc` that returned `""` counted every caller under one key. A hook rule hit this when it keyed on the client address and the operation ran without a request, when its point did not publish the entry it read, and when a sign-in arrived without an email. Callers with nothing in common then used up each other's attempts.

**Options considered:**

- *Treat an empty key as "skip the rule".* No signature change. It fails open without a sign: a rule meant as a limit on the whole operation returns `""` on purpose, or by mistake, and stops limiting. The two meanings of `""` can't be told apart.
- *Keep the shared count and document it.* Nothing changes. Every author has to remember to build a key that can't be empty, and a rule per address still can't be used on a point that also fires from a job.
- *A second return value.* `KeyFunc` returns `(key, ok)`. Skipping is something the author writes, and `"", true` stays a valid shared count. It changes the signature of `HookRateLimitRule.KeyFunc`; no rule existed outside tests.

**Decision:** The second value, with `KeyByValues` as the helper that returns `false` for a missing or empty entry, and firing sites that don't publish empty values. The helper matters as much as the signature: an author can still write `return email, true`, and the helper makes the correct form the short one. Route rules keep one return value because they have no such case.

**Revisit if:** a route rule needs to say it does not apply (a rule per session on a path that also serves anonymous requests, for example). The two `KeyFunc` signatures would then be made the same.

### Building the lockout

`Prepare` refuses a rule with `ActionLockout`, because nothing holds a key after its window ends. [ADR-0030](../decisions/0030-limiting-rates.md) has the reasons.

To build it:

1. Give the counter storage a "set if absent, with expiry": `SET key value NX PX` on Redis, and on the database an insert into `rate_limits` that treats a duplicate key as "already locked" and replaces a row that has expired. A plain set would let every refused attempt push the end of the lockout further out.
2. In `evaluate`, before `algo.Allow`: read `lockout:<key>`. If it is there, refuse with the time it has left and don't count.
3. In `evaluate`, on the window's first refusal (`LimitDecision.FirstRefusal`): set `lockout:<key>` for `lockoutFor`, if absent.
4. Remove the `ActionLockout` case from `checkRateLimitRule`, and require a positive `LockoutFor` there.

The lockout sits in `evaluate` and not in a `Limiter`, so it also covers a rule that brings its own `Limiter`. That is why the check rejects the action before it accepts such a rule.

**Revisit if:** a rule needs a penalty longer than its window. Decide the key with it: a lockout per account lets anyone lock a user out for the whole `LockoutFor`, which is worse than the same trade for a plain limit (see [What a hook rule can key on](#what-a-hook-rule-can-key-on)).

### A failed or slow count fails closed, per rule

See [ADR-0012](../decisions/0012-failing-closed-when-a-rate-limit-count-fails.md): `FailClosed` by default, a `503 server_busy` refusal that is not a rejection, a mode and a timeout per rule in `RateLimitConfig.Rules`, and a timeout that applies the rule's mode as an error does.
