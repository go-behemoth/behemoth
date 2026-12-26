# Scenario tests

This document describes the design of `tests/lab`, a package for testing Behemoth as a running system. A scenario is a Go test that starts Behemoth with chosen components, sends it traffic, makes something fail, and checks what callers saw. The components are chosen when the test runs, so one scenario covers every database, router, gateway, and number of replicas.

**Status:** built, as of 2026-12-26. [Implementation steps](#implementation-steps) lists the steps and what they found. The results of experiments outside the repository are in [Cutting a reply](#cutting-a-reply), [Where a replica runs](#where-a-replica-runs), and [A fake clock](#a-fake-clock).

The documents it builds on are:

- [`../testing/testing.md`](../testing/testing.md): the tests that exist, what CI runs them against, and the failure injection tests of the flows.
- [`performance_testing.md`](performance_testing.md): the load tests that measure speed and capacity. [What changes in the performance plan](#what-changes-in-the-performance-plan) lists what the two share.
- [`../guidelines/service_ready_components.md`](../guidelines/service_ready_components.md): a component stays right with several replicas. The scenarios check that.
- [`../guidelines/transport_neutral_flows.md`](../guidelines/transport_neutral_flows.md): a flow gives the same guarantees however it is reached. The scenarios reach the flows through HTTP.

## Terms

| Term | Meaning |
| --- | --- |
| Lab | The package `tests/lab`, and the system it starts for one scenario: the replicas, their database and Redis, the gateway in front of them, and the fake outside services. |
| Scenario | A Go test that uses the lab. |
| Replica | One copy of the lab's program, which runs Behemoth with every plugin behind one of the router adapters, as a process or in a container. |
| Fault | Something the lab makes go wrong, such as a slow database. |
| Invariant | A rule that holds in every scenario. The lab checks it at the end without the scenario asking. |

## Context

The existing tests leave three gaps:

- Before step 2, most plugins ran on SQLite only. `tests/store` runs the store on 13 combinations of adapter and database, but `tests/plugins` runs the plugins on SQLite. `tests/service` adds sign-ins by password and magic link on PostgreSQL and MySQL. No test noticed a two-factor or OAuth flow that misbehaves on another database than SQLite, as H5 does: on SQL Server, v0.2.0 can skip the second factor when a list read fails partway.
- `tests/plugins/faults_test.go` fails each database call of each flow in turn, with an error in place of the call. No test covers a slow call, a call that never returns, or a read that fails after its first rows, across the flows.
- Before step 5, races between replicas were mostly read from the code. The entries for M33 and M34 in `docs/ongoing.md` said "not reproduced".

Most of the parts exist, and before step 1 each was private to one test:

| Part | Where it is |
| --- | --- |
| The 13 combinations of adapter and database, by name | `testutils.Databases`, since step 1 |
| A TCP proxy that forwards, hangs, or refuses | `testutils.Proxy`, since step 4 |
| A program run as a process of the test binary, with its log read | `tests/service/migrate_test.go`, `serve_test.go` |
| A receiver of posted mail | `tests/service/serve_test.go` |
| A fake OAuth provider | `tests/plugins/oauth_providers_test.go` |
| The containers and their images | `tests/testutils` |

## Goals

- Write a scenario once, and run it on any combination of components.
- Reach most of the system: the database, Redis, the outside services, secrets, HTTP, several replicas, the process itself, and migrations.
- Check the same invariants in every scenario, so that a short scenario finds more than its own subject.
- Record enough about a failure to work on it without running the scenario again.

## Non-goals

- Measuring speed or capacity, which the performance plan does. A scenario may put the system under load, and checks that the answers are right.
- Replacing the existing tests. Cryptography, parsing, and rare branches need tests closer to the code. `faults_test.go` stays too: it reaches every database call of a flow, which a scenario can't aim at.
- Testing the standalone service's configuration, which `tests/service` and `tests/image` do.
- Running a cluster of production size. Everything runs on one machine.

## A scenario

This scenario slows the database down while users keep coming. [`../testing/testing.md`](../testing/testing.md#scenario-tests) shows how to write one.

```go
func TestSlowDatabase(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		users := l.SignUpMany(50)
		load := l.Load(100, 30*time.Second, func(c *lab.Client) { c.SignIn(users.Any()) })
		time.Sleep(10 * time.Second)
		l.Database().Delay(2 * time.Second)
		time.Sleep(10 * time.Second)
		l.Restore()
		load.Wait()
	})
}
```

`lab.Run` takes the scenario as a function, because `-db all` runs it once per database.

Three rules keep a scenario independent of its components:

- It names the role of a component, such as `l.Database()`, and leaves the product to the flags.
- It reaches Behemoth through HTTP, with `lab.Client`. An operation without a route, such as `Instance.RetireVersion` or the OAuth plugin's `AccessToken`, goes through a method of the lab (see [Where a replica runs](#where-a-replica-runs)).
- It states what it needs, such as two replicas or a Redis. The lab adds what is missing, whatever the flags say.

### Choose the components

Flags of the test choose the components:

```sh
cd tests
go test ./lab -run SlowDatabase -db bun/sqlserver -kv redis -replicas 2
go test ./lab -run SlowDatabase -db all -timeout 60m
```

| Flag | Values | Default |
| --- | --- | --- |
| `-db` | `sql`, `gorm`, or `bun`, each with `/sqlite`, `/postgres`, `/mysql`, or `/sqlserver`; `mongo`; `all` | `sql/sqlite` |
| `-kv` | `none`, `redis` | `none` |
| `-router` | `nethttp`, `chi`, `gin`, `echo`, `fiber`, `all` | `nethttp` |
| `-replicas` | a number | `1` |
| `-in` | `process`, `container` | `process` |
| `-gateway` | `none`, `nginx`, `traefik`, `haproxy` | `none` |
| `-target` | the URL of a deployment that runs already | none: the lab starts its own |

- The defaults need no Docker, so a scenario runs in seconds while you write it.
- `-db`, `-kv`, and `-router` also take several values, with commas between them. The scenario runs once per combination, as subtests, one after the other. One database container runs at a time.
- The package comes before the flags. Other packages don't know the flags, so `go test ./... -db all` fails in them. For that case, each flag also has a variable, such as `BEHEMOTH_LAB_DB`.
- The releases come from the `BEHEMOTH_TEST_*_IMAGE` variables, as in the other tests.

A new database, router, storage, or gateway is one entry in a table of the lab. Every scenario then runs on it.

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

## Invariants

`lab.Client` records each request and its answer. An answer has one of three outcomes:

- **Done:** the server said that it succeeded.
- **Refused:** the server said that it did not.
- **Unknown:** the connection ended, the request timed out, or the answer was a 5xx. The change may be saved or not, and both are right.

At the end of a scenario, the lab ends every fault and checks these rules against the record:

| Invariant | How the lab checks it |
| --- | --- |
| A password alone never gives a full session to a user with a second factor | Every sign-in answer of such a user, and `GET /session` with its token, which has to answer `401` with `session_pending` |
| A session that was revoked or has expired is refused, and gives no JWT | The token of every sign-out that was done, and of every session whose cookie has expired, on every replica |
| A one-time code or link works once | At most one done answer for each code and link |
| A done change is there | Users whose sign-up was done can sign in, and only with their newest password |
| The event of a created or deleted user is sent | The receiver of the webhooks plugin gets `data.user.created` or `data.user.deleted` for the user. It gets one twice only after a fault, and then with the same ID |
| An outage is not reported as the user's mistake | No 4xx for a request that was valid when it was sent, except after an unknown answer to the same step. The scenarios check this one, because the lab can't tell which requests are valid |
| The system recovers | Within 10 seconds of the last fault, `Instance.Ready` and a sign-up on every replica |
| A replica stops cleanly | Exit code 0 after `SIGTERM` within its limit, and no panic and no race in its log |
| Secrets stay out of the logs and the webhooks | No password, token, or code of the record appears in a replica's or the gateway's log, or in a request of the webhooks plugin |
| An email address has one user | The `data.user.created` events name one user for each address, apart from users who were deleted |
| Behemoth knows the client's address | The callout of each sign-up names the address of the client that asked for it |
| The session cookie stays protected | It is `Secure` and `HttpOnly` in every answer |

A scenario can add checks of its own.

### Known issues

Some scenarios fail because of an open entry in `docs/ongoing.md`. The part that fails then runs with `l.KnownIssue("M34", name, part)`. It still runs, and the lab reports its failure as a skip with the entry's number. Whoever fixes the entry changes the call to `l.Part`.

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

## Other test setups

Scripts and other tools fit some of the work better than the lab:

| Setup | What it is best at | Its place |
| --- | --- | --- |
| Go scenarios (the lab) | many combinations, faults at a chosen moment, and checks that know what each client did | this plan |
| k6 scripts | a steady high load and precise latencies | the performance plan |
| A script around `kind` | what only Kubernetes does: rolling updates, probes, mounted secrets | `scripts/kubernetes_example.sh`, which CI runs |
| Docker Compose files | showing a person how to run Behemoth | `examples/` |

Compose files or shell scripts in place of the lab were rejected. Each combination would need a file of its own, a fault at a chosen moment is hard to time from a script, and the invariants need the record of every answer.

With `-target`, the lab starts nothing and sends a scenario to a deployment that runs already, such as the Compose example, the `kind` cluster, or a staging system. That also covers `behemothd` in its own image, which the lab's program does not. A scenario that needs a fault, the second listener, or the fake mail receiver is skipped with the reason. What can run are the flows that send no message, such as sign-up and sign-in, the load, and the invariants that need HTTP only. The deployment has to trust the lab's address as a proxy. Without that, its rate limits count all clients as one.

`-target` creates users and load. It refuses to run without `-target-is-a-test-system`, because nothing tells the lab a staging system from production.

## Load

`l.Load` starts requests at a fixed rate, whether or not earlier ones have been answered, as the performance plan's load tests do. A loop that waits for each answer would send less when the system slows down, which is when a scenario needs the pressure.

Each simulated client has an address of its own, sent as `X-Forwarded-For` from a trusted proxy, so the rate limits stay on. Behind a gateway it uses the PROXY protocol (see [Gateways](#gateways)).

`Wait` logs the counts per status, and the slowest answers. A slow answer fails no scenario, because the numbers depend on the machine.

## When a scenario fails

A failure under load doesn't always happen again, so the lab writes what it knows to the test's artifact folder (`testing.T.ArtifactDir`, kept with `go test -artifacts`):

- the command that runs the same scenario with the same components and seed
- a timeline of the faults, the replicas' starts and stops, and the first requests that broke an invariant
- the log of each replica

The timeline also has every request with its answer. A check at the end can fail because of an early request, and the timeline then shows what happened around it.

`-seed` sets the order of random choices, of which `users.Any()` is the only one so far. It doesn't make two runs the same, because the scheduler and the database have their own timing. For a race, run the scenario many times with `-count`.

## The first scenarios

| # | Scenario | What it covers | Entry | Step |
| --- | --- | --- | --- | --- |
| 1 | Every flow of every plugin, with no fault | each database and each router | | 2 |
| 2 | Six weeks pass for a user who stays signed in, and one who doesn't | session renewal, expiry, the purge | | 3 |
| 3 | Links, codes, and a provider's keys are used just before and just after they expire | every default lifetime | | 3 |
| 4 | The database is slow, then recovers | timeouts and the connection pool | | 4 |
| 5 | The database is gone for a while | 5xx answers, recovery | | 4 |
| 6 | A list read fails partway during a sign-in with a second factor | the adapters' reads | H5 | 4 |
| 7 | Redis is gone during a password reset | the session cache, retries | M45 | 4 |
| 8 | Two unlinks of a user's last two provider accounts at once | isolation between transactions | M33 | 5 |
| 9 | Two replicas refresh one provider token at once | work shared between replicas | M34 | 5 |
| 10 | A user is deleted while they sign in | the session cache | M35, L57 | 5 |
| 11 | Sign-outs and revocations on one replica, requests on another | the session cache, rate limits, expiry in Redis | | 5 |
| 12 | A burst of sign-ins under a memory limit, at the default hash cost | the bound on password hashes | | 6 |
| 13 | The mail receiver is down during sign-ups | the send queue | | 7 |
| 14 | The OAuth provider is slow, then changes its keys | outgoing calls, key sets, refreshes | M72 | 7 |
| 15 | A client forges its address behind a gateway | rate limits, trusted proxies | | 7 |
| 16 | A replica dies behind a gateway | requests sent twice | | 7 |
| 17 | The master secret is rotated under load, and one replica learns of it late | key versions, sealed values | | 8 |
| 18 | The secret manager is slow or gone | startup, rotation | | 8 |
| 19 | A replica is killed under load | done changes are kept, claims of the outbox | | 8 |
| 20 | A replica is frozen while a session is revoked, then goes on | the session cache | | 8 |
| 21 | Replicas restart one by one under load | shutdown, startup | | 8 |
| 22 | A migration is killed partway, then runs again | the migration drivers | M54 | 8 |
| 23 | Two replicas migrate at once | the migration lock | | 8 |
| 24 | The receiver of the webhooks fails, for seconds and for days | callouts, the outbox | | 7 |

Scenarios 22 and 23 skip MongoDB, which has no migration driver. The drivers of PostgreSQL, MySQL, and SQL Server have a migration lock. SQLite lets one transaction write at a time.

## What the lab can't do

- Weeks can't pass in a scenario with several processes, a gateway, or a slow database, because the fake clock works in one process.
- A fault that no scenario triggers, or a wrong answer that no check looks for, goes unnoticed.
- Many runs without a failure make a race unlikely, and don't prove that it is gone.
- The replicas, the database, and the clients share the processors and the memory of one machine, so the lab can't show how far a deployment scales.

## CI

- **Pull requests:** the "other" group of the integration job runs every package of `tests/` that it finds, so it runs the lab with its defaults: SQLite, no Redis, `net/http`, and one replica as a process. The scenarios with the fake clock run there too. A scenario that needs a Redis or a second replica gets it there as well. The package has to stay under a minute there.
- **Every night, and by hand:** a new workflow runs each database as a job of its own, with Redis and two replicas in containers. Two more jobs run on SQLite. One goes through the other four routers, and one has the race detector, which no other workflow uses. One job per gateway runs on PostgreSQL. The other databases run without a gateway, because a gateway doesn't see the database. A failed job uploads the artifact folder.

The nightly run doesn't block a merge. SQL Server 2025 and MongoDB 8 don't run on GitHub's runners (M31), so they stay out there too.

On a developer's machine, one run needs one database container at a time. `testutils.StartMSSQL` limits SQL Server's memory to 1 GB (`MSSQL_MEMORY_LIMIT_MB`), for the lab and for every other test.

## Try things by hand

`-keep` starts the lab and leaves it running:

```sh
go test ./lab -run Keep -keep -db bun/sqlserver -replicas 2 -timeout 0 -v
```

It prints the address of each replica, and commands that show the fake mail receiver's inbox, print the log of a replica, and set and end faults. It stops with Ctrl+C.

## What changes in the performance plan

The performance plan proposes a load target, `tests/perf/server`, with its own Compose file. The lab's replica already has every plugin, any database, Redis, and several copies, so the performance plan uses it:

- The load target is the lab, started with `-keep`. It gains a `net/http/pprof` listener and the OpenTelemetry exporter, both off by default.
- The slow database of its scenario 7 is the lab's proxy instead of Toxiproxy.
- k6, the rates, the recorded environment, and the baselines stay with the performance plan.
- `tests/perf` keeps the benchmarks and budgets. They call Behemoth in the process, and the lab doesn't.

## Decisions

### Run scenarios with `go test`

Selecting, repeating, the race detector, and the editor's support come with `go test`, and the `tests` module has the containers.

A separate program would let someone without the repository run the scenarios. Nobody needs that yet. The lab keeps its code outside the `_test.go` files, so that a program can use it later. A separate repository was rejected: a change to Behemoth and the scenario that checks it belong in one pull request.

### Inject network faults with a proxy of its own

[Toxiproxy](https://github.com/Shopify/toxiproxy) does what the lab's proxy does. It would be one more container or dependency, with its own API, and the driver faults would still need the wrapper. `tests/service` has a proxy of about 100 lines that needs a delay and a cut added.

### Put the services behind names that don't exist

Behemoth's settings in the lab name `https://auth.lab.test` and the like. The clients and the replicas have an `http.RoundTripper` that sends each request to the address where the lab runs its receiver. Behemoth's checks of URLs and its `Secure` cookies then work as they do behind a gateway that ends TLS. The settings also stay the same when a replica moves into a container, where a loopback address would lead to the container itself.

### Build a program for the lab, and don't use `behemothd`

`behemothd` opens PostgreSQL and MySQL only, and serves `net/http` only. It can't run Bun on SQL Server or Gin. The lab's program takes any combination. `tests/service` keeps testing `behemothd`, and `-target` can send scenarios to its image.

### Run a replica as a process or in a container

With containers only, every run would need Docker, SQLite and pull requests included. With processes only, no scenario would meet a memory limit. Both run the same program, so having both costs a small amount of code.

### Test long times with Go's fake clock

A clock in `engine.BootConfig` was rejected, because it would change the public API for the tests alone. A changed clock in the container doesn't work: containers share the clock of their host, and the tools that change it for one program replace a function of the C library, which Go doesn't call to read the time.

### One set of databases for the store contract and the lab

Both use `testutils.Databases`. A second list would drift from the first.

## Implementation steps

The work is done in this order. Each step ends with its tests and its docs, and leaves the code working.

| Step | Content | Status |
| --- | --- | --- |
| 1 | The combinations of adapter and database move from `contractBackends` to `testutils.Databases`, each split into starting the server and opening it by its connection string, so that another process can open it. `CreateTables` creates the tables on every database, and `MigrateApp`, its form for SQLite, takes a `testing.TB`. The store contract uses them. | Done |
| 2 | `tests/lab`: the replica program as a process, the flags, the fake mail, SMS, webhooks, and OAuth services without faults, `lab.Client` with every flow, the invariants that need no fault, and scenario 1. | Done |
| 3 | `lab.Bubble`, and scenarios 2 and 3. | Done |
| 4 | The proxy, moved from `tests/service`, with a delay and a cut. The driver wrapper. Scenarios 4 to 7. | Done |
| 5 | Several replicas and `l.Load`. Scenarios 8 to 11, and scenario 4 under load. | Done |
| 6 | Replicas in containers, the nightly workflow, the artifact folder, and `-keep`. Scenario 12. | Done |
| 7a | The faults of the fake services. Scenarios 13, 14, and 24. | Done |
| 7b | `-gateway`, with nginx, Traefik, and HAProxy. Scenario 15. | Done |
| 7c | Scenario 16, and a nightly job for each gateway on PostgreSQL. | Done |
| 8a | Killing, freezing, and restarting replicas. Scenarios 19 to 21. | Done |
| 8b | The fake secret manager, rotations, and files that change. Scenarios 17 and 18. | Done |
| 8c | Migrations that are killed or run twice at once. Scenarios 22 and 23. | Done |
| 9 | `-target`, run in CI against the `kind` example. | Done |

- Step 1 changes tests only, and the store contract is its check.
- Step 2 runs every plugin on the 12 combinations that `tests/plugins` leaves out. On 2026-12-24, scenario 1 passed on all 13 without Redis (81 seconds) and with it (86 seconds), on the oldest supported releases. It found no bug. The webhooks plugin was added to the lab later that day. On SQLite, 13 of 20 runs then failed with "database is locked", which is M12. The lab now opens SQLite with `_txlock=immediate`, as `docs/api/username.md` asks, and scenario 1 passes on all 13 again.
- Step 3 comes early because it needs no Docker and runs in every pull request. Six weeks take 0.1 seconds on SQLite. On 2026-12-24, both scenarios passed on the 12 combinations without MongoDB. Every default lifetime that the API docs name held to the second, and no bug came up. To check the scenarios themselves, 13 lifetimes and expiry checks in Behemoth were broken one at a time, and each one made a scenario fail.
- Step 4 relies on the fix of the ended reads (37143e1). Without it, scenario 6 fails.
- Step 5 reproduced M33, M34, and L57, which had only been read from the code, and found M67, M68, and M69 (2026-12-25). To check the scenarios themselves, five things in Behemoth were broken one at a time, such as the fix of M35, and each one made a scenario fail. With a trial fix of M33, and with a delay in `forgetTokens` that avoids one case of M34, the known issues didn't occur.
- Step 6: scenario 12 sends 100 sign-ins a second to a replica with 280 MiB, which may run one hash at a time. Behemoth's default bound held in every run (2026-12-25). The replicas used up to 254 MiB, and with a limit of 512 MiB, where three hashes run at once, up to 474 MiB. With the bound removed, or set to four hashes, the replica ran out of memory in every run.
- The load target of the performance plan can follow step 6.
- Step 7a found M72 (2026-12-25). To check the scenarios themselves, eight things in Behemoth were broken one at a time, such as the ID of an event that is sent again, and each one made a scenario fail. With a trial fix of M72, the known issue didn't occur.
- Step 7b found no bug (2026-12-26). To check the scenarios themselves, four things in Behemoth were broken one at a time, and each one made a scenario fail. With one of them, Behemoth read only the first line of `X-Forwarded-For`. Scenario 15 then fails behind HAProxy and without a gateway, and passes behind the other two.
- Step 7c found no bug in Behemoth (2026-12-26). Scenario 16 is two tests: a replica that dies before it answers, and a request that reaches two replicas at the same time. To check them, seven things that make a link, a code, or an email address unique were broken one at a time. Six made a test fail, some of them only on PostgreSQL, because SQLite runs one transaction after the other. The seventh was the refusal of a mailed code that another request has just used. Each attempt first updates the code's count of attempts, which keeps two requests apart, so the lab doesn't catch it. `TestCodeUsedDuringAConsumeIsRefused` in `tests/store` does.
- Step 7c first had two mistakes in the lab, which showed only with replicas in containers behind Traefik. The recovery check asked the replica that was gone, and Traefik waited 30 seconds for its address. The port of a process that was killed refuses a connection at once, and that hid both. Run a scenario that kills a replica with `-in container` too.
- Step 8a found no bug in Behemoth (2026-12-26). To check the scenarios, six things in Behemoth were broken one at a time, and each one made a scenario fail in every run. In scenario 19, a sign-out was answered before it was stored, and an event was removed before it was sent. In scenario 21, a stop dropped the queued mail, didn't wait for the mail being sent, or kept its claims on events. In scenario 20, the session cache took an older copy of a session. That one shows only on a database server, because SQLite's delay comes before a read.
- Four of the six went unnoticed at first, or in most runs. The lab's receivers answer within 2 ms, so a replica that stopped or died had no mail and no event in progress. The receivers in scenarios 19 and 21 are slow for that reason.
- Step 8b found no bug in Behemoth (2026-12-26). Eleven bugs were put into Behemoth one at a time, such as a key manager that drops the old versions, a key set that publishes only the current key, a watch that ends at the first failed load, and a reseal that skips the two-factor plugin. With both sources, a scenario failed for each.
- Scenario 17 is three tests: a rotation, a replica that lacks the current version, and a version that is retired.
- Scenario 19 is two tests. The one with events takes more than a minute, because a claim on an event lasts that long. It is skipped with the default flags.
- Step 8c found M73 (2026-12-26): on MySQL and SQL Server, requests can fail while a migration changes the tables they use. A sign-up lost a deadlock with the migration in 3 of 39 runs on MySQL. On SQL Server it took a load of 80 visits a second, and thousands of requests were then refused.
- It also reproduced M54: on MySQL, the migration after a killed one fails, in the first migration and in an update. On the other three databases, migrations were killed before every third statement (every tenth on SQLite), and the next one always began where the first had. The replicas of the older release worked after each kill, on MySQL too.
- Eight bugs were put into Behemoth to check scenarios 22 and 23, and six made a scenario fail. The other two removed the migration lock of PostgreSQL and of SQL Server. There, the changes of one migration already make another wait, which then plans again. `tests/storage/migrations` checks the lock itself.
- Scenario 23 is two tests: three migrations that start together, and one that starts while another is halfway. Only the second one notices a run that refuses a half-migrated database without waiting, and only on MySQL.
- Step 9 found no bug in Behemoth (2026-12-26). Every scenario ran against the Compose example, and passed or was skipped with a reason. CI runs four of them against the `kind` example: `TestFlows`, `TestForgedAddress`, `TestOriginBehindAGateway`, and `TestVisitors`.

## Related entries

These entries in `docs/ongoing.md` affect the plan:

- H5, L57, M33, M34, M35, M45, and M54 each have a scenario in [The first scenarios](#the-first-scenarios).
- M33 is fixed (2026-12-25). Its scenario, `TestUnlinksAtOnce`, runs as a normal part.
- M67 came up in `TestRedisOutage` and is fixed (2026-12-25), so its part is a normal check. M69 came up in `TestCutConnections`, and M72 in `TestProviderOutage`. Both run there as known issues.
- M31, "MongoDB 8 and SQL Server 2025 run nowhere": the nightly run has the same limit.
- L103, "CI turns Ryuk off until testcontainers handles one that is being removed": the nightly workflow needs the same variable.
