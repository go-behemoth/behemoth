# 0014. Report a revoke whose session cache write fails, and cap how long a session stays cached

- **Status:** Accepted
- **Date:** 2026-12-12
- **Affects:** `core` (`SessionConfig`), `auth` (`DefaultSessionManager`), `engine` (Boot's checks and warnings), the routes and flows that revoke sessions, and every application with a session cache, through the new default

## Context and problem

With a session cache (`BootConfig.KV`), `Get` reads a copy of the session from the cache first and trusts it on a hit ([ADR-0011](0011-ordering-session-cache-writes-by-row-version.md)). A revoke ends a session in two steps (`revokeModel` in `auth/session.go`):

1. It updates the row to revoked, at the next version.
2. It writes the revoked copy to the cache: `SetIfNewer` with a `core.VersionedCache`, a delete without one.

When step 2 fails, the manager logs a Warn line and the revoke returns nil. If the cache still answers reads, the active copy in it keeps validating the token. In a `VersionedCache`, such as the Redis adapter, that copy lives for the session's remaining life, 7 days by default. In a cache without versions, it lives for at most `UnversionedCacheTTL`, a minute by default.

It takes only one replica that can't reach Redis while the others can. Its revoke updates the row and fails the cache write, and the other replicas keep accepting the session. Every revoke is exposed:

- sign-out
- password reset, two-factor setup, and email-change revert, which call `RevokeAllForUser`
- any call to `Revoke` from the application's code

A retry doesn't fix the cache:

- A second `Revoke` returns early, because the row is already revoked.
- A second `RevokeAllForUser` skips the session, because it lists live sessions only.

`TestSessionRevokedWhileTheCacheIsUnreachableIsRefused` in `tests/store/managers_test.go` reproduces this, and fails today. Two replicas share a database and a cache, and the one that revokes can't reach the cache.

The revoking replica can't tell this case from an outage of the whole cache: every call it makes to the cache fails in both. During an outage of the whole cache, every replica's reads fall through to the database, so today's revoke works there. `TestSessionCacheFailuresAreLogged` covers that case.

Three other paths end cache entries, and they also only log a failure: `Promote` for the pending token, `Evict` inside a user's deletion, and `Discard` after it. `Evict` has no error to return.

## Decision drivers

In priority order:

1. A cache failure never stops the row from being revoked. During an outage of the whole cache, the row is what every replica reads.
2. Under the default, a revoke returns nil only when no copy in the cache can still validate the session.
3. Calling a revoke again completes one whose cache write failed.
4. A copy of a live session stays cached for a bounded time, in either mode and on the paths that can't report.
5. The application chooses how a revoke handles the failure, with data that a file can carry, and Boot refuses a value it doesn't know.
6. A session in use is still served from the cache most of the time.

## Options considered

### What a revoke does when its cache write fails

- *Log it and return nil, as today.* Fails driver 2: the caller hears that the session ended while other replicas keep accepting it.
- *Change the cache before the row, and refuse the revoke when that fails.* Nothing is left half done, and a retry is an ordinary revoke. Fails driver 1: during an outage of the whole cache, no session can be ended, although the row alone would end it. Password reset, two-factor setup, and email-change revert save their change before they revoke, so they would keep the change and leave every session valid.
- *Delete the entry before the row.* Fails driver 1 too. With a `VersionedCache`, the delete drops the version, so a copy read before the revoke can go back in for the rest of the session. A trial build of it failed three of ADR-0011's tests, one of them against Redis.
- *Revoke the row, then report the failed write as an error.* The row always ends. A retry has to be able to fix the cache, so a repeated revoke must write the revoked copy again. During an outage of the whole cache, a revoke that worked still reports an error.
- *Retry the write in the background.* Fails driver 2 until the retry lands. The retries are work that `Close` has to stop, and a replica that stops loses them.

### Who chooses

- *One behavior for every application.* An application that wants sign-out to keep working during a cache outage, and accepts a stale copy for a bounded time, can't have it.
- *A mode in `SessionConfig`, as the rate limits have.* `core.FailureMode`, with `FailClosed` and `FailOpen`, is already in `core`.

### The default

- *`FailOpen`, today's behavior.* Fails driver 2.
- *`FailClosed`.* Fails when an application would rather have sign-out answer 200 during a cache outage. It then sets `FailOpen`.

### How long a copy can stay cached

- *As today.* A copy in a `VersionedCache` lives for the rest of the session. Fails driver 4.
- *A cap on every entry.* Revoked copies and gone values would expire early too. They have to outlive every older copy, or an older copy written after them goes back in (ADR-0011's invariant).
- *A cap on copies of live sessions only.* Active and pending copies expire after the cap. Entries that end a session keep their lifetimes.

## Decision

Chosen - a `CacheFailureMode` in `SessionConfig`, `FailClosed` by default, and a cap on copies of live sessions in a `VersionedCache`. Under `FailClosed`, a revoke reports a failed cache write after the row has changed, and a repeated revoke writes the cache again.

```go
type SessionConfig struct {
	// ...
	CacheFailureMode  FailureMode   // empty: FailClosed
	VersionedCacheTTL time.Duration // zero: DefaultVersionedCacheTTL, 5 minutes
}
```

A revoke handles a failed cache write as follows:

- Both modes revoke the row first and write the cache after it, as today.
- Under `FailClosed`, a failed cache write makes `Revoke` and `RevokeAllForUser` return `errs.NewServerBusy`: `503 server_busy` with `Retry-After: 1`. The `auth.session.afterRevoke` point fires before the error returns, because the row has changed.
- Under `FailOpen`, the manager logs the failure at Warn and the revoke returns nil, as today.
- `RevokeAllForUser` revokes every row before it reports a failed cache write. A failed row write still stops it at once.
- A revoke that finds the row already revoked writes the revoked copy again, at the row's version, or deletes the entry in a cache without versions. It fires no point, and it handles a failure as the mode says. This includes a revoke that lost its write to another revoke.
- `RevokeAllForUser` also writes the revoked copy again for each revoked session of the user that hasn't expired.
- The revoke that makes room for a new session (`makeRoom`) logs a failure in both modes.
- `Promote`, `Evict`, and `Discard` keep logging their failures. The cap bounds what they leave.

The cap applies as follows:

- A copy of an active or pending session written to a `VersionedCache` lives for the shorter of its remaining life and `VersionedCacheTTL`.
- Revoked copies and gone values keep the lifetimes that ADR-0011 gives them.
- A cache without versions keeps `UnversionedCacheTTL`.

Boot checks the two settings:

- `SessionConfig.Validate` refuses a mode it doesn't know and a negative `VersionedCacheTTL`.
- Boot logs a Warn line when `CacheFailureMode` is `FailOpen` and a session cache is set. The line names the cap. [`relaxed_settings.md`](../security/relaxed_settings.md) lists the setting.

## Rationale

Revoking the row first meets driver 1. A replica that can't reach the cache can't know whether the other replicas read it. During an outage of the whole cache they don't, and the row alone ends the session. Changing the cache first would give up that case to avoid a revoke left half done.

The error meets driver 2: a nil means that the cache holds the revoked copy, or no copy. Writing the cache again on a repeated revoke meets driver 3, and makes the error something a caller can act on, because a retry finishes the revoke. Without it, a retry returns early and leaves the active copy.

`503 server_busy` keeps the meaning that ADR-0012 gave it: the server can't take the operation now, so try again after `Retry-After`. It is not a rejection, so no failed point fires and no audit event records a refusal.

The mode is the application's choice because neither behavior is right everywhere. Reporting turns every revoke during an outage of the whole cache into an error, although the revokes worked. `FailOpen` keeps sign-out answering 200, and the cap bounds what it costs. `FailClosed` is the default because a silent success is the worse failure for a security operation, as ADR-0012 found for the rate limits.

The cap applies to copies of live sessions only, because those are the copies that accept a token. Capping revoked copies and gone values would break ADR-0011's invariant that they outlive every older copy. A five-minute cap costs a session in use one database read every five minutes. Today it is read once and then served from the cache until it ends. The cap is the bound under `FailOpen`, and on the paths that can't report.

`makeRoom` only logs, because the session it ends counts against a limit. A stale copy of it is one extra session for at most the cap. Reporting would refuse sign-ins during a cache outage.

`RevokeAllForUser` revokes every row before it reports, because during an outage of the whole cache, every cache write fails. Stopping at the first one would leave the user's other sessions valid in the database too.

## Consequences

- **Gains:**
  - Under the default, a revoke that returns nil has ended the session in the cache too. Calling a revoke again completes one that reported an error.
  - The row is revoked whatever the cache does.
  - No copy of a live session stays cached longer than the cap, on any path.
  - The application chooses, with a value that a file can carry.
- **Costs and risks:**
  - During a cache outage, sign-out answers `503`. So do password reset, two-factor setup, and email-change revert, although their change was saved and the rows were revoked.
  - During an outage of the whole cache, every revoke reports an error, although it worked. Retries report errors too, until the cache is back.
  - A client that retries a sign-out reaches the revoke only on a replica that still accepts the session. A replica that reads the row refuses the request with `401`, and the stale copy stays until the cap.
  - With Redis, a session in use is read from the database every 5 minutes.
  - A repeated revoke writes to the cache, where today it returns at once. `RevokeAllForUser` writes one entry for each revoked session of the user that hasn't expired.
  - Under `FailOpen`, a revoked session can validate on some replicas for up to the cap, and no caller hears of it.
  - `TestSessionCacheFailuresAreLogged` changes: under `FailClosed`, its revoke returns the error.
  - Password reset, two-factor setup, and email-change revert can't be retried after their `503`. The reset and revert links are used up, and `Confirm` has no setup left, so the stale copies stay until the cap. Two-factor `Confirm` also returns no recovery codes, and the user needs a new set.
  - Password reset used to skip the password changed notice when ending the sessions failed. That would now happen at every reset during a cache outage, so the notice goes out whenever the password changed.
- **Follow-up work:** the decision was built in five steps, all done:
  1. The two settings, their defaults, `Validate`, and Boot's Warn line with its `cache_ttl` field.
  2. The cap in `cacheSet`.
  3. In `auth/session.go`: the report, the write on a repeated revoke, and `RevokeAllForUser`'s pass over revoked sessions. In `afterPasswordChange`: the notice after a failed revoke.
  4. Tests: the reproduction test under the default, a `FailOpen` case that checks the cap, `TestSessionCacheFailuresAreLogged` in both modes, `RevokeAllForUser` during an outage of the whole cache, sign-out and password reset over a cache that is down, and Boot's warning and refusals.
  5. Docs: the session cache in [`docs/api/sessions.md`](../../api/sessions.md), the `503` on the plugin pages of the routes that revoke, `relaxed_settings.md`, `logging.md`, and the CHANGELOG.

## Invariants

- The row is revoked before the cache is written, and a cache failure never skips the row's update.
- Under `FailClosed`, `Revoke` and `RevokeAllForUser` return nil only when every cache write they made succeeded.
- A copy of a live session in a `VersionedCache` lives at most `VersionedCacheTTL`. An entry that ends a session outlives every older copy, as in ADR-0011.

## Revisit when

- The cap's database reads show up in measurements. Raise the default.
- Applications want sign-out to keep working during an outage while their other revokes report. Then the mode can be set per operation.
- `Evict` gets an error to return, so that a user's deletion can report a failed write. It has one since 2026-12-25: see [ADR-0023](0023-refusing-a-deletion-that-cant-clear-the-session-cache.md).
- Callers ignore the error in practice, so that stale copies last until the cap anyway.

## References

- `auth/session.go`: `revokeModel`, `writeRevoked`, `RevokeAllForUser`, `makeRoom`, `cacheSet`, `cacheRevoked`, `Evict`, and `Discard`
- `core/auth-options.go`: `SessionConfig`, `UnversionedCacheTTL`, `VersionedCacheTTL`, and `CacheFailureMode`
- `engine/init.go`: `logBootSummary`
- `core/ratelimit.go`: `FailureMode`
- `errs/errors.go`: `NewServerBusy`
- `plugins/emailpassword/reset.go` (`afterPasswordChange`), `plugins/twofactor/setup.go`, and `plugins/emailverification/change.go`: the flows that revoke after they save their change
- `tests/store/managers_test.go`: `TestSessionRevokedWhileTheCacheIsUnreachableIsRefused`, `TestSessionCacheFailuresAreLogged`, `TestSessionRevokeAllRevokesEveryRowWhileTheCacheIsDown`, and `TestSessionCacheCapsTheCopiesOfLiveSessions`
- `tests/plugins/emailpassword_test.go` (`TestSignOutReportsASessionCacheItCouldNotWrite`), `tests/plugins/passwordreset_test.go` (`TestPasswordResetWhileTheSessionCacheIsDown`), and `tests/engine/session_cache_test.go`
- [ADR-0011](0011-ordering-session-cache-writes-by-row-version.md): the versions, and the lifetimes of the entries that end a session
- [ADR-0012](0012-failing-closed-when-a-rate-limit-count-fails.md): `FailureMode` and `503 server_busy`
- [`../guidelines/service_ready_components.md`](../guidelines/service_ready_components.md): several replicas, and settings as data
