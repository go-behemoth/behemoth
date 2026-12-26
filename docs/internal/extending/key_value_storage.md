# Add a key-value storage

A key-value storage is optional in Behemoth. It holds cached sessions, rate-limit counters, and the tokens of kinds that ask for it. `storage/adapters/redis` is the only adapter today. Use it as the model.

## Implement the interface

`behemoth.KeyValueStorage` in `storage.go` has three methods. An implementation follows these rules:

- `Get` returns `errs.NewKeyNotFound` for a key that doesn't exist or has expired. Any other error means that the storage failed.
- `Set` takes the lifetime in seconds.
- Every method returns `errs.NewEmptyKey` for an empty key.
- Every method returns when its context ends. Behemoth gives its calls a deadline, and a client that ignores it blocks a sign-in. The Redis opener sets `ContextTimeoutEnabled` for this reason.

## Add the optional interfaces

`Boot` finds these interfaces with a type assertion. The storage also works without them:

| Interface | Used for | Without it |
| --- | --- | --- |
| `core.AtomicIncrementer` | rate-limit counters | the `rate_limits` table counts |
| `core.VersionedCache` | cached sessions that an older write can't replace | a session is cached for `SessionConfig.UnversionedCacheTTL` at most |

`Increment` has to count and set the expiry in one step, or a crash between the two leaves a counter that never ends. [`counters.md`](../ratelimit/counters.md) describes the Redis script. `SetIfNewer` has to compare the versions and write in one step too. ADR-0011 explains why.

## Export an opener

An opener lets `behemothd` choose the storage by name in its configuration file. Export a function that returns a `keyvalue.Opener`, as `storage/adapters/redis/open.go` does. The opener follows these rules:

- Check that the storage answers before you return it.
- On an error, close what you opened.
- When the URL is malformed, return an error of your own. A driver's error can quote a piece of the password.

## Test the storage

The tests of the Redis adapter are the model here too:

1. Add `StartNAME` to `tests/testutils/test_setup.go`, with a default image and an environment variable for another one.
2. In `tests/storage/kv_storage_test.go`, pass the storage to `NewKeyValueStorageTestSuite` and call `RunAllTests`.
3. Copy `TestRedisIncrement` and `TestRedisVersionedCache` if the storage has the optional interfaces.
4. Copy `open_redis_test.go` for the opener.
5. Test the behaviors of the client library that the adapter relies on, as `library_contract_test.go` in the Redis folder does.

## Register the storage

These steps make the storage available to the service and the scenario tests:

1. Follow [Add a Go module](overview.md#add-a-go-module).
2. If `behemothd` should offer the storage, add the opener to `KeyValueStorages` in `service/builtin.go`, and update `TestBuiltinHasRedis`, which expects one.
3. Extend the lab. Its `kv` option knows only `none` and `redis`: add the name in `tests/lab/options.go`, and start the storage in `tests/lab/system.go`. The faults of a slow or stopped Redis use a proxy that `lab.go` sets up.
4. Add the storage to `docs/api/supported-databases.md`, and to `docs/api/configuration-files.md` if it has an opener.
