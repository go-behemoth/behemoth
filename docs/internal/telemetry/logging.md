# Logging

This document describes how behemoth's components log, as built: which component writes which line, where a request's failure is logged, how the SQL adapters log statements, and what `Boot` reports. It is phase 2 of `plan.md` and builds on `foundations.md`, which covers the `Logger` interface, redaction, and the request ID.

## The rule: log where an error stops

A function either returns an error or logs it. It does not do both, so one failure produces one line.

| Situation | Who logs |
| --- | --- |
| an error returned up to a route | the router, in `wrapWithErrorMapping` |
| an error a component swallows to keep going (a cache write, an after-hook handler) | that component, where it swallows it |
| an error returned to a caller that is not a route (a CLI, a job, `Plugin.SignIn` called from code) | the caller; behemoth returns it and logs nothing |

This is why the store logs almost nothing. Every store method returns its error. The one failure it swallows is a panic in an after-commit callback, which happens after the write is durable and has no caller to return to. The same holds for most of the token manager and the email/password flows.

## Components and their loggers

Each component takes a named logger once, at construction, so its lines carry a `component` field.

| Component | `component` | Named by | Lines |
| --- | --- | --- | --- |
| `Boot` | `boot` | `bootLogger` | the boot summary, configuration warnings, the database checks' warnings |
| `Router` | `router` | `NewRouter`, from `AuthContext.Telemetry` | request failed (Error), request refused: no capacity (Warn), request rejected (Debug) |
| `DefaultDispatcher`, `dataHooks` | `hooks` | `NewDefaultDispatcher` | handler errors and panics, failed audit writes, undispatchable after-commit points |
| `Store` | `store` | `runCommitted`, on use | after-commit callback panicked (Error) |
| `DefaultRateLimiter` | `ratelimit` | `Boot` | store unavailable (Warn) |
| `DefaultSessionManager` | `session` | `NewSessionManager` | cache write and invalidation failures, cache reads that timed out (Warn) |
| `DefaultTokenManager` | `token` | `log()`, on use | undecodable key-value entry (Warn) |
| `DefaultKeyManager` | `crypto` | `NewDefaultKeyManager` | rotation applied, rotation rejected, watch stopped |
| `serviceWatch` | `auth` | `Boot`, when a service's source can be watched | the keys of a service changed (Info), an update refused (Error), the watch stopped (Warn) |
| `PollingWatcher` | `crypto` | `Watch`, from the telemetry given to `NewPollingWatcher`, or else that of the key manager or of `Boot` | secret source load failed (Warn) |
| `runPurges` | `purge` | `Boot`, when `BootConfig.Purge` has an interval | purge of old rows failed (Warn) |
| `runPluginWork` | `background` | `Boot`, for each `core.BackgroundPlugin` | a plugin's background work panicked (Error), with the plugin's name in `plugin`. What the work itself logs has the plugin's component |
| `DefaultMigrationRunner`, managed path | `migration` | `NewMigrationRunner`, `warn` | atomicity warning, script render and write failures |
| email/password plugin | `emailpassword` | `Plugin.Init` | nothing at present |
| SQL adapters | `storage.sqlite`, `storage.postgres`, `storage.mysql`, `storage.sqlserver` | `adapters.LogQueries` | sql statement (Debug) |

Constructors use `telemetry.OrDefault(tel).Named(name)`. `Telemetry.Named` returns a copy of the `Telemetry` with a named logger and the same audit recorder and metrics sink, so the component keeps writing `tel.Logger.Warn(...)` as before.

The token manager is the exception: `Boot` hands it the `AuthContext` before every field is set, so it reads the logger from `auth.Telemetry` when it logs, in `DefaultTokenManager.log`. Its one line is rare, so building the named logger per call costs nothing that matters.

Error lines are built with `telemetry.ErrorFields(err, extra)`. No call site writes the `error` key by hand any more.

## Request failures

`Router.wrapWithErrorMapping` is where an error from a route's chain becomes a response, and it is also where it is logged:

```go
status, body := r.errorMapper.Map(err)
fields := telemetry.ErrorFields(err, behemoth.M{
	telemetry.FieldMethod: route.Method,
	telemetry.FieldRoute:  route.Path,
	telemetry.FieldStatus: status,
})
switch {
case errs.IsCategory(err, errs.CategoryUnavailable):
	r.log.Warn(rctx.Ctx, "request refused: no capacity", fields)
case status >= 500:
	telemetry.SpanFrom(rctx.Ctx).RecordError(err)
	r.log.Error(rctx.Ctx, "request failed", fields)
default:
	r.log.Debug(rctx.Ctx, "request rejected", fields)
}
```

- **Level by status.** A 5xx means behemoth failed at something it owed and is logged at Error. Any other status is a rejection of the request (a wrong password, a rate limit, a missing row) and is logged at Debug. A rejection is not an error of the system; phase 3 records it as an audit event and phase 4 counts it.
- **A refusal for lack of capacity is a Warn.** An error of category `unavailable`, such as a busy password hasher, is a `503`, but the process refused work it had no room for, as it is set up to. Under a burst there is one per refused request, and at Error they would bury real failures.
- **`route` is the pattern.** `route.Path` is the mounted path with its `{name}` parameters, not the request's path. It has a bounded set of values and holds no identifier.
- **`error` is the internal message.** The response gets `PublicMessage` from the mapper; the log gets `err.Error()`. The two never mix.
- **The request ID** is added by the guarded logger from `rctx.Ctx`, and it is the same value the response header carries, so a client's report can be matched to the line.

`wrapWithErrorMapping` takes the `Route` for this, where it used to take only the next handler.

`[Limit]` The router logs only what is returned to it. A handler that writes its own error response returns nil and is not seen.

## The email/password plugin

The flows (`signUpBody`, `signInBody`) return their errors and log nothing. So do the two handlers: `handleSignIn` returns every error to the router, and `handleSignUp` returns the typed ones. A failed sign-in is therefore logged once, by the router: as `request refused: no capacity` at Warn when the password hasher was busy, as `request failed` at Error for another 5xx, and as `request rejected` at Debug otherwise.

The plugin still takes a logger in `Init` (`p.log`) and writes nothing to it at present. `handleSignUp` answers sign-up's untyped refusals itself with a `400`; those are rejections, so nothing is lost by not logging them.

`PluginContext` was deleted. It was declared with a `Logger` field, but no plugin ever received one. A plugin takes its logger from the `AuthContext` in `Init`:

```go
p.log = telemetry.Named(ac.Telemetry.Logger, PluginName)
```

### Named loggers for plugins come from the AuthContext

**Context:** A plugin needs a logger whose lines can be told apart from core's. `PluginContext` existed for this and was never wired.

**Options considered:**

- *Pass a `PluginContext` to `Init`.* The logger arrives already named. It changes the `Plugin` interface, which every plugin implements, and adds a second context type next to `AuthContext` that carries one useful field.
- *Take the logger from `AuthContext.Telemetry` and name it.* One line in `Init`. The plugin chooses the name, so nothing stops it from using another plugin's.

**Decision:** The second option. `AuthContext` already carries every other service a plugin uses, and the interface stays as it is.

**Revisit if:** plugins need more per-plugin state from core than a name, which would justify a context of their own.

## SQL statements

The four SQL adapters (`sqlite`, `postgres`, `mysql`, `sqlserver`) used to print some statements with their arguments to stdout. They now log every statement through an optional logger:

```go
db := sqliteAdapter.NewSQLiteAdapter(conn, resolver).WithLogger(tel.Logger)
```

How it is built:

- Each adapter has a `Logger` field and a `WithLogger` method that sets it and returns the adapter.
- Each adapter runs its statements on `q()` and not on `DB` directly. `q()` returns `adapters.LogQueries(DB, Logger, component)`.
- `LogQueries` (`storage/adapters/logging.go`) wraps a `Querier` in one that writes a Debug line with `component` and `statement` before each `ExecContext`, `QueryContext`, and `QueryRowContext`. For a nil or no-op logger it returns the `Querier` itself.
- `Transaction` builds the adapter bound to the transaction with the same logger, so statements inside a transaction are logged too.

`DB` stays the raw `*sql.DB` or `*sql.Tx`. `Transaction` switches on its type to decide whether to begin a transaction, and a wrapped value would hide that.

Argument values are never logged. They hold password hashes, token hashes and personal data, and key-based redaction cannot help with a positional argument list. The statement text has placeholders in their place.

The logger is opt-in per adapter and separate from `BootConfig.Telemetry`, because the application builds the adapter before `Boot`. Passing the same `tel.Logger` to both gives statement lines the same redaction and request ID as every other line.

`[Cost]` `Logger` has no level check, so with a logger set, each statement builds a small field map even when the backend discards Debug lines. An application that does not want statement logs leaves `WithLogger` out.

`[Not covered]` The `gorm`, `bun`, and `mongo` adapters have no statement logging of their own; GORM and Bun have their own query logging. The migration drivers and introspectors do not log their statements.

### Statement logging wraps the connection

**Context:** The adapters printed statements from a few methods, with arguments. Logging had to cover every statement and stay out of each method's body.

**Options considered:**

- *A log call in each method.* Explicit, and each line can name its operation (`FindOne`). About fifty call sites across four adapters, and a new method can forget its line.
- *Wrap the `Querier`.* One implementation for all four adapters, and no statement can be missed. The line does not know which adapter method ran it.

**Decision:** Wrap the `Querier`. The statement text identifies the operation well enough for a Debug line.

**Revisit if:** statement lines need the name of the adapter method. Tracing did not need a hook per method: the store's spans are started one layer up, around the adapter (`tracing.md`).

## Removed prints

These prints were removed:

- `providers/google.go` and `providers/facebook.go` printed the provider's user-info response body with `log.Println`. The calls are removed and not replaced: the body is personal data. The `providers` package was removed later, ahead of the OAuth redesign.
- `storage/utils.go` printed unmatched columns and scan errors. The scan error is returned to the caller with the same detail, so the prints are removed. The file, which nothing called, was deleted later.

## Boot summary

`logBootSummary` runs as `Boot`'s last step, so its line means `Boot` succeeded.

One Info line, `behemoth booted`:

| Field | Meaning |
| --- | --- |
| `plugins` | plugin names in boot order |
| `background_plugins` | of those, the ones that implement `core.BackgroundPlugin` |
| `routes` | number of routes in the table |
| `routes_mounted` | false when `BootConfig.HTTP` is nil: the table was built and checked but is not served |
| `kv` | false when `BootConfig.KV` is nil: sessions and rate-limit counters use the database only |
| `secret_watch` | false when the secret source can't report new secrets: rotating a secret needs a restart |
| `services` | the names of the services in `BootConfig.Services` |
| `services_watched` | of those, the ones whose source reports changes: a new key for any other needs a restart |
| `purge_interval` | the time between two purges; `0s` when `BootConfig.Purge` has no interval and the application schedules `Store.Purge` |

With `BootConfig.CheckOnly`, the line says that behemoth can boot, and that nothing was recorded or started. The Warn lines that depend on a process serving routes are then logged as for one that does, since the check can't know which start it is for.

One Warn line per configuration that is valid but probably a mistake, or that weakens a protection:

- `RouterConfig.ClientIPHeader` is set and `TrustedProxies` is empty. `httpapi.ClientIP` ignores the header unless the direct peer is a trusted proxy, so every request is attributed to its direct peer. Behind a load balancer that means one address for all clients, and per-IP rate limits apply to everyone together.
- `RouterConfig.BaseURL` is empty, under a cookie delivery, in a process that serves routes. The origin check then compares a request's `Origin` with its `Host` header, which fails behind a proxy that rewrites `Host`. See [`../http/origin_check.md`](../http/origin_check.md).
- `RouterConfig.Carrier.CookieInsecure` is set, under a cookie delivery, in a process that serves routes. The session cookie then has no `Secure` attribute and travels over plain HTTP. See [`../sessions/token_delivery.md`](../sessions/token_delivery.md).
- `RouterConfig.TrustedOrigins` has `http` origins other than `localhost` and the loopback addresses, and `RouterConfig.BaseURL` is `https`, under a cookie delivery, in a process that serves routes. Anyone on the network path can change a page served over plain HTTP, and the origin check accepts the changed page's requests. The line's `origins` field lists them (`plainHTTPOrigins`). See [`../http/origin_check.md`](../http/origin_check.md).
- `RateLimitConfig.Timeout` is zero. The line's `default` field is `core.DefaultRateLimitTimeout`, which then applies to every rule without a timeout of its own. See [`../ratelimit/rate_limiter.md`](../ratelimit/rate_limiter.md).
- A rate-limit rule is turned off or set to fail open, or `RateLimitConfig.FailureMode` is `core.FailOpen`. The line's fields name the rules, and the global mode when it fails open (`weakenedRateLimits`). See [`../ratelimit/rate_limiter.md`](../ratelimit/rate_limiter.md).
- `crypto.Config.Password` is under OWASP's minimum for Argon2id. The line's `memory_kib` and `iterations` fields are the parameters in use, defaults included, and `least_memory_kib` is the minimum memory for that number of iterations (`leastHashMemory`). See [`../crypto/passwords.md`](../crypto/passwords.md).
- `PrepareConfig.SkipSecretVersions` is set. `Boot` then records no version of the master secret, and notices neither a missing version nor one with a different secret (`logSecretVersionWarnings`). See [ADR-0016](../decisions/0016-retiring-a-version-of-the-master-secret.md).
- `BootConfig.AllowMissingSecretVersions` isn't empty, and the table is on. The line's `versions` field holds the listed versions, in order, and `missing` those that this start went on without: recorded, not retired, and not held.
- `SessionConfig.CacheFailureMode` is `core.FailOpen`, and `BootConfig.KV` is set. A revoke or a user's deletion whose session cache write fails then succeeds, and the cached copy keeps the session valid until it expires. The line's `cache_ttl` field is the longest a copy lasts: `VersionedCacheTTL` with a storage that implements `core.VersionedCache`, and `UnversionedCacheTTL` with one that doesn't. See [ADR-0014](../decisions/0014-reporting-a-failed-session-cache-write.md).

Two Warn lines come earlier, from the database checks, when the adapter implements them:

- An index that a table declares to speed up reads is missing (`IndexChecker`, the MongoDB adapter). The line's `index` field names it. A missing index that enforces uniqueness fails `Boot` instead.
- The database does not enforce foreign keys and `BootConfig.AllowUnenforcedForeignKeys` is set (`behemoth.ForeignKeyChecker`, the SQLite adapter). Without the setting, `Boot` fails. The line's `reason` field is the check's error.

A plugin logs a Warn line for its own setting in `Init`, with its name as the component: `Options.AllowInsecureURL` of the magic link, email verification, and OAuth plugins, and `Options.Reset.AllowInsecureURL` of the email and password plugin. Without a logger, these lines are dropped.

New checks go in `logBootSummary`. A configuration that cannot work is an error from `Boot`, not a warning. [`../security/relaxed_settings.md`](../security/relaxed_settings.md) lists the settings that relax a protection, each with its warning.

### Without a logger

`bootLogger` returns the logger of all these lines. When the application set no logger, it returns one that writes the Warn lines to standard error as text, through `telemetry.New`, so they are redacted like any other line. The Info line is dropped. `Boot` has no logger when `BootConfig.Telemetry` or its `Logger` is nil, and when its logger is `telemetry.NoOpLogger`. `telemetry.New` puts a `NoOpLogger` in place of a nil logger, so after `New` the two look the same. Every other component's lines are still dropped.

The test helpers that boot, `testutils.Boot` and `boot` in `tests/engine`, replace a nil `Telemetry` with `testutils.Quiet()`, whose logger drops every line. Without it, the output of a failing package would repeat the warnings once for each `Boot` it ran, about 400 lines across `tests/engine` and `tests/plugins`.

## Design decisions

### `Boot`'s warnings go to standard error without a logger

**Context:** `BootConfig.Telemetry` is optional, and without a logger every line was dropped, `Boot`'s warnings included. Those warnings are how a setting for development shows itself at each start: `CookieInsecure`, a rate-limit rule that fails open, and unenforced foreign keys, among the others in [`../security/relaxed_settings.md`](../security/relaxed_settings.md). An application without a logger, such as the quick start, never saw them.

**Options considered:**

- *Write `Boot`'s Warn lines to standard error when there is no logger.* It adds a few lines per start at most, and changes nothing for an application that set a logger.
- *Make the default logger write Warn and Error lines to standard error, for every component.* It covers the warnings after `Boot` too, such as a session cache that fails. A library that prints on its own while it serves requests surprises an application that chose not to log.
- *Keep dropping them, and say in the quick start that a logger shows them.* A reader who skips that sentence still sees nothing.

**Decision:** The first. Only `Boot`'s lines change, a few per start at most, and an application with a logger sees no difference. It is the one place core writes outside the application's logger, and `../guidelines/service_ready_components.md` names it as the exception to its logging rule. A service always sets a logger, so it never writes these lines to standard error.

**Revisit if:** a warning after `Boot` needs to reach an application without a logger, such as the key manager's when its secret watch stops.
