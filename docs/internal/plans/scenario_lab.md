# Scenario tests: the lab

This page describes the design of the lab behind the scenario tests: which components it reaches, how it injects faults, where a replica runs, and how it handles time, gateways, and keys. [`scenario_tests.md`](scenario_tests.md) has the goals, the scenarios, the decisions, and the steps.

## What the lab reaches

| Area | What a run can swap | What a scenario can make fail |
| --- | --- | --- |
| Database | the 13 combinations, and the release | slow, hanging, refused, cut off, an error partway through a read, a commit that fails or whose reply is lost |
| Redis | present or not, and the release | slow, hanging, refused, cut off, restarted empty |
| Mail and SMS | nothing: a fake receiver | slow, hanging, refused, an error status, an answer that is lost |
| OAuth provider | nothing: a fake provider | the same, for all of it or for one path such as `/token`; changed signing keys; a refresh token used twice |
| Webhooks | nothing: a fake receiver | the same, the same event twice, an outage longer than the retries |
| Secrets | files, or a fake secret manager | rotated under traffic, removed too early, a manager that is gone, fails, or is behind |
| Gateway | none, nginx, Traefik, or HAProxy | a forged client address, a replica that dies behind it |
| HTTP | the five router adapters | a client that disconnects, a burst, the same request twice at once |
| Replica | process or container, their number, memory and processor limits | killed during a request, frozen, restarted, stopped under load, out of memory |
| Time | nothing | days and weeks pass |
| Migrations | the four SQL databases | killed partway, two runs at once |

The webhooks plugin runs in the lab with a callout on each sign-up and one target for events.

## How faults are injected

The lab injects failures in three ways:

| Method | Faults | Where it works |
| --- | --- | --- |
| A TCP proxy between a replica and its database or Redis | slow, hanging, refused, cut off | every database but SQLite, and Redis |
| A wrapper around the `database/sql` driver, inside the replica | an error partway through a read, a commit that fails or whose reply is lost, and on SQLite also slow, hanging, and refused | the 12 SQL combinations |
| Fake servers in the test process | the faults of mail, SMS, the OAuth provider, and webhooks | everywhere, and on the fake clock |

The wrapper sits below the adapters, since the SQL, GORM, and Bun adapters all run on a `*sql.DB`. A wrapper around `behemoth.Database`, as in `faults_test.go`, is too high: it replaces the adapter's answer, so it can't show a mistake in the adapter.

### Cutting a reply

An experiment on 2026-12-24 showed that the proxy alone is not enough. It cut the server's reply to one `SELECT` at one point after another, and the test noted where the error reached the caller. The oldest supported releases ran, with the drivers that `tests/go.mod` names (`lib/pq` for PostgreSQL). The cuts were one byte apart, two for the short lists on MySQL, and 65 to 75 for the 200-row lists.

| Database | Rows in the list | Cuts | Error from the query | Error partway through the rows |
| --- | --- | --- | --- | --- |
| PostgreSQL | 1 | 262 | 242 | 20 |
| PostgreSQL | 3 | 488 | 242 | 246 |
| PostgreSQL | 200 | 304 | 4 | 300 |
| MySQL | 1 | 301 | 246 | 55 |
| MySQL | 3 | 400 | 246 | 154 |
| MySQL | 200 | 304 | 8 | 296 |
| SQL Server | 1 | 236 | 236 | 0 |
| SQL Server | 3 | 430 | 430 | 0 |
| SQL Server | 200 | 302 | 64 | 238 |

- No driver returned a short list without an error. H5 comes from adapters that didn't check for that error.
- On SQL Server, a cut never ends a short list partway, because the driver reads a whole packet before it returns the first row. A user's list of second factors is short, so a proxy would not find H5 there. The driver wrapper returns the error after a set number of rows, on every SQL database.

The wrapper is `testutils.SQLFaults`. It passes on the optional interfaces of the connection it wraps, such as `driver.QueryerContext` and `driver.NamedValueChecker`. Without them, `database/sql` takes another path through the driver than it does in production. From Go 1.27 on, that includes `driver.RowsColumnScanner`, which the MySQL driver has. A driver that lacks an interface all four drivers have today is refused with an error.

On 2026-12-24, the store contract passed through the wrapper, with no fault set, on all 12 SQL combinations with Go 1.26, and on MySQL with Go 1.27. The contract keeps running through it on SQLite.

### MongoDB

The replica set tells the driver its own address, and the driver then connects there and not through the proxy. In the same experiment, a delay of 200 ms per reply had no effect on a transaction (1.7 ms) until the connection string had `directConnection=true` (414 ms). Transactions work with that option.

While the server is unreachable, the driver makes every request wait up to 30 seconds for it. The lab sets `serverSelectionTimeoutMS=2000`.

The driver wrapper doesn't cover MongoDB. A read that fails partway there needs a list longer than the first batch and a cut in a later one, or the server's `failCommand`. Deferred until a scenario needs it.

## Where a replica runs

`lab.Main`, called from the package's `TestMain`, makes the test binary run a replica instead of the tests when a variable is set. `tests/service` runs `behemothd` in the same way. The `-in` flag says where that program runs:

| `-in` | Use it for | What it adds |
| --- | --- | --- |
| `process` | writing a scenario, and pull requests | needs no Docker, and a debugger can attach |
| `container` | the nightly run, and before a release | a memory and a processor limit, a read-only file system, a user without privileges, and a network of its own |

The program and its settings are the same in both, and a scenario can kill, freeze, and restart a replica in either. Each replica has its own connection pool, caches, and `singleflight`, as in a deployment.

In an experiment on 2026-12-24, a statically linked test binary ran in a container without an image of its own, mounted into an existing one. It answered after 190 ms, against 70 ms as a process. It saw its memory limit in `/sys/fs/cgroup/memory.max`, and a build with `-race` ran too. The memory limit is the main reason to have containers. The bound on password hashes follows Go's memory limit, and Go doesn't take that from the container ([ADR-0019](../decisions/0019-sizing-the-password-hash-bound-to-gos-memory-limit.md)). A burst of sign-ins in a container shows whether the replica survives.

Step 6 mounts the binary that already runs the test, which is linked dynamically. From the image, it needs only a C library, for the SQLite driver. `gcr.io/distroless/base-debian13` is small and has a recent one. A static binary would take a second build, which took 39 seconds on the development machine.

The lab starts the container with `docker run --interactive`, and treats that command as the replica's process. The command passes on the output, the exit code, and SIGTERM. When the test's process dies, the replica's input ends and the replica exits, as it does without a container.

The containers are in an internal network of Docker. They reach the machine at its address in that network, where the proxies and the fake services listen, and they reach nothing outside. The address is the machine's own only with Docker Engine on Linux. Docker Desktop keeps it in its virtual machine, so replicas in containers don't run there.

Because a replica runs outside the test's process:

- The scenario can't call its Go code. Each replica has a second listener, which exists only in the lab's program. It sets the driver faults, and runs operations that have no route, such as `Instance.RetireVersion`, `AccessToken`, or the deletion of a user.
- A debugger attached to the test doesn't stop in a replica. The lab logs each replica's process ID, to attach to.
- A race report ends up in the replica's log. With `-race` the replicas have the race detector too, and the lab fails the scenario when one of them reports a race.
- A killed test could leave replicas behind. Each process holds a pipe from the test and exits when the pipe closes, and Ryuk removes the containers.
- A container needs a Linux binary. On macOS, use `process`.

The replicas use Behemoth's defaults, such as the 500 ms limit of a rate-limit count that `testutils.Boot` raises. Password hashing is the exception: it runs at its lowest cost, so that a scenario doesn't spend its time there. A scenario about hashing sets the default cost.

On SQLite, the replicas open the same file. SQLite lets one transaction write at a time, so it shows fewer races than the other databases. The scenarios with two replicas run there in every pull request.

## Time

Some of Behemoth's rules last seconds, and others weeks. `engine.BootConfig` has no clock, so the lab tests them in two ways.

### Short lifetimes

Most lifetimes are settings, so a scenario can start Behemoth with a session of a few seconds. Such a scenario checks that every replica enforces the expiry, on every database and with Redis. It has limits:

- A test that waits for a short lifetime races the system. With a session of three seconds and a database slowed by two, the session can expire during the sign-in that created it.
- The dates of a JWT are whole seconds, so a lifetime of three seconds is off by up to a third.
- Some times are not settings: the 30-second step of a TOTP code, and the OAuth plugin's 24 hours for a provider's discovery document and one hour for its keys.
- The defaults never run: the 7-day session, the purge after 30 days, the 72-hour revert link.

The lab therefore uses short lifetimes only for expiry across replicas and in Redis. Such a scenario sets 10 seconds or more, has no slow fault, and waits for the expiry that the server reported.

### A fake clock

`testing/synctest`, in Go's standard library, runs code with a fake clock. The clock moves when every goroutine waits, so `time.Sleep(8 * 24 * time.Hour)` returns at once, and timers fire on the way. It needs no change to Behemoth, and `engine/purge_test.go` uses it already.

An experiment on 2026-12-24 ran the whole of Behemoth in it, with the default lifetimes and an hourly purge, on SQLite and on a PostgreSQL container:

| Day | `GET /session` | Rows in `sessions` |
| --- | --- | --- |
| 0 | `200` | 1 |
| 6 | `200` | 1 |
| 8 | `401` `session_expired` | 1 |
| 40 | `401` `session_invalid` | 0, removed by the purge |

The run on SQLite took 0.18 seconds. The drivers of MySQL, SQL Server, and Redis also let 40 days pass, in a test without Behemoth.

`lab.Bubble` starts such a system, with the same `lab.Client`, the same invariants, and the same flags:

```go
func TestSessionLife(t *testing.T) {
	lab.Bubble(t, func(l *lab.Lab) {
		c, u := l.SignedIn()
		l.Pass(5 * 24 * time.Hour)
		c.MustBe(u)
		l.Pass(3 * 24 * time.Hour)
		c.Session().MustBeRefused("session_missing") // the browser dropped the cookie
	})
}
```

It has these limits:

- The clock stops at the test's process, so there are no other replicas and no containers. The client calls the router without a network, and the fake services answer through `outbound.Options.Transport`.
- MongoDB's driver keeps a goroutine waiting on the network, and the clock then never moves. These scenarios skip MongoDB.
- Redis has a clock of its own, and keeps an entry with a lifetime of one minute through 40 fake days. The replica has no Redis there, whatever `-kv` says. Expiry in Redis stays with the short lifetimes.
- The proxy's faults don't work, because a slow reply takes real time. Those of the fake services do.
- The webhooks plugin sends no events there, unless the scenario asks for them with `lab.SendsEvents`. It looks for them in the database every 5 seconds, which is 700,000 times in six weeks. Eight days take about 3 seconds.
- The clock doesn't move while a goroutine waits for a `sync.Mutex`. Two sign-ins at a provider that hangs stop it, because the second waits for a lock that the first one holds (M72).
- Go doesn't allow subtests on the fake clock, so a scenario can't have parts.

### Clocks that differ between replicas

Two machines can disagree on the time, and neither way above imitates that. A changed copy of Go's `time` package can: an experiment built a program with it through `go build -overlay`, and moved its clock by 40 days. That needs a Go installation outside the module cache and a patch that each Go release can break, and timers don't move with the clock. Deferred until a problem with differing clocks is suspected.

## Gateways

`tests/gateway` already runs nginx and Traefik as gateways that ask `GET /session` about each request to another service. In the lab, the gateway stands in front of the replicas and spreads the requests over them. Every scenario can run behind one with `-gateway`, and these cases need checks of their own:

- Behemoth counts rate limits by the address in `X-Forwarded-For`, when the request comes from a proxy in `RouterConfig.TrustedProxies`. A client that sends the header itself must not get a new limit with each value.
- When a replica dies, the gateway answers `502` or sends the request to another replica. A sign-up sent twice must not become two users, and a one-time code must not work twice.
- When TLS ends at the gateway, the cookies stay `Secure`, and the origin check compares with the public address.

Behind a gateway, the simulated clients can't set `X-Forwarded-For`, since the gateway writes it. They name their address with the PROXY protocol, which all three gateways read. Without a gateway, the lab writes the header itself. It adds a second line after the client's, as HAProxy does, so a pull request covers that case without Docker.

The gateway runs in a container, on a Docker network of the lab. It has one port for all replicas, and one for each replica, so `On` also goes through it. One more port leads to replica 1 while it runs, and to another replica afterwards. `RouterConfig.TrustedProxies` is the network, because the gateway gets its address after the replicas have started.

Each gateway treats a forged header and a dead replica in its own way. This was tried on 2026-12-25 and 2026-12-26 with nginx 1.31, Traefik 3.8, and HAProxy 3.2:

| | nginx | Traefik | HAProxy |
| --- | --- | --- | --- |
| An `X-Forwarded-For` that the client sent | adds the address to the same line, with `$proxy_add_x_forwarded_for` | replaces it | adds a second line, with `option forwardfor` |
| A replica dies after it read a request | sends a GET to another replica, and a POST only with `proxy_next_upstream ... non_idempotent` | answers `502`, also with its `retry` middleware | answers `502`. With `retry-on empty-response` and `option redispatch 1`, it sends a GET or a POST to another replica |

In the lab, nginx and HAProxy have the settings that send a POST again, and Traefik answers `502`. Scenario 16 therefore meets both cases, and the client repeats the request itself after a `502`. Without a gateway, the lab sends the request again as nginx does.

In scenario 16, the replica withholds its answers, and the lab kills it once it has handled every request that the scenario sent. The replica program withholds them in its listener, on the bytes of each connection, so this works under every router.

A connection to the address of a container that was killed gets no answer. By default, Traefik waits 30 seconds for one and nginx waits 60, so the lab gives all three gateways one second.

Before the lab restarts a replica, it makes the replica fail the gateway's health checks, and the replica goes on answering requests for 1.5 seconds. The gateway stops using it in that time, as Kubernetes does with a pod whose readiness probe fails. The replica then starts again at the address that the gateway knows. No request failed this way behind any of the three (2026-12-26).

## Secrets and key management

Behemoth ships no client of a secret manager or a key management service (KMS).

An application can connect a secret manager today, such as Vault or a cloud's. The master secrets then come through a `crypto.SecretSource`, or through files that an agent writes and `secretsource.Dir` reads.

A KMS that never hands out its key can't be connected yet. `crypto.ExternalKeySet` leaves room for one that signs the external JWTs, but `Boot` always derives those keys from the master secret. [ADR-0002](../decisions/0002-deriving-external-jwt-keys.md) lists the steps to change that, and one is a new setting in `BootConfig`. The lab gets a fake KMS when that is built.

The lab has a fake secret manager, which can be slow, gone, refusing, or behind on demand. It also writes the secrets to files, and changes them as Kubernetes does, by moving a symbolic link. `-secrets` chooses between the two. The scenarios cover these cases:

- Each step of a rotation reaches one replica before the other. What one replica signs, hashes, or seals must work on the other.
- A replica lacks the version that the others use. It refuses what they make, and accepts it once it has the version.
- A version is taken out of use after a rotation. Everyone still gets in when the replicas run without it.
- The manager is gone when a replica starts, and when it looks for a new version.

A master secret that comes from the environment can't change while a replica runs. The unit tests of `secretsource` cover that source, and files that can't be read.

A real Vault, or a cloud's emulator, would test client code that isn't in Behemoth. It becomes useful when Behemoth ships such a client.

## Other components around Behemoth

These come after the steps below, in this order. They need no change to the scenarios:

1. A connection pooler, such as PgBouncer, between the replicas and PostgreSQL. When it hands out connections per transaction, prepared statements and session settings don't carry over. Nothing in the repository tests Behemoth behind one.
2. A database that fails over to its standby during traffic. A commit that the old primary confirmed may be missing on the new one.
3. Redis behind Sentinel, or Valkey in its place.
4. A trace collector that is slow or gone. Requests must not wait for it.

## Load

`l.Load` starts requests at a fixed rate, whether or not earlier ones have been answered, as the performance plan's load tests do. A loop that waits for each answer would send less when the system slows down, which is when a scenario needs the pressure.

Each simulated client has an address of its own, sent as `X-Forwarded-For` from a trusted proxy, so the rate limits stay on. Behind a gateway it uses the PROXY protocol (see [Gateways](#gateways)).

`Wait` logs the counts per status, and the slowest answers. A slow answer fails no scenario, because the numbers depend on the machine.
