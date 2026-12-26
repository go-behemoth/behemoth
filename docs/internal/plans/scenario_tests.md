# Scenario tests

This document describes the design of `tests/lab`, a package for testing Behemoth as a running system. A scenario is a Go test that starts Behemoth with chosen components, sends it traffic, makes something fail, and checks what callers saw. The components are chosen when the test runs, so one scenario covers every database, router, gateway, and number of replicas. [`scenario_lab.md`](scenario_lab.md) describes how the lab does this.

**Status:** built, as of 2026-12-26. [Implementation steps](#implementation-steps) lists the steps and what they found. The results of experiments outside the repository are in [Cutting a reply](scenario_lab.md#cutting-a-reply), [Where a replica runs](scenario_lab.md#where-a-replica-runs), and [A fake clock](scenario_lab.md#a-fake-clock).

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
- It reaches Behemoth through HTTP, with `lab.Client`. An operation without a route, such as `Instance.RetireVersion` or the OAuth plugin's `AccessToken`, goes through a method of the lab (see [Where a replica runs](scenario_lab.md#where-a-replica-runs)).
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

## Invariants

`lab.Client` records each request and its answer. An answer has one of three outcomes:

- Done: the server said that it succeeded.
- Refused: the server said that it did not.
- Unknown: the connection ended, the request timed out, or the answer was a 5xx. The change may be saved or not, and both are right.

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

- Pull requests: the "other" group of the integration job runs every package of `tests/` that it finds, so it runs the lab with its defaults: SQLite, no Redis, `net/http`, and one replica as a process. The scenarios with the fake clock run there too. A scenario that needs a Redis or a second replica gets it there as well. The package has to stay under a minute there.
- Every night, and by hand: a new workflow runs each database as a job of its own, with Redis and two replicas in containers. Two more jobs run on SQLite. One goes through the other four routers, and one has the race detector, which no other workflow uses. One job per gateway runs on PostgreSQL. The other databases run without a gateway, because a gateway doesn't see the database. A failed job uploads the artifact folder.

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
