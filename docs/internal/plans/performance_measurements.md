# Performance: the first measurements

This page records the measurements of 2026-10-22 and 2026-10-23, and what they showed. [`performance_testing.md`](performance_testing.md) is the plan that builds on them.

## Setup

The measurements ran in a throwaway module outside the repository. Its `go.mod` pointed at the checkout with `replace` directives, so it built against the working tree. There were two runs:

| | Run 1 | Run 2 |
| --- | --- | --- |
| Date | 2026-10-22 | 2026-10-23 |
| Commit | `4582efe` | `4582efe`, with `utils/password.go` removed |
| Machine | Intel Core i7-14650HX, 16 cores, 24 threads, Linux 7.0 | the same |
| Power | not recorded | on battery, `powersave` governor |
| Go | 1.26.4, linux/amd64 | the same |

The flow benchmarks booted Behemoth with this configuration:

- The email and password plugin alone, through `engine.Prepare` and `engine.Boot`.
- SQLite, in a file in a temporary directory, in WAL mode (`_journal_mode=WAL`). The tables were created the way `tests/testutils.MigrateApp` creates them.
- The `net/http` adapter on an `http.ServeMux`, with the session token in a header (`httpapi.DeliveryHeader`).
- One user, signed up and signed in by calling the plugin in the process. That sign-in's token is the one the session check uses.
- No key-value store, so sessions and rate-limit counters are in the database.
- No telemetry, except where database calls were counted.
- Core's per-address limits on sign-in and sign-up turned off (`Disabled` in `RateLimitConfig.Rules`) in the timed benchmarks, because one address signs in thousands of times. They stayed on where database calls were counted.

Every benchmark used `b.Loop` and reported allocations. The time per operation of a `b.RunParallel` benchmark is the wall time divided by the operations of all goroutines. A lower number means more throughput in total, not a faster single call.

## Time and memory per operation

Run 1, on one goroutine unless the row says otherwise:

| Operation | Time | Memory | Allocations |
| --- | --- | --- | --- |
| `Argon2idHasher.Hash` with `DefaultParams` | 33.0 ms | 64.0 MiB | 101 |
| Sign-in over HTTP, right password | 30.7 ms | 64.1 MiB | 657 |
| Sign-in over HTTP, wrong password | 30.3 ms | 64.0 MiB | 452 |
| Sign-in over HTTP, unknown email | 29.1 ms | 64.0 MiB | 313 |
| Session check (`Authenticator.Authenticate`) | 19.1 us | 8.9 KiB | 137 |
| Session token check (`SecretHasher.Verify`) | 1.08 us | 656 B | 9 |
| `DefaultKeyManager.Current`, from the cache | 37.9 ns | 0 | 0 |
| `DefaultKeyManager.Current`, 24 goroutines | 74.5 ns | 0 | 0 |
| `BenchmarkDefaultKeyManager_Current` as written | 9.6 us | 6.7 KiB | 84 |

The table shows these points:

- A password flow costs one Argon2id hash, and the hash is almost all of its time and memory.
- A session check takes about 19 us on SQLite in the same process. [Where a session check spends its time](#where-a-session-check-spends-its-time) shows that Behemoth's own code is a small part of it. Over a network, the database round trip dominates.
- A key manager lookup takes 38 ns. The existing benchmark reports 9.6 us for it, 250 times more, because it builds the manager on every iteration (L55).
- With 24 goroutines, a lookup takes 74 ns instead of 38 ns, so the total rate halves as goroutines are added. Each lookup takes the key manager's read lock twice (L56). It is under 1% of a session check.

## Password hashes in flight

A parallel benchmark hashed on every P at once, so the number of hashes in flight equalled P. Each run went under `/usr/bin/time` for its peak RSS. Run 1:

| Hashes in flight (P) | Time per hash, all goroutines | Hashes per second | Live hash memory | Peak RSS |
| --- | --- | --- | --- | --- |
| 1 | 80.2 ms | 12.5 | 64 MiB | 140 MiB |
| 4 | 24.2 ms | 41 | 256 MiB | 558 MiB |
| 24 | 14.8 ms | 68 | 1.5 GiB | 3.27 GiB |

The table shows these points:

- With one P, a hash takes 80 ms. `DefaultParams` asks for four lanes (`Parallelism: 4`), and one P runs them one after another. The 33 ms of the previous table spread the lanes over 24 Ps.
- Throughput grows much less than the number of Ps: 24 hashes in flight give 68 hashes a second, against 41 with 4. The machine's 24 threads include hyper-threads and efficient cores, and Argon2id is designed to be bound by memory bandwidth. Which of these limits it here was not measured.
- Peak RSS is about 2.2 times the live hash memory at every level. That matches Go's default `GOGC=100`, which lets the heap grow to twice the live data before a collection. Each hash's 64 MiB becomes garbage when the hash returns, and stays in the heap until the next collection.
- Nothing bounded the hashes in flight when this was measured. Core's limits count per client address, so requests from many addresses started as many hashes as there were requests. 200 sign-ins in flight would hold 12.5 GiB of live hash memory, and about twice that in RSS at the default `GOGC`. Since 2026-10-24, `crypto.PasswordLimit` bounds them per process, at `GOMAXPROCS` hashes by default ([ADR-0010](../decisions/0010-bounding-concurrent-password-hashes.md)), or fewer when Go has a memory limit ([ADR-0019](../decisions/0019-sizing-the-password-hash-bound-to-gos-memory-limit.md)).
- `GOMEMLIMIT` makes the collector run sooner as the heap nears the limit. It trades CPU for memory, and it does not bound the live memory.

## Sign-in timing parity

Sign-in answers a wrong password and an unknown email the same way. It hashes the password in both cases, so that the time does not tell them apart (the timing mitigation in `signInBody`). Run 1, ten runs of 20 sign-ins each:

| Case | Mean | Standard deviation |
| --- | --- | --- |
| Right password | 30.32 ms | 0.81 ms |
| Unknown email | 30.74 ms | 1.33 ms |
| Wrong password | 31.26 ms | 1.14 ms |

The differences are within one standard deviation. In the process, on SQLite, the three cases can't be told apart at this resolution. A single run had shown a gap of 1.2 ms between a wrong password and an unknown email, and ten runs did not confirm it.

The cases still differ in database calls, as [Database calls per flow](#database-calls-per-flow) shows. A wrong password makes one call more than an unknown email: the account lookup. In the process that call takes microseconds. Over a network it takes a round trip. An attacker averages many requests, so a gap smaller than the noise of one request can still show. The comparison is repeated against PostgreSQL in [layer 2](performance_testing.md#timing-parity) and in the load tests.

## Database calls per flow

The store reports every call to the `behemoth.Database` interface as an observation of `behemoth.store.duration` (`telemetry.MetricStoreDuration`), with the operation and the table. A `telemetrytest` recorder collected them, with core's limits on. Both runs gave the same counts:

| Flow | Calls | What they are |
| --- | --- | --- |
| Sign-up over HTTP | 6 | The rate-limit counter's read and write, the user lookup, and a transaction that creates the user and the account. The transaction counts as one call, and each create in it as one more. |
| Sign-in, right password | 5 | The counter's read and write, the user lookup, the account lookup, and the session's create. |
| Sign-in, wrong password | 4 | The counter's read and write, the user lookup, and the account lookup. |
| Sign-in, unknown email | 3 | The counter's read and write, and the user lookup. |
| Session check | 1 | The session lookup by its lookup hash. |

The counter's write is a create when the key has no row yet, and an update otherwise.

The counts show these points:

- Without a key-value store, every request that a rule limits costs the counter a read and a write. `Store.IncrementRateLimit` writes only if the count is still the one it read, and reads again if another call wrote first, up to 32 times. Under many concurrent requests on one key, each lost race is another read and write. After 32 lost races the call fails, and the limiter's failure mode decides, which is fail open by default. [Load scenario 4](performance_testing.md#scenarios) measures it.
- The session check makes no write, because rolling expiration is off while `SessionConfig.UpdateAge` is zero (L23). With it on, a check that extends the session adds a read by ID and an update.
- With a key-value store, a session found in the cache costs no database call: a `GET` and a JSON decode replace the lookup. The counters move to the store's atomic increment (the Redis adapter). This comes from reading the code. It was not measured.
- The counts are of calls to the `Database` interface, so they are the same on every adapter. A call that an adapter turns into several statements still counts once.

## Where a session check spends its time

Run 2 profiled the session check, on one goroutine and on 24.

### Size the connection pool

With the default pool, the parallel session check got slower past 4 goroutines: 10.0 us per check at 4, and 27.9 us at 24. At 24 goroutines, 62% of the CPU samples were in `database/sql` opening connections (`DB.conn`, then the go-sqlite3 driver's `Open`). `database/sql` keeps two idle connections by default. With more goroutines than that, most queries closed a connection and opened a new one. The cause was the harness, not Behemoth.

Every flow benchmark and load test sets the pool, and an application should too: the maximum of idle connections (`SetMaxIdleConns`) has to cover the queries that run at once.

### Scaling

With `db.SetMaxIdleConns(64)`, run 2:

| Goroutines (P) | Time per check, all goroutines | Checks per second |
| --- | --- | --- |
| 1 | 19.9 us | 50,000 |
| 2 | 10.3 us | 97,000 |
| 4 | 6.8 us | 148,000 |
| 8 | 5.3 us | 187,000 |
| 24 | 34.3 us | 29,000 |

Throughput grows up to 8 goroutines and falls sharply at 24. The cause is not settled. The CPU profile at 24 goroutines is mostly cgo calls into SQLite and runtime spinning, and Behemoth's own functions are 1.6% of it. The flow benchmark on PostgreSQL shows whether the drop belongs to SQLite (see [Open questions](performance_testing.md#open-questions)).

### CPU

The CPU profile at 24 goroutines, as shares of all samples:

| Where | Share | Counted |
| --- | --- | --- |
| The SQLite adapter's `FindOne` and everything below it | 75% | cumulative |
| cgo calls (`runtime.cgocall`) | 34% | cumulative |
| `database/sql`'s `Row.Scan`, which includes parsing the times SQLite stores as text | 32% | cumulative |
| Allocation (`runtime.mallocgc`) | 19.5% | cumulative |
| The background garbage collector (`runtime.gcBgMarkWorker`) | 8.4% | cumulative |
| Behemoth's own functions | 1.6% | flat |

A cumulative share includes the functions a function calls, so the cumulative rows overlap. A flat share counts only the time spent in the function itself.

### Allocations

A memory profile of 20,000 checks on one goroutine recorded every allocation (`-memprofilerate 1`). It places about 130 of the 137 allocations of a check:

| Source | Allocations per check |
| --- | --- |
| The go-sqlite3 driver: row values, column types, and strings copied from C | 74 |
| Behemoth's SQL adapter code: the `WHERE` clause, the query, and the scan targets | 17 |
| The HMAC, SHA-256, and hex encoding of the lookup hash and the check | 10 |
| Turning the row into a model (`models.GenerateModelFromRows`) | 9 |
| Other Behemoth code | 7 |
| `database/sql` | 7 |
| `fmt` | 3 |

More than half of the allocations belong to the driver, and they change with the driver. An allocation budget on this path measures the driver too (see [Allocations per operation](performance_testing.md#allocations-per-operation)).

### Noise between runs

The same benchmarks gave different numbers on the two days:

| Benchmark | Run 1 | Run 2 |
| --- | --- | --- |
| Session check, one goroutine | 19.1 us | 32.7 us to 33.5 us, three runs |
| `SecretHasher.Verify` | 1.08 us | 0.94 us |
| `DefaultKeyManager.Current`, 24 goroutines | 74.5 ns | 101 ns |

In run 2, the session check took 36.8 us as a loop on one P and 19.9 us as a parallel benchmark on one P. That is the same work in the same process. On battery with the `powersave` governor, the clock speed changes during a run. Timings compare only within one run, on one machine, in one power state. This is why [CI](performance_testing.md#ci) reports timings and does not gate on them.

## Binary size and dependencies

Three programs measured what Behemoth adds to an application. Each has the same application dependencies: `net/http`, `database/sql`, and the `lib/pq` driver.

- `base` serves one route and opens a database, without Behemoth.
- `min` adds `engine.Prepare` and `engine.Boot` with the email and password plugin, the `net/http` adapter, and the PostgreSQL adapter.
- `all` adds the other six plugins: email verification, magic link, OAuth, phone number, two-factor, and username.

Each was built with `go build -trimpath`, with and without `-ldflags="-s -w"`. Run 2:

| Program | Size | Stripped | Packages linked | Behemoth packages |
| --- | --- | --- | --- | --- |
| `base` | 9.11 MiB | 6.32 MiB | 195 | 0 |
| `min` | 11.56 MiB | 8.09 MiB (+1.77) | 231 | 24 |
| `all` | 12.88 MiB | 9.03 MiB (+0.94) | 240 | 32 |

Run 1 gave the same stripped sizes. Its programs linked two more packages each, `x/crypto/bcrypt` and `blowfish`, through `utils/password.go`. For comparison, run 1 also built these programs:

| Program | Stripped |
| --- | --- |
| `examples/init`: Gin, OpenTelemetry, three plugins, PostgreSQL | 28.95 MiB |
| `cmd/behemoth` | 2.89 MiB |

The size of each package's symbols in `all`, from `go tool nm -size` without the uninitialized data (BSS), run 1:

| Package | Symbols |
| --- | --- |
| `plugins/twofactor` | 76.9 KiB |
| `crypto` | 58.7 KiB |
| `auth` | 56.5 KiB |
| `plugins/oauth` | 53.1 KiB |
| `dispatch` | 50.1 KiB |
| `store` | 49.2 KiB |
| `plugins/emailverification` | 46.4 KiB |
| `engine` | 44.9 KiB |
| `plugins/emailpassword` | 37.8 KiB |
| `plugins/phonenumber` | 36.1 KiB |
| `models` | 35.4 KiB |
| `schema` | 30.3 KiB |
| `httpapi` | 27.0 KiB |
| Every Behemoth package | 821 KiB |
| Third-party: `blake2b` 23.1, `argon2` 21.5, `jwt/v5` 21.5, `uuid` 4.4, `hkdf` 1.5 | 72 KiB |

Besides its own packages, `min` links these packages that `base` does not: `encoding/json`, `log/slog`, `hash/fnv`, `github.com/golang-jwt/jwt/v5`, `github.com/google/uuid`, and `golang.org/x/crypto/argon2`, `blake2b`, and `hkdf`, with `golang.org/x/sys/cpu`.

The numbers show these points:

- Behemoth with every plugin adds 2.7 MiB to a stripped program. About 821 KiB of it is Behemoth's own symbols, and about 72 KiB its third-party packages. The rest is the standard packages it brings, such as `encoding/json` and `log/slog`, and the runtime's tables for the added functions and types.
- An application's framework and telemetry weigh more. Behemoth is under a tenth of `examples/init`.
- The layout already limits the cost to what an application uses. Each router, storage, and telemetry adapter is a module of its own, so an application downloads and links only those it imports. Each plugin is a package of its own, so one plugin links 24 Behemoth packages and all of them link 32. The root module imports four third-party packages.
- The linker drops the functions that nothing reaches. The unused `utils.GeneratePasswordHash` linked in at 296 bytes, though its package was imported. A package is linked with its `init` work, its package-level variables, and the methods of its types that reach an interface, whether the application uses them or not.
- `jwt/v5` registers its RSA, ECDSA, and Ed25519 signing methods at `init`. `crypto/tls`, which any HTTP server links, already brings those packages, so they cost nothing more.
- No package of the root module calls `reflect.Value.Method` or `MethodByName`, or uses `text/template` or `html/template`. Any of them would make the linker keep every exported method of every type it reaches.
- `-s -w` removes the symbol table and the DWARF data: about 30% of the program, 11.56 MiB to 8.09 MiB. It is the application's choice.

## What the measurements say

- Behemoth's cost has two parts. A password flow is bound by Argon2id, in CPU and in memory. Every other flow is bound by its database calls. Behemoth's own code is a small share of either.
- The largest risk was memory under concurrent password flows, not speed. `crypto.PasswordLimit` bounds it since 2026-10-24.
- The database calls of a flow are few and can be counted exactly, which makes them the best regression check.
- Sign-in timing parity holds in the process. It needs a check over a network.
- Size has no large reduction to offer. The checks keep it where it is and show growth.
- Three things can spoil a measurement: the connection pool, the rate limits on one client address, and the machine's power state.
