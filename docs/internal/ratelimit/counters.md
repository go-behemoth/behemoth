# Rate limit counters

This page explains where the rate limiter keeps its counters: in Redis, or in the `rate_limits` table. It covers how the database counter behaves when many requests hit one key at once, and how old counters are removed. [`rate_limiter.md`](rate_limiter.md) explains the rules and the fixed window.

## `AtomicIncrementer`: where counters are kept

```go
type AtomicIncrementer interface {
	Increment(ctx context.Context, key string, ttl time.Duration) (count int64, resetAt time.Time, err error)
}
```

A fixed-window counter needs "add one and return the new count" as one atomic step. `KeyValueStorage` only has `Get`, `Set`, and `Delete`, and get-then-set loses updates under concurrency. `AtomicIncrementer` is that step, and `resolveRateLimitStore` picks the implementation at `Boot`:

| Configured | Counter | Cost per attempt |
| --- | --- | --- |
| a key-value storage that implements `AtomicIncrementer` (the Redis adapter) | Redis | one round trip |
| no key-value storage, or one without it | `dbCounterStore`, which calls `Store.IncrementRateLimit` | a read and a write, repeated on a lost race |

### Why it returns the window's end

A refused client is told how long to wait. With only a count, the limiter knows the window's length and not how much of it has passed, so it could only answer with the whole window: a client refused 50 seconds into a one-minute window would be told to wait 60 seconds instead of 10. Both counters already know the end (the row's `expires_at`, the key's remaining lifetime), so `Increment` returns it.

It is a time and not a duration. A duration starts going stale when it is computed; a time stays right however long the call took.

### The Redis counter

`RedisAdapter.Increment` runs one Lua script:

```lua
local count = redis.call('INCR', KEYS[1])
local ttl = redis.call('PTTL', KEYS[1])
if count == 1 or ttl < 0 then
	redis.call('PEXPIRE', KEYS[1], ARGV[1])
	ttl = tonumber(ARGV[1])
end
return {count, ttl}
```

- One script, so the expiry is set with the first increment. `INCR` followed by a separate `EXPIRE` leaves a counter that never resets if the process stops between the two.
- A counter without an expiry is given one (`ttl < 0`). It should not exist, and if it does it would otherwise count forever.
- `resetAt` is this process's clock plus the key's remaining lifetime. Redis's clock and the application's don't have to agree.
- Keys are prefixed `ratelimit:`, apart from the session cache's `session:` keys.
- Redis removes the key itself. There is nothing to purge.
- An attempt can count more than once. When a connection ends before the reply, go-redis sends the script again, up to three times by default. Redis may have run it already, so the count can be too high. It is never too low. A count that goes from `Max` to `Max+2` this way skips `Max+1`, and the window gets no `ratelimit.exceeded` event. Turning the repeat off would be worse for the user: the attempt has counted all the same, and under `FailClosed` the request would get a `503`. `TestLibraryRepeatsACommandWithoutAReply` in `storage/adapters/redis` checks when go-redis repeats a command.

### Limit of the interface

`Increment(key, ttl)` can only express fixed-window counting. A sliding window or a token bucket needs more state than one counter: a script on Redis, a different table shape in the database. Those should be separate optional capabilities with their own fallbacks, not extensions of this one. For throttling sign-in, sign-up, and password reset, a fixed window is usually enough.

## The database counter

### Table

```go
type RateLimit struct {
	Key       string    // column limit_key, primary key
	Count     int64     // column count
	ExpiresAt time.Time // column expires_at, indexed
}
```

- One row per key. `Count` is the number of attempts in the window that ends at `ExpiresAt`.
- The key column is `limit_key`, not `key`. The SQL adapters emit column names unquoted, and `KEY` is a reserved word in MySQL and SQL Server.
- The table is always declared, even when a key-value store does the counting. See [`../models/models.md`](../models/models.md).

### `IncrementRateLimit(ctx, key, ttl)`

It counts one attempt and returns the count in the current window and the window's end (the row's `expires_at`). This is a fixed window:

- The first attempt for a key creates the row with count 1 and `expires_at = now + ttl`.
- Each later attempt inside the window adds one.
- The first attempt after `expires_at` resets the count to 1 and opens a new window.

It does not use a transaction, a database-specific upsert, or `count = count + 1`. The `Database` interface has none of those in a portable form. Instead it is a compare-and-swap built on the `UpdateOne` convention, which re-checks its condition in the write itself:

1. Read the row for the key.
2. No row: insert one with count 1. If the insert fails with `DuplicateKey`, another call created it first, so start again.
3. Row found, window still open: update to `count + 1` **where the count is still the value that was read**.
4. Row found, window passed: update to count 1 and a new `expires_at` **where the count is still the value that was read and `expires_at` is still in the past**.
5. If the update matched no row, another call wrote first, so start again.

The guarantee is that no two calls return the same count for one window. The contract test runs 20 concurrent calls on SQLite and Postgres, through the raw SQL, GORM, and Bun adapters, and checks that the counts are exactly 1 to 20.

The extra `expires_at` condition in step 4 is what stops two calls from both resetting an expired window. The second one finds `expires_at` in the future again, fails its guard, re-reads, and increments to 2.

## Behavior on contention

Each attempt costs one read and one write, and a call that loses a race repeats both.

Contention behaves as follows:

- Every lost race is someone else's success. When several calls read the same count, exactly one write matches. The others retry. The counter always moves forward; no call blocks another.
- Retries are bounded. `rateLimitAttempts` is 32. A call gives up only after losing 32 races in a row, which needs at least that many other calls to have incremented the same key in the meantime.
- Giving up returns an error, not a count. The limiter treats it as a store failure, so the rule's failure mode decides what happens to the request.
- The rule's timeout also ends the retries. The loop runs under the context `allowWithin` gives it, so a call still retrying at the deadline fails, and the check counts as `timeout`.

The situation that exhausts the retries is a flood of requests on one key, which is what a limit is meant to stop. Under the default `FailClosed`, the requests that give up are refused with `server_busy`. A rule set to `FailOpen` lets them through, so keep the rules that protect sign-in and similar endpoints closed. For high-traffic keys, prefer a key-value store with a native atomic increment: the database counter is the fallback, and the slower path by design, with two round trips per attempt at best.

In practice the number of calls contending for one key is limited by the database connection pool, so 32 consecutive losses needs a pool and a burst both well above that size.

Other things to know:

- Do not call it inside a transaction. On Postgres a `DuplicateKey` error aborts the enclosing transaction, so the retry in step 2 would fail. `dbCounterStore` uses a store of its own that is never bound to a transaction.
- The clock is the application's, not the database's. `expires_at` is computed from the store's clock, in UTC. Application servers with skewed clocks disagree about when a window ends by the amount of the skew.
- Fixed windows allow a burst across the boundary. A client can make `Max` attempts at the end of one window and `Max` more at the start of the next.

## Removing old counters

A counter row is reused when its key is seen again: the expired window is reset in place. So a key that keeps coming back never needs cleaning up.

Rows only accumulate for keys that never return. With keys built from client IP addresses or emails, that is most of them, and the table grows without bound.

`Store.PurgeExpiredRateLimits(ctx)` deletes every row whose `expires_at` is at or before now. `expires_at` is indexed for this.

The purge follows these rules:

- It is safe to run at any time and from several processes. Deleting an expired row loses nothing: the next attempt for that key starts at 1 either way.
- It can race with an increment that is resetting the same expired row. The increment's update then matches no row, and it retries and inserts.

`Store.Purge` calls it on every run, with the store's other purges. An instance runs `Purge` on a timer when `BootConfig.Purge` has an interval (`engine/purge.go`). Without one, the application runs it from a schedule of its own, such as a Kubernetes CronJob. For the counters alone, an interval about as long as the longest configured window is enough.

## Design decisions

### `Increment` returns the end of the window

See [Why it returns the window's end](#why-it-returns-the-windows-end). The alternative kept the interface and reported the whole window as the retry-after, which tells a client to wait up to a window too long.
