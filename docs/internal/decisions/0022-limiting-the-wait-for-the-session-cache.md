# 0022. Limit how long an operation waits for the session cache

- **Status:** Proposed
- **Date:** 2026-12-25
- **Affects:** `core` (`SessionConfig`), `auth` (`DefaultSessionManager`), and every application with a session cache, through the new default

## Context and problem

When the session cache (`BootConfig.KV`) fails, the session manager goes on with the database: a lookup reads the row, and a revoke handles the failed write as [ADR-0014](0014-reporting-a-failed-session-cache-write.md) says. That works for a cache that refuses connections, because each call fails at once.

A cache can also stop answering while its connections stay open, for example when the Redis process hangs or the network drops packets. Nothing in Behemoth limits the wait then. These times were measured on 2026-12-24, with go-redis's default settings and a frozen Redis:

| Operation | Time | Result |
| --- | --- | --- |
| `GET /session` | 15 s | `200`, from the database |
| `POST /sign-out` | 15 s | `503 server_busy` |
| `Store.DeleteUser` for a user with 10 sessions | over 30 s, the limit of the test | the user is not deleted |

Every signed-in request reads the cache, so every one of them waits. `Store.DeleteUser` calls the cache once for each session inside its transaction, which stays open for that time.

A rate-limit count has had a limit since [ADR-0012](0012-failing-closed-when-a-rate-limit-count-fails.md): `RateLimitConfig.Timeout`, 500 ms by default.

## Decision drivers

In priority order:

1. A cache that hangs costs a request little more than a cache that is down.
2. The time doesn't grow with the number of sessions an operation is about.
3. A revoke reports a write that it couldn't make, as ADR-0014 requires.
4. It works with any client. Behemoth gets a go-redis client that the application built, and such a client ignores a context's deadline unless `ContextTimeoutEnabled` is set.

## Options considered

- *Leave it to the client's settings.* Applications set `ReadTimeout`, `DialTimeout`, and `MaxRetries`, and Behemoth stays as it is. Fails driver 1 for every application that doesn't set them, and driver 2 with any setting.
- *A deadline on the context alone.* It needs no goroutine. Fails driver 4.
- *A limit for each call.* Each call runs in a goroutine, and the operation stops waiting after the limit, as a rate-limit count does. Fails driver 2: in a prototype, deleting the user with 10 sessions took 10 seconds.
- *A limit for each call, and no more calls after the first one that reaches it.* The operation waits for one limit at most.
- *Skip the cache for some seconds after a timeout, for all operations.* The next requests wouldn't wait at all. It needs state that all requests share, and a rule for when to try the cache again. Until then, every revoke would report a failure, even if the cache had recovered.

## Decision

Chosen - a limit for each call, and no more calls after the first one that reaches it. `SessionConfig.CacheTimeout` sets the limit, 500 ms by default.

- An operation is one call of a `SessionManager` method, such as `Get` or `RevokeAllForUser`.
- A lookup whose read times out reads the row, and doesn't write the session back to the cache.
- A write that times out, or is left out after a timeout, counts as failed. ADR-0014 says what a revoke does then.
- `SessionConfig.Validate` refuses a negative limit.

## Rationale

Prototypes of the two limits gave these times on 2026-12-25, with Redis frozen:

| Operation | A limit for each call | And no more calls after a timeout |
| --- | --- | --- |
| `GET /session` | 1 s | 0.5 s |
| `POST /sign-out` | 1.5 s | 1 s |
| `Store.DeleteUser` for a user with 10 sessions | 10 s | 1 s |

A sign-out waits twice because it is two operations: the lookup of the caller's session, and the revoke. The deletion waits once before its commit and once after it. Since [ADR-0023](0023-refusing-a-deletion-that-cant-clear-the-session-cache.md), a deletion that times out before its commit rolls back after that one wait, unless `CacheFailureMode` is `FailOpen`.

The limit is a setting because a cache in another region needs a longer one than a cache on the same network. Its default is that of the rate-limit counts, which go to the same storage.

Skipping the cache for a while would save the half second too, but it needs the shared state and the retry rule. It can be added later without a change to the setting.

## Consequences

- **Gains:** a cache that hangs delays a lookup by half a second, down from 15. The transaction of a user's deletion stays short.
- **Costs and risks:**
  - Each signed-in request still waits for the limit while the cache hangs.
  - A cache that is slower than the limit counts as down. A sign-out then answers `503`, although its write may still arrive.
  - When the client ignores the context, a call goes on in its goroutine until the client's own timeout. The client's connection pool bounds how many such calls run at once.
  - A late write is ordered by its version (ADR-0011). In a cache without versions, a late copy can replace a delete, and lives for `UnversionedCacheTTL`. That race exists without the limit too.
  - Every call to the cache starts a goroutine and a timer.

## Invariants

- An operation waits for the session cache for `CacheTimeout` at most, however many sessions it is about.
- A cache write that is left out is reported and logged like one that failed.

## Revisit when

- An application finds half a second for each request too slow during an outage. Then skip the cache for a while after a timeout.
- Applications often raise the limit. Then the default is too low.

## References

- `auth/session.go`: `cacheCall` and `cacheUse`
- `core/auth-options.go`: `SessionConfig.CacheTimeout`
- `tests/store/session_cache_timeout_test.go`: each operation against a cache that doesn't answer
- [ADR-0011](0011-ordering-session-cache-writes-by-row-version.md), [ADR-0012](0012-failing-closed-when-a-rate-limit-count-fails.md), [ADR-0014](0014-reporting-a-failed-session-cache-write.md)
