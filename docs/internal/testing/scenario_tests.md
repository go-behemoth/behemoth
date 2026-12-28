# Scenario tests

A scenario in `tests/lab` is written once and runs on any combination of storage adapter, database, router, and Redis. The lab starts the database and one or more replicas. A replica is a program with Behemoth and every plugin, behind the chosen router. It runs as a process, or in a container with a memory limit. The lab also runs fakes of the services around Behemoth: a receiver of mail and text messages, a receiver of webhooks, two OAuth providers, and a secret manager. [`../plans/scenario_tests.md`](../plans/scenario_tests.md) has the design.

## Run a scenario

```sh
cd tests
go test -short ./lab                                               # SQLite and net/http: needs no Docker
go test ./lab                                                      # also starts a Redis or a container for the tests that need one
go test ./lab -run Flows -db bun/sqlserver -router gin -kv redis -replicas 2
go test ./lab -db sql/postgres -kv redis -replicas 2 -in container # as the nightly run does
go test ./lab -run Flows -db all -timeout 30m                      # one database after the other
```

| Flag | Variable | Values | Default |
| --- | --- | --- | --- |
| `-db` | `BEHEMOTH_LAB_DB` | the names of `testutils.Databases` | `sql/sqlite` |
| `-router` | `BEHEMOTH_LAB_ROUTER` | `nethttp`, `chi`, `gin`, `echo`, `fiber` | `nethttp` |
| `-kv` | `BEHEMOTH_LAB_KV` | `none`, `redis` | `none` |
| `-replicas` | `BEHEMOTH_LAB_REPLICAS` | a number | `1` |
| `-in` | `BEHEMOTH_LAB_IN` | `process`, `container` | `process` |
| `-gateway` | `BEHEMOTH_LAB_GATEWAY` | `none`, `nginx`, `traefik`, `haproxy` | `none` |
| `-secrets` | `BEHEMOTH_LAB_SECRETS` | `manager`, `files`: see [Rotate the master secret](#rotate-the-master-secret) | `manager` |
| `-seed` | | a number, which sets the order of random choices such as `users.Any()` | a new one in each run |
| `-keep` | | see [Try things by hand](#try-things-by-hand) | off |
| `-target`, `-target-base-url`, `-target-is-a-test-system` | | see [Run against a deployment](#run-against-a-deployment) | none |

`-db`, `-router`, `-kv`, `-in`, `-gateway`, and `-secrets` take one value, several with commas between them, or `all`. Give the package before the flags. In a run of several packages, use the variables, because the other packages don't know the flags.

## Write a scenario

```go
func TestPasswordReset(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		c, u := l.SignedIn()
		c.RequestPasswordReset(u).MustBeDone()
		c.ResetPassword(u, c.Mail(u, lab.MailPasswordReset), lab.NewPassword()).MustBeDone()
		c.Session().MustBeRefused("session_revoked")
	})
}
```

- A `Client` acts as a browser, with cookies and an address of its own. It has a method for each route, in `flows.go`.
- Each method returns an `Answer`, which is done, refused, or unknown. `MustBeDone` and `MustBeRefused` end the test when it is another one.
- `l.Part` runs a part of a scenario as a subtest on the same system. The other parts go on when one fails.
- An operation without a route, such as the deletion of a user, is a method of the lab in `operations.go`.
- A test that spends seconds waiting, or in a `Bubble`, calls `lab.MostlyWaits(t)` first. On SQLite, it then runs next to the others that do.
- A test that takes a minute or more calls `lab.TakesMinutes(t)` first. It is skipped unless the flags name a database with a server, or replicas in containers.

The rate limits have their defaults, so a scenario that repeats one action for one user can run into them.

## Make a storage fail

```go
func TestSignOutDuringAnOutage(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		c, _ := l.SignedIn()
		l.Database().Refuse()
		c.SignOut().MustFail()
		l.Restore()
		c.SignOut().MustBeDone()
	})
}
```

| Method of `l.Database()` | What happens | Where it works |
| --- | --- | --- |
| `Delay(d)` | each reply waits for `d` | everywhere |
| `Hang()` | the database stops answering, and goes on after `Restore` | everywhere |
| `Refuse()` | connections close, and new ones are refused | everywhere |
| `Cut(n)` | one connection ends after `n` more bytes of replies | every database but SQLite |
| `Break(table, after)` | a query that names the table fails after it returned `after` rows | every SQL database |
| `LoseCommit(after)` | after `after` commits that work, the database carries out the next one, and Behemoth gets an error | every SQL database |
| `FailCommit(after)` | as `LoseCommit`, but the database rolls back | every SQL database |

- `l.Redis()` has `Delay`, `Hang`, and `Refuse`. A scenario that uses it passes `lab.NeedsRedis` as the last argument of `lab.Run`, and then runs with Redis whatever `-kv` says.
- `l.Redis().Flush()` removes everything that Redis holds, as a restart without a copy on disk does. It is no fault, so every request still has to work.
- A method replaces the fault that the same storage had before. `l.Restore` ends all of them, and waits until each replica is ready and signs a user up. The test fails when that takes more than 10 seconds.
- A scenario is skipped on a database that doesn't support the fault it asks for.
- `MustFail` expects a `500` or a `503`. During an outage, a `4xx` would tell users that they made a mistake.
- `requests` in `faults_test.go` prepares one request of each kind. Add a new flow there, and every outage covers it.

A request that fails during a fault may still have taken effect, and the lab accepts either result. After a failed sign-up, the user may exist or not. After a failed password change, the old or the new password may work, but not both.

A part that fails because of an entry in `docs/ongoing.md` runs with `l.KnownIssue("M45", name, part)`. Its failure becomes a skip that names the entry. When you fix the entry, change the call to `l.Part(name, part)`. If the entry also lets a user's sessions work after they ended, `l.KnownSessions(entry, u)` leaves them out of the checks at the end. For an entry that only one database has, `knownOn` in `faults_test.go` runs a normal part on the others.

## Make an outside service fail

```go
func TestSignUpWithoutMail(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		l.MailReceiver().Refuse()
		c, u := l.SignedIn()
		l.MailReceiver().Await(1)
		l.Restore()
		c.SendVerification(u).MustBeDone()
		c.VerifyEmail(c.Mail(u, lab.MailVerification)).MustBeDone()
	})
}
```

The services are `l.MailReceiver()`, `l.SMSReceiver()`, `l.CalloutReceiver()`, `l.EventReceiver()`, and `l.Provider(id)` for the OAuth provider `lab.Acme` or `lab.Globex`. `l.Provider(lab.Acme).At("/token")` is one path of a provider.

| Method | What the service does with each request |
| --- | --- |
| `Delay(d)` | answers it `d` later |
| `Hang()` | answers it after `Restore`, if the caller still waits |
| `Refuse()` | ends the connection |
| `Fail(status)` | answers with the status |
| `LoseAnswers()` | does what it asks, then ends the connection |

- A method replaces the fault that the same service had before, and `l.Restore` ends all of them.
- `Await(n)` waits until n requests have met the fault. Call it before `Restore` when Behemoth sends in the background, as it does with most messages and with events. Otherwise the message may arrive after the fault.
- `Restore` fails the test when no request met a fault.
- `Slow(d)` makes a service answer `d` later for the rest of the run, and is no fault. Use it when a scenario needs mail or events in progress at a certain moment.
- `l.Events(point, u, n)` waits until n events about a user have arrived. An event that was sent twice counts twice, and both have the same `ID`.
- `undisturbed` in `services_test.go` runs a request of each kind, and expects each to be done within 3 seconds. Use it to show that nothing waits for the service that fails.

`services_test.go` has the scenarios of this kind.

## Use several replicas

```go
func TestSignOutOnAnotherReplica(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		c, _ := l.SignedIn()
		thief := c.Copy()
		c.On(1).SignOut().MustBeDone()
		thief.On(2).Session().MustBeRefused("session_revoked")
	}, lab.NeedsReplicas(2), lab.NeedsRedis)
}
```

The replicas share the database and Redis, and take turns with the requests. To choose the replica, where the first one is 1, use these:

- `c.On(n)` sends the client's requests to replica n.
- `l.On(n)` returns a lab whose new clients and operations use replica n, as in `l.On(2).DeleteUser(u)`.

The last arguments of `lab.Run` are what the scenario needs. They win over the flags:

- `lab.NeedsReplicas(n)`: at least n replicas.
- `lab.NeedsRedis`: a Redis.
- `lab.SessionsLast(d)`: sessions that end `d` after their sign-in. Use 10 seconds or more, so that a slow sign-in doesn't use up the session.
- `lab.MaxConnections(n)`: at most n connections from each replica to a SQL database, where the default is 20.
- `lab.CallsLast(d)`: a call to an OAuth provider ends after `d`, where the default is 10 seconds.
- `lab.NeedsMemoryLimit(n)`: replicas in containers with n MiB of memory each, and every processor of the machine.
- `lab.StartsEmpty`: a database without tables, and no replica at first, as in [Migrate the database](#migrate-the-database).
- `lab.RotatesSecrets`: master secrets that the scenario can change, as in [Rotate the master secret](#rotate-the-master-secret).
- `lab.WithoutEvents`: the webhooks plugin sends no events, and the checks at the end expect none.
- `lab.DefaultHashCost`: password hashing at its default cost, where the lab otherwise uses the lowest. The lab then accepts `503` with `server_busy`, which Behemoth answers when too many hashes wait.

`replicas_test.go` has the scenarios of this kind. To make two requests meet, start them at the same time and slow the database down with `l.Database().Delay`.

## Put the system under load

```go
users := l.SignUpMany(20)
load := l.Load(50, 6*time.Second, func(c *lab.Client) { c.SignIn(users.Any()) })
time.Sleep(2 * time.Second)
l.Database().Delay(40 * time.Millisecond)
time.Sleep(2 * time.Second)
l.Restore()
load.Wait()
```

- `l.Load` starts the function 50 times a second for 6 seconds, each time with a new client. It returns at once, so the scenario can break something meanwhile.
- A visit starts on time whether or not the earlier ones have ended.
- `load.Wait` waits for the last visit. It logs how many answers of each kind arrived, and the slowest ones. A slow answer doesn't fail the test.
- `load.End` starts no more visits, and then does what `Wait` does. Use it when the load has to last as long as the rest of the scenario, with a minute as the limit of `l.Load`.
- `load.Answers(200)` returns how many answers had a status.

## Run replicas in containers

With `-in container`, each replica runs in a container of its own. Its program and settings are the same as in a process. The container adds what a deployment has:

- a memory limit of 512 MiB and one processor, or 2 GiB and two processors with the race detector
- a memory limit for Go of 90% of the container's, as `behemothd` sets it
- a read-only file system, a user without privileges, and no capabilities
- a network that reaches only the lab and the other replicas

The lab builds no image. It mounts the running test binary into `gcr.io/distroless/base-debian13`, which has the C library that the SQLite driver needs. If your machine builds with a newer C library, a replica can stop at its start with an error such as `version 'GLIBC_2.43' not found`. Name an image with a newer one in `BEHEMOTH_TEST_REPLICA_IMAGE`.

Containers need Docker Engine on the same Linux machine. The proxies and the fake services listen on the machine's address in the containers' network, and with Docker Desktop that address is inside its virtual machine. A firewall that keeps containers from the host's ports stops the replicas from starting.

When a replica runs out of memory, the test's reports it saying: `replica 1 ended with exit status 137, because it used more memory than its limit of 280 MiB`. On a busy machine, Docker can lose the reporting event. If the exis status is 137, and the lab didn't kill the replica, the message then defaults to `probably because`. 

## Put a gateway in front

With `-gateway`, every request of a client goes through nginx, Traefik, or HAProxy, which spreads them over the replicas:

```sh
go test ./lab -gateway haproxy -replicas 2
go test ./lab -run ForgedAddress -gateway all
```

- The gateway runs in a container and needs Docker Engine on the same Linux machine, as replicas in containers do. `BEHEMOTH_TEST_NGINX_IMAGE`, `BEHEMOTH_TEST_TRAEFIK_IMAGE`, and `BEHEMOTH_TEST_HAPROXY_IMAGE` name other images.
- Each client connects from its own address, which the gateway writes into `X-Forwarded-For`. Without a gateway, the lab writes the header.
- `c.On(n)` uses a port of the gateway that leads to replica n only.
- `c.Header(name, values...)` makes a client send a header of its own, such as a forged `X-Forwarded-For`, with one line per value.
- The gateway spreads the requests in its own way, so two requests of a client can reach the same replica. A scenario that needs a certain one calls `On`.

`gateways_test.go` has the scenarios of this kind. `TestGatewaysPassTheClientOn` checks how each gateway writes the header and what it does when a replica dies, so that a new release that changes this is noticed.

## Kill, freeze, or restart a replica

```go
func TestSignInsWhileAReplicaIsGone(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		users := l.SignUpMany(20)
		load := l.Load(20, time.Minute, func(c *lab.Client) { c.SignIn(users.Any()) })
		l.Kill(1)
		time.Sleep(time.Second)
		l.Restart(1)
		l.Restore()
		load.End()
	}, lab.NeedsReplicas(2), lab.WithoutEvents)
}
```

| Method | What happens to replica n |
| --- | --- |
| `l.Kill(n)` | it ends at once, with the requests it has, and stays away until `Restart` |
| `l.Freeze(n)` | it stops where it is, and goes on after `Restore` |
| `l.Restart(n)` | it gets no new requests, finishes the ones it has, stops, and starts again. After `Kill`, it starts again |

- `Kill` and `Freeze` are faults, so requests may fail until `Restore`. `Restart` isn't one: a request that fails during it fails the test, also behind a gateway.
- While a replica is away, the others take the requests.
- The webhooks plugin claims an event for a minute before it sends it. When a replica dies with a claim, another one sends the event after that minute. A scenario that doesn't test this passes `lab.WithoutEvents`, and one that does calls `lab.TakesMinutes`.
- Cause a fault of the database before `Freeze`, because a frozen replica can't be told about it.

`restarts_test.go` has the scenarios of this kind. Run one with `-in container` too. The address of a killed container gives no answer, so a gateway waits for its connection limit. The port of a killed process refuses a connection at once.

## Rotate the master secret

```go
func TestSessionAfterARotation(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		c, u := l.SignedIn()
		secrets := l.Secrets()
		version := secrets.Add()
		secrets.Await()
		secrets.Use(version)
		secrets.Await()
		c.MustBe(u)
	}, lab.NeedsReplicas(2), lab.RotatesSecrets)
}
```

With `lab.RotatesSecrets`, each replica reads the master secrets when it starts and ten times a second. `-secrets` names the source: a fake secret manager over HTTP, or files that change as Kubernetes changes a mounted Secret. In any other scenario, the master secret never changes, and `-secrets` does nothing.

| Method of `l.Secrets()` | What it does |
| --- | --- |
| `Add()` | adds a version, and returns its number. The current version stays |
| `Use(version)` | makes a version the current one |
| `Remove(version)` | removes a version, and returns a function that puts it back. A replica keeps the version until it restarts |
| `HoldBack(n)` | keeps later changes from replica n |
| `CatchUp()` | gives every replica the newest state. `l.Restore()` does this too |
| `Await()` | waits until each replica holds what it was given |

- A rotation is no fault, so every request has to work. The exception is `Use` with a version that `HoldBack` has kept from a replica. That replica answers `401` or `500` to what the others made, until `Restore`.
- `l.RetireVersion(version)` runs `Reseal`, and then `RetireVersion` without `Drop`.
- `l.SecretManager()` is the fake secret manager, with the methods of the other outside services. A scenario that uses it passes `lab.NeedsSecretManager`, and then ignores `-secrets`. `l.SecretManager().At("/2")` limits a fault to the requests of replica 2.
- `l.RestartFails(n)` restarts replica n, expects that it can't start, and returns the reason.

`secrets_test.go` has the scenarios of this kind.

## Migrate the database

```go
func TestUserAfterAnUpdate(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		l.Migrate()
		l.Restart(1)
		c, u := l.SignedIn()
		l.Update()
		l.Migrate()
		l.Restart(1)
		c.MustBe(u)
	}, lab.StartsEmpty)
}
```

With `lab.StartsEmpty`, a scenario begins before the first deployment. The database has no tables, and no replica runs until `l.Restart(n)` starts replica n.

| Method | What it does |
| --- | --- |
| `l.Migrate()` | runs a migration to its end |
| `l.StartMigration()` | starts a migration. `Wait` returns whether it changed the database |
| `l.PauseMigration(n, d)` | starts a migration that stops for `d` before its statement n, and returns once it has stopped |
| `l.KillMigration(n)` | starts a migration, and kills it before its statement n. Returns false when the migration has fewer statements, and so came to its end |
| `l.Update()` | makes the migrations and replicas that start from then on those of the current release |

- A migration does what `behemothd migrate -confirm` does, in a process or a container of its own.
- Before `l.Update()`, the migrations and replicas are those of an older release. It lacks the plugins `username`, `phonenumber`, `twofactor`, and `oauth`.
- None of these methods is a fault, so every request to a replica has to work, also after a killed migration. The exception is M73: on MySQL and SQL Server, a request can lose a deadlock with a migration. The lab accepts that answer while a migration runs, and checks the reason in the log.
- On MySQL, the migration after a killed one fails, which is M54.
- The scenario runs without a gateway, whatever `-gateway` says. On MongoDB, which has no migration driver, it is skipped.

`migrations_test.go` has the scenarios of this kind.

## Send a request twice

```go
func TestSignUpAtADyingReplica(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		l = l.Failover()
		c, u := l.Client(), l.NewUser()
		var a *lab.Answer
		l.KillUnanswered(func() { a = c.SignUp(u) })
		l.Restore()
		if a.Unknown() { // Traefik answers 502
			a = c.SignUp(u)
		}
		a.MustBeRefused("email_taken")
		c.SignIn(u).MustBeDone()
	}, lab.NeedsReplicas(2))
}
```

- The clients of `l.Failover()` use replica 1 while it runs, and another one afterwards.
- `l.KillUnanswered` runs its functions at the same time, and each one sends a request. Replica 1 handles all of them, and is killed before it answers any.
- nginx, HAProxy, and the lab without a gateway then send the request to the other replica. Traefik answers `502`, which is an unknown answer.
- A refusal of a request that may have reached two replicas doesn't say that nothing changed. The checks at the end accept both results, so the scenario itself checks that the change is there.
- The replica stays away until `l.Restart(1)`.
- `c.Twin()` returns a client that sends what `c` would. With `On`, two replicas get one request at the same time.

`twice_test.go` has the scenarios of this kind. When you add something that works once, add a request for it to `repeats` there. Run it on a database server, because SQLite runs one transaction after the other and shows no race.

## Let days pass

`lab.Bubble` runs a scenario on Go's fake clock (`testing/synctest`). `l.Pass` lets hours or weeks go by at once:

```go
func TestStaySignedIn(t *testing.T) {
	lab.Bubble(t, func(l *lab.Lab) {
		c, u := l.SignedIn()
		for range 42 {
			l.Pass(24 * time.Hour)
			c.MustBe(u)
		}
	})
}
```

The clock covers one process, so one replica runs in the test's process, whatever `-replicas` and `-in` say. It gets its requests without a network. The rest differs from `lab.Run` in these ways:

- It skips MongoDB, whose driver always waits on the network. The fake clock then never moves.
- There is no Redis, whatever `-kv` says, because Redis has a clock of its own. There is no gateway either.
- The webhooks plugin sends no events, unless you pass `lab.SendsEvents` as the last argument. It looks for them in the database every 5 seconds, which is 700,000 times in six weeks.
- There is no `l.Part`. Go doesn't allow subtests on the fake clock.
- The storages can't fail. The outside services can, for days at a time.
- The clock doesn't move while a goroutine waits for a lock. Send one request at a time to an OAuth provider that hangs.
- There is no `l.Load`.

`time_test.go` has the scenarios of this kind. `TestLifetimes` uses everything that expires a second before its end and a second after. When you add something that expires, add a case for it there.

A browser drops an expired cookie by itself. `c.Copy()` returns a client that keeps the token, which shows what Behemoth does with it.

## What the lab checks after each scenario

The lab compares the system with what the clients were told:

- A user with a second factor never got a full session from one factor.
- A session that ended or expired is refused on every replica and gives no JWT. Every other one still works.
- A link that was used doesn't work again.
- No email address has two users.
- Each user can sign in with their newest password, and with no earlier one. A deleted user can't sign in.
- No request ended without a clear answer, and no replica logged an error, except while something was broken.
- The receiver of webhooks got an event for each user who was created or deleted. It got one twice only after a fault, and with the same ID. After a fault, this can take a minute longer, because a sender's claim on an event lasts that long.
- The fake services refused no request. They check signatures, client secrets, and PKCE verifiers.
- Each replica stopped with exit code 0, and wrote no panic and no race report.
- No password, token, or code appears in a log, at the debug level, or in what the receiver of webhooks got. The gateway's log has the path of each request, and is checked too.
- Behemoth knew the address of each client that signed up.
- The session cookie was always `Secure` and `HttpOnly`.

`checks_internal_test.go` breaks each rule in turn, and expects the check to notice.

## When a scenario fails

The output ends with the command that runs the scenario again, with the same components and the same random choices. A race may still need several runs: raise `-count`.

The command includes `-artifacts`, which makes `go test` keep the files of a test under `_artifacts`. With this flag, the lab writes the following files for each run that failed, and the output names their folder:

- `timeline.txt`: every request with its client, its replica, its answer, and how long it took, between the faults, the starts and ends of the replicas, and the failures
- `replica-1.log` and so on: the whole log of each replica
- `nginx.log` or that of another gateway

## Run against a deployment

With `-target`, the lab starts nothing. It sends the scenarios to a system that runs already, such as a staging system, or `behemothd` in its own image:

```sh
go test ./lab -v -run 'Flows|Visitors|ForgedAddress|OriginBehindAGateway' \
  -target https://auth.staging.example.com -target-is-a-test-system
```

- The lab signs users up there and sends load, and it leaves the users behind. Nothing tells it a test system from production, so it refuses to start without `-target-is-a-test-system`.
- `-target-base-url` is the `base_url` of the deployment, when the lab reaches it at another address, such as a forwarded port. The requests then go to `-target`, with the host and the origin of `-target-base-url`.
- The base path is `/api/auth`, unless the URL has a path.
- The deployment has to trust the address that the lab's requests come from (`router.trusted_proxies`). The lab names an address for each client in `X-Forwarded-For`, as a gateway does. A deployment that doesn't trust the lab counts all of them as one client, and its rate limits then refuse most requests.
- Each request opens a connection of its own, so that a load balancer spreads them over the replicas.

A scenario that needs more than HTTP requests is skipped, or only the part of it that does. The log has the reason:

- Faults, kills, and restarts need a system of the lab's own. The same goes for messages, webhooks, OAuth providers, and operations without a route.
- A flow is skipped when the deployment answers `404` or `405` without a code of Behemoth's, because a plugin or one of its options is off.

The checks at the end cover the sessions and the passwords. There are no events and no logs to check.

`TestVisitors` in `target_test.go` is a load that needs nothing but HTTP. CI runs it with three other scenarios against the Kubernetes example, in `scripts/kubernetes_example.sh`.

## Try things by hand

`TestKeep` starts a system and leaves it running until Ctrl+C:

```sh
go test ./lab -run Keep -keep -db bun/sqlserver -replicas 2 -timeout 0 -v
```

It prints the address of each replica and the connection string of the database. It also prints `curl` commands that do the following:

- sign a user up
- read the messages that Behemoth sent, and the log of a replica
- cause each fault, and end it
- rotate the master secret

The lab doesn't know what you did, so it runs no checks at the end.

## Add a component

A database is an entry in `testutils.Databases`. A router is one in `routers()` of `tests/lab/routers.go`, and a gateway is one in `gateways()` of `gateway.go`. A new plugin goes into `newPlugins` in `system.go`, its routes into `flows.go`, and a part for it into `TestFlows`.

[`../extending/overview.md`](../extending/overview.md) has the steps for the rest of the repository.
