# 0023. Refuse a user's deletion that can't clear the session cache

- **Status:** Proposed
- **Date:** 2026-12-25
- **Affects:** `core` (`SessionManager.Evict`), `auth` (`DefaultSessionManager`), `dispatch` (the data hooks), and every application with a session cache that deletes users

## Context and problem

`Store.DeleteUser` ends the user's cached sessions in two passes ([ADR-0011](0011-ordering-session-cache-writes-by-row-version.md)):

1. `SessionManager.Evict` deletes the copies, inside the transaction and before the commit.
2. `SessionManager.Discard` writes a gone value for each session, after the commit.

[ADR-0014](0014-reporting-a-failed-session-cache-write.md) made a revoke report a cache write that failed. It left `Evict` and `Discard` logging theirs, because `Evict` has no error to return.

After a network failure, the cache still has its copies. The deletion has returned nil by then, and the deleted user's tokens work until the copies expire, after `VersionedCacheTTL` at the latest (5 minutes by default). Deleting the user again can't end them, because the session rows are gone. It takes only one replica that can't reach the cache while the others can. A scenario in `tests/lab` reproduced this on 2026-12-25: `POST /session/token` gave a JWT for a session of a deleted user.

## Decision drivers

In priority order:

1. Under `FailClosed`, a deletion returns nil only when no copy in the cache can still validate a session of the user.
2. A caller that gets an error can finish the deletion by calling it again.
3. A user can be deleted while the cache is down.
4. No new table and no background work, for a failure that is rare and that the cap of ADR-0014 already bounds.

## Options considered

- *Log the failure, as today.* Fails driver 1.
- *Report the failure after the commit.* Fails driver 2: the user is gone, so a second call returns NotFound and leaves the copies.
- *Return the error from `Evict`, before the commit.* The transaction rolls back, and a second call does the whole deletion. Fails driver 3.
- *A cleanup job.* The deletion records the user's sessions in a table, in its own transaction, and a worker in each replica clears the cache until it succeeds. Fails driver 1, because the tokens can work until the worker has run, which takes seconds instead of minutes. Fails driver 4.

## Decision

Chosen - `Evict` returns an error, and `SessionConfig.CacheFailureMode` decides when, as it does for a revoke.

```go
Evict(ctx context.Context, sessions []*models.Session) error
```

- Under `FailClosed`, the default, the first copy that `Evict` can't delete makes it return `errs.NewServerBusy`: `503 server_busy` with `Retry-After: 1`. The data hooks return the error, and `Store.DeleteUser` rolls back.
- Under `FailOpen`, `Evict` logs the failure and returns nil, as before.
- `Evict` leaves out the sessions that have expired. A lookup refuses their copies.
- `Discard` still only logs a failed write.

## Rationale

Driver 1 comes before driver 3 because a deletion that reports success too early can't be repaired. The application believes that the user is gone, and nothing is left to retry. An error leaves everything as it was, so the caller can repeat the deletion. A flow that revokes after it saved its change, such as a password reset, can't offer that.

The job would keep deletions working during an outage, but the sessions would still end only once the cache is back. Every application would need a table, a migration, and a worker for it. An application that has to delete users during an outage can set `FailOpen`, and the cap bounds what it costs.

`Discard` can't report, because the deletion has committed. `Evict` has deleted the copies by then, so a failed `Discard` matters only when a request writes a copy between the two.

## Consequences

- **Gains:**
  - Under the default, a deletion that returns nil has ended the user's sessions in the cache too, except in the case below.
  - A deletion that fails has changed nothing. When only one replica can't reach the cache, a second call can succeed on another.
- **Costs and risks:**
  - During a cache outage, a user who has a session that has not expired can't be deleted under the default.
  - The interface `core.SessionManager` changes. An implementation of an application's own, such as a fake in a test, has to add the result.
  - A copy can still stay for the cap. A request of the user has to write it between `Evict` and the commit, and the cache has to fail after that and before `Discard`.
  - Handlers on `data.user.afterDelete` have run when `Evict` fails. What they did outside the transaction stays, as it does when the commit fails.

## Invariants

- Under `FailClosed`, `Store.DeleteUser` commits only after every copy of the user's sessions that have not expired was deleted from the cache.
- `Evict` writes no gone value, because the deletion can still roll back (ADR-0011).

## Revisit when

- Applications have to delete users during cache outages, and `FailOpen` is too weak for their revokes. Then the mode can be set per operation, or the job can be built.
- The job is built for another flow, such as a password reset. It can then also shorten the time that `FailOpen` leaves here.

## References

- `auth/session.go`: `Evict`, `Discard`, and `cacheFailure`
- `dispatch/datahooks.go`: `AfterDelete`
- `tests/store/delete_user_cache_test.go`, and `TestRedisOutage` in `tests/lab/faults_test.go`
- [ADR-0011](0011-ordering-session-cache-writes-by-row-version.md): why the deletion has two passes
- [ADR-0014](0014-reporting-a-failed-session-cache-write.md): the mode, and the cap
