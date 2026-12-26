# The standalone service

This document explains the `service` module: how a configuration file becomes the input of `engine.Boot`, and why the parts are built as they are. The service is for stacks that can't import a Go library. It is a second composition root over the same packages, as [`../guidelines/service_ready_components.md`](../guidelines/service_ready_components.md) describes.

The code lives in:

- `service/config.go`: `Config`, the configuration file, and `Migration` and `Server`, the two sections that aren't structs of the library
- `service/load.go`: `load`, which reads the file into a `Config`
- `service/overrides.go`: the environment variables that override keys, and `source`, which says where a value came from
- `service/validate.go`: `prepare`, which loads the file, checks it, builds the plugins, and calls `engine.Prepare`
- `service/start.go`: `start`, which opens the database and the key-value storage and boots the service, and `running.close`, which stops the service and closes both
- `service/builtin.go`: `Components`, the parts that a file chooses by name, and `Builtin`, the ones that come with the service
- `service/main.go`: `Main`, the list of commands, and `config validate`
- `service/serve.go`: `serve`, the command that runs the service, and `serveUntil`, which serves and then stops in order
- `service/probes.go`: `/healthz` and `/readyz`, which a container's platform checks
- `service/bodylimit.go`: `limitBodies`, the limit on a request's body in front of the mux
- `service/cors.go`: `cors`, the answers to CORS in front of the limit, and `routeMethods`, the driver that keeps the methods of the routes
- `service/refuse.go`: `refuse`, which writes an error before the mux, for the limit and CORS
- `service/tls.go`: `certificates`, which serves the pair of `server.tls` and reads its files again
- `service/memory.go`: `fitMemory`, which sizes the password hashes and Go's memory limit to the container's memory limit
- `service/otel.go`: `planExport`, which reads the variables of OpenTelemetry, and `startExporting`, which sends the traces and metrics over OTLP
- `service/migrate.go`: `migrate` and `generate`
- `tests/service/`: the program run against PostgreSQL, MySQL, and Redis containers
- `service/cmd/behemothd/`: the program
- `service/Dockerfile`: the image, built from the repository root, with `Dockerfile.dockerignore` next to it
- `examples/custom-service/`: a custom build, the program with a plugin of its own
- [`../../api/service.md`](../../api/service.md): the page for the people who write the file

`[Status]` Built, and experimental: the file's keys can still change. Step 4 of the standalone service in `docs/plans.md` was done on 2026-12-22. The commands are `serve`, `config validate`, `migrate`, `generate`, and `secret generate`, which is the `behemoth` command line's own ([`internal/secretcmd`](../migrations/cli.md)). `service/Dockerfile` builds the image, and `tests/image` runs it on PostgreSQL and MySQL. `examples/service` runs it under Docker Compose, with Redis, and on Kubernetes, and `scripts/kubernetes_example.sh` runs the manifests in kind. `examples/custom-service` builds the program with a plugin of its own, `emaildomains`, and its Dockerfile builds the image from the example's folder. The CI job `test-image` builds that image and checks the example's file with it. Hook handlers in another process come from [the `webhooks` plugin](../plugins/webhooks.md) (step 5), which the service only adds to `Builtin`.

## From the file to a prepared app

```
prepare
  load
    parse             one YAML document with a map at its top
    checkVersion      before any other key
    applyOverrides    BEHEMOTH_CONFIG__* variables, into the map
    config.Decode     the map into a Config, over defaultConfig
  Config.check        each section's own checks
  engine.BuildPlugins
  engine.Prepare
  Config.checkNames   token kinds, rate-limit rules, and services' permissions, against the catalogs of Prepare
```

`prepare` reads no secret and opens no connection. A file can then be checked in CI, where neither exists, and a command that does need them starts from the same result.

The version is checked first, so a file in a newer format gets one error instead of one for each key that this version doesn't know. A variable can't override it, since it describes how the file is written.

## From a prepared app to a running service

```
start
  database.Open             reads the DSN, and connects once
  keyvalue.Open             the same for the key-value storage, when the file has one
  migration.MissingTables   refuses a database that needs a migration
  messaging.NewMailPoster   and NewSMSPoster, for the sections the file has
    CheckSecret             so that a missing secret stops the start
  engine.Boot               reads the master secret and the services' keys
```

`start` takes the HTTP driver and the telemetry from its caller. Without a driver, it only checks: it sets `BootConfig.CheckOnly`, so `Boot` builds and checks the routes, writes nothing, and starts nothing. A step that fails closes what `start` opened before it returns, and a `Boot` that fails stops what it started itself.

`running.close` closes the instance, runs `flush` when `serve` set it, and then closes the key-value storage and the database. A purge that is running, or a rotation of the master secret that is being recorded, uses the database until the instance has stopped. The instance also sends the messages that are still queued. When its context ends first, it closes both all the same and reports what didn't finish. Stopping the HTTP server before it is up to the caller.

`Config.bootConfig` copies the sections into `engine.BootConfig`. `TestBootConfigHasEverySetting` loads a file that sets every key, and fails for a field of `BootConfig` that stays zero.

The tests in the module use an opener without a server behind it, because `start` isn't exported and a published module shouldn't depend on testcontainers. `tests/service` runs `config validate -database` on PostgreSQL and MySQL, over a connection that can't write, and `serve` on both, from a start that a missing table refuses to a stop on `SIGTERM`. `TestReplicasShareRedis` there runs two replicas on one PostgreSQL and one Redis, behind a TCP proxy that the test makes refuse connections or hang.

## Serving and stopping

```
serve
  prepare             the same as config validate
  fitMemory           password_limit.max_concurrent and Go's memory limit, from memory.max
  planExport          the OTEL_* variables, with the problems of prepare
  loadCertificates    server.tls, when the file has it
  net.Listen          server.address
  startExporting      the providers of the traces and the metrics, when the variables ask for them
  probes.register     GET /healthz and GET /readyz on a ServeMux
  start               the routes on the same mux, through the nethttp adapter, whose methods routeMethods keeps
  continueTrace       in front of everything: the caller's trace from traceparent
  cors                in front of the limit: router.trusted_origins
  limitBodies         between cors and the mux: server.max_body_bytes
  certificates.background   reads the files of server.tls again, until serve returns
  serveUntil
    http.Server.Serve   with the timeouts of the server section, or ServeTLS with server.tls
    once ctx ends:
      keep-alives off, /readyz fails, and the server serves for server.shutdown_delay
      Shutdown          no new connection, and the requests in progress finish
      running.close     the instance, which sends the queued messages, then the traces and metrics, then the database
```

`serve` loads the certificate and takes the port before `start`, so that a pair that can't be used or a port in use stops the start before the database is opened or `Boot` records a version of the master secret. `config validate -database` loads the certificate too, as a check of the start.

`certificates` holds the served pair in an atomic pointer, which `tls.Config.GetCertificate` reads at each handshake. Its watch reads both files at `server.tls.interval`, and compares the bytes of each with the served pair's. A renewal can change the certificate alone, since cert-manager reused the private key by default before v1.18. A new pair that can't be used is logged at Warn at each interval while the files hold it, as a failed read of the master secret's directory is, and the served pair stays. The key file is read by `secretsource.File`, which refuses a mode that lets other users read it. The watch runs on `serve`'s context, so it ends when the stop begins, and `serve` waits for it before it returns.

Each read of the files also checks the validity of the served certificate and of the intermediate certificates after it (`warnOfExpiry`), since the files of a certificate that nothing renews don't change. The check logs at Warn when its result changes, and again after a day while it holds. `use` clears the last result, so a new certificate with the same problem gets a line of its own.

`ServeTLS`, with the certificate in `TLSConfig`, turns HTTP/2 on as net/http does by default. Turning keep-alives off makes an HTTP/2 connection send GOAWAY once its streams are done, but one that is idle at that moment stays open until `Shutdown` (Go issue 26303). Its client keeps sending requests on it during `server.shutdown_delay`, which still get answers.

`fitMemory` reads `/proc/self/cgroup` for the process's cgroup v2, then `memory.max` in its directory under `/sys/fs/cgroup` and in each one above it, and keeps the smallest. In a container with a cgroup namespace of its own, the default on cgroup v2, that directory is `/sys/fs/cgroup` itself. Without one, as under `--cgroupns=host` or for a systemd unit, the walk up finds a limit set on a parent, such as a slice's `MemoryMax`. It skips a directory without `memory.max`, such as the root of the hierarchy. `serve` gets the root of the file system from `Main` as an `fs.FS`, so the tests give it the files of a cgroup. When the file leaves `password_limit.max_concurrent` out, `fitMemory` sets it. When no limit was found, it applies the same rule to Go's memory limit, which `serve` reads with `debug.SetMemoryLimit(-1)` and passes in, and uses `GOMAXPROCS` when Go has none. That is the library's own default ([ADR-0019](../decisions/0019-sizing-the-password-hash-bound-to-gos-memory-limit.md)), and setting it in `serve` puts the number in the log line. It calls `debug.SetMemoryLimit` only when the environment that `Main` passes has no `GOMEMLIMIT`. As in the runtime, the first entry of the name counts, and an empty value counts as unset. One log line names the values it set, or the reason it found no limit, before the certificate is loaded.

The probes are on the mux before `start` mounts the routes. The mux panics on a second pattern that matches the same requests, and `nethttp`'s `Mount` returns that panic as an error, so a route at `GET /healthz` or `GET /readyz` fails the start. A plugin's route can be there under `base_path: /`, and the key set's route is at `jwt.jwks_path`, which the file sets. Registered after `Boot`, a probe would make `serve` panic instead.

`/readyz` calls `Instance.Ready` with a deadline of 800 milliseconds, under the one second that Kubernetes gives a probe by default. The answer has no reason, since the error can hold the text of a database error. The log has it, once when the answer turns to 503 and once when it turns back: during an outage, a probe every few seconds would otherwise add a line every few seconds. An atomic flag holds the last answer. Once a stop has begun, `/readyz` answers 503 without a check.

`limitBodies` answers 413 to a request whose `Content-Length` is over `server.max_body_bytes`, before the mux, and doesn't read its body. The answer is in the shape of every error, with `errs.CodeRequestTooLarge`, and carries a request ID as the router's answers do: the request's own when `telemetry.ValidRequestID` accepts it, else a new one, in `router.request_id_header`. The router logs a rejection at Debug, and so does `limitBodies`. Every other body goes through `http.MaxBytesReader`. A body sent in chunks has no `Content-Length`, so the limit only cuts it off: the route's decoder fails there, and the route answers 400 (L89).

`cors` comes before the limit, so that a script on a trusted origin can read a 413. It trusts what `Instance.Auth.Origins` trusts, the validator that `Boot` built from `router.trusted_origins` for the origin check and the redirects, so CORS parses nothing of its own after the start. A preflight lists the methods of the routes that `Boot` mounted, which `routeMethods` collected on their way to the nethttp driver, so a route with a new method needs no change here.

The answers to a trusted origin echo its `Origin` as the browser sent it, since the browser compares the two byte for byte. They allow credentials under the deliveries that read a cookie (`Carrier.WithDefaults().Delivery.ReadsCookie()`), the ones the origin check is installed for. Every answer gets `Vary: Origin`, also the answers to a request without `Origin`: the key set's answer is public for five minutes, and a shared cache could otherwise give one origin's answer to another. A preflight from another origin gets 403 with `untrusted_origin` through `refuse`, as the 413 does, and a line at Debug that quotes the first 256 bytes of its `Origin`.

`Main` cancels the context on `SIGTERM`. `serveUntil` then turns keep-alives off, which closes the idle connections at once and each of the others after its next response. `/readyz` fails, and the listener takes connections for `server.shutdown_delay`. A load balancer that sends a request in that time still gets an answer. The stop then gets a context of its own, with `server.shutdown_timeout` for the rest of its steps, and keeps the values of the first. When the requests in progress outlast it, `Shutdown` gives up, `Server.Close` cuts their connections, and `running.close` runs with a context that has ended: the instance names what didn't finish, and the database is closed all the same. A handler that is still running can then fail on the closed database. The process exits right after, with code 1.

Once its flags are read, `serve` writes every line as JSON to standard output: the problems of the file, `Boot`'s own lines, net/http's errors (a `log.Logger` over the same handler, with the component `net/http`), and the result of the stop. A platform then reads one stream, in one format. The handler's level is an `slog.LevelVar`, at Info until `prepare` returns and at `log.level` after. The problems of the file are at Error, so they show at every level. The key takes the four names of slog's levels in lowercase, and not what `slog.Level.UnmarshalText` takes (`DEBUG`, `warn+2`): four names are easy to list in an error, and the numbers between them mean nothing to an operator. The lines `serving`, `stopping`, and `stopped` are constants, which `tests/service` waits for. `serving` names the address that the listener got, so a test can listen on port 0.

`tests/service` checks the order of the stop from outside the process: it sends `SIGTERM` while a sign-in is still sending its body and a mail is held by the receiver. During the delay, `/readyz` answers 503, and another sign-in gets its answer with `Connection: close`. The first sign-in gets its answer after the delay, and the process exits only after the receiver has answered the mail.

## The migration commands

```
runMigration
  migratecmd.Command.Run    the flags, the questions, and the report
    prepare                 the same as config validate
    database.Open           reads the DSN, and no other secret
    migration.Migrate       or Generate
```

`internal/migratecmd` has the commands, and the `behemoth` command line runs the same ones. [Its page](../migrations/cli.md) explains them. `runMigration` gives it the `-config` flag, the reasons for refusing a command in terms of the file's keys, and `migration.leave`.

- A migration job gets the connection string alone. The job runs outside the service, often with other rights, so it holds no secret that it doesn't use.
- `Main` cancels the command's context on `SIGTERM`, which a container's platform sends. The command then rolls back or reports what it can't undo, and closes the database.
- `tests/service` runs its own test binary as the program, with a small plugin added. The length of that plugin's column is a key of the file, so a test can change the declared tables between two runs.

## Where an error points

Every error starts with the place to correct: the variable that set the value, or the file. `config.Error` carries the path of the key, and `source.find` looks for the variable that set that key or the closest section above it.

A value can also be put together from both. The file gives a secret as `{file: ...}`, a variable adds `env`, and the result has two places. Neither the file nor the variable is wrong alone. The error names the file, and adds the variables that set a part of the value.

Three things need a step in between:

- `engine.BuildPlugins` starts a path with the plugin's name. `pluginProblems` puts `plugins.` in front.
- A `Validate` of the library returns an error without a path. `at` gives it the path of the section. The text still names the Go field, such as `SessionConfig.FreshAge`.
- A configuration error starts with the name of a Go function. `at` removes it.

An override that isn't valid YAML is reported without its value, and without the YAML library's message, which can quote it. Somebody may have put a secret there by mistake.

## Invariants

- Every field of `engine.BootConfig` and `engine.PrepareConfig` has a section, or a reason for having none. `TestEveryLibrarySettingHasAKeyOrAReason` fails for a field that has neither. Without it, a new setting could be missing from the service and nobody would notice.
- A key that has shipped keeps its name. `TestConfigKeys` compares the keys with a saved list.
- `Builtin` has every plugin under `plugins/` that has a `factory.go`. `TestBuiltinHasEveryPluginOfTheRepository` compares the two.
- `config validate -database` changes nothing in the database. `tests/service` runs it over a read-only connection, so a write by any later check fails there.
- The example file and the variables on the API page work. `TestDocumentedFile` reads them from the page.
- The probes answer at their paths, whatever the file mounts. A route at `GET /healthz` or `GET /readyz` fails the start, which `TestServeRefusesARouteAtTheProbesPath` checks.
- A certificate whose files change is served without a restart, and a new pair that can't be used leaves the served one in place. `TestCertificatesReload` and `TestServeTLS` check both.
- A certificate that expires soon or has expired is in the log at least once a day. `TestCertificatesWatchWarnsOfExpiry` runs the watch over 120 days of a fake clock.
- A stop closes the storages last: the server stops taking requests and finishes those in progress, then the instance stops, then the key-value storage and the database close. A step that ran early would fail the requests or lose the queued messages. `TestServeUntilFinishesTheRequestsBeforeTheStop` and `tests/service` check the order.

## Design decisions

### The file is YAML, in one document

**Context:** The file needs a format that people write by hand and that a platform's own files can hold.

**Options considered:**

- *YAML alone.* Kubernetes and Compose files are YAML, it has comments, and YAML reads JSON as well.
- *YAML and TOML.* TOML would decode into the same map, and then into the same structs, so both formats would have the same keys. It costs a dependency, and a second version of each example and test file.
- *JSON alone.* No comments, and every key in quotes.

**Decision:** YAML alone, chosen by the user in step 4 of the standalone service. A JSON file works as it is. TOML can be added later without breaking a file. The loader refuses a second document, which the YAML library would skip without an error: a file that holds two would otherwise run on the first alone. A key repeated in one map is an error of the library already.

**Revisit if:** somebody asks for TOML.

### The names are `service` and `behemothd`

**Context:** The module and the program need names. `behemoth` is the name of the command line of `cmd/behemoth`, which a developer runs for migrations.

**Decision:** the module `github.com/go-behemoth/behemoth/service` and the program `behemothd`, chosen by the user. A developer can have both programs on one machine. The `d`, for daemon, marks the one that serves.

### `-config` reads `/etc/behemoth/config.yaml` by default

**Context:** Every command but `secret generate` reads the file. A container runs a command without a flag unless its spec adds one.

**Options considered:**

- *No default.* A Job or a Deployment that leaves the flag out would fail with an error about the flag.
- *`config.yaml` in the working directory.* The path would depend on the base image in a container, and on where the command runs in a terminal.
- *A path under `/etc`, as other daemons use.* The examples mount the file there, and a command needs no flag.

**Decision:** `/etc/behemoth/config.yaml`. The Compose and Kubernetes examples and `tests/image` mount the file at that path.

### The image has PostgreSQL and MySQL

**Context:** `behemothd` can open the databases that have an opener (`storage/database`). Step 3d built two.

**Decision:** PostgreSQL through pgx, and MySQL through go-sql-driver, chosen by the user. Both drivers are pure Go, so the image stays a static binary built with `CGO_ENABLED=0`. pgx masks the password in its errors, while lib/pq quotes a URL that it can't parse, password included, as step 3d found. Either can quote a piece of the password when the DSN isn't well formed, and the opener then leaves the driver's error out (see [`../database/adapters/opening.md`](../database/adapters/opening.md)). Redis is the one key-value storage, through go-redis, which is pure Go too. go-redis links the code of every Redis command, and the stripped binary grew from 25.7 MB to 36.2 MB with it. A database without an opener, such as SQLite or SQL Server, needs an opener and a custom build: see *The parts are an argument of `Main`*.

### No address guard on the file's URLs

**Context:** ADR-0003 named URLs from a configuration file as the time to build a guard that refuses private addresses, and the service reads its `mail`, `sms`, OAuth, and key set URLs from its file.

**Decision:** no guard. The person who writes the file runs the service, and a receiver of the `mail` posts is often at a private address in the same cluster. [`../http/outbound.md`](../http/outbound.md) has the options and the reasoning, under *No address guard for the URLs of a configuration file*.

### The sections are the library's own structs

**Context:** The library's settings structs have `config` tags, so they decode from a file as they are.

**Options considered:**

- *Structs of the service's own, copied into the library's.* The file's format would not follow a change in the library. Each new setting would be written three times, and a missed copy would be a key that does nothing.
- *The library's structs.* One definition of each key, its default, and its check. A key renamed in the library changes the file's format.

**Decision:** the library's structs. The saved lists of keys show a renamed key in review. `migration` is the exception, with a struct of its own, because half of `MigrationConfig` makes no sense in a file: `managed` always sets `NoFolder`, as [ADR-0018](../decisions/0018-migrating-without-a-migration-folder.md) explains, and `generate_only` always needs a folder.

**Revisit if:** a setting of the library has to change its name while files that use the old one still exist.

### The base URL is required

**Context:** Without a base URL, the origin check compares a request's `Origin` with its `Host` header. The library allows this, for an application that is reached directly.

**Decision:** the service refuses a file without `router.base_url`. It is meant to run behind a proxy or an ingress. One that rewrites `Host` would make the origin check refuse every browser request.

### The service purges by default

**Context:** In the library, `PurgeConfig.Interval` is 0 by default, so nothing is purged: an application can run `Store.Purge` from a schedule of its own.

**Decision:** one hour. The service has no application beside it to run the purge. It is the only default that differs from the library's, and `defaultConfig` is the place for such a difference.

### The prefix of the overrides ends in two underscores

**Context:** Kubernetes sets variables such as `BEHEMOTH_PORT` and `BEHEMOTH_SERVICE_HOST` in each pod beside a Service named `behemoth`.

**Decision:** `BEHEMOTH_CONFIG__`. With the prefix `BEHEMOTH_`, those variables would be read as keys, and the service would refuse to start because of the name of a Kubernetes object. Keys contain single underscores, so two separate the parts of a path.

### An override can't turn a plugin on by its option

**Context:** A plugin runs when it has a section. A variable for an option of a plugin could create the section.

**Decision:** the variable is refused when the plugin has no section. Otherwise a variable left behind would keep a plugin running, with its routes, after its section was removed from the file. `BEHEMOTH_CONFIG__PLUGINS__TWOFACTOR=` says openly that it turns the plugin on, and works.

### The service refuses to start on a database that lacks a table

**Context:** `Boot` doesn't compare the schema with the database. A service started before its migration would pass its probes, and fail the first request that needs the missing table.

**Options considered:**

- *Migrate at start.* No separate step. Every replica would change the schema, with the rights to do so, and a change that can lose data needs an answer that nobody is there to give.
- *Check and refuse.* The deployment has to run `migrate` first. The platform shows a service that doesn't start, with the missing tables and the command in its log.

**Decision:** check and refuse, on both migration paths. `MissingTables` looks at names only, and ignores what nothing declares. During a rolling upgrade, the previous version therefore still starts on a database that the new version's `migrate` has changed.

### The service has one router, net/http

**Context:** Behemoth has adapters for net/http, Gin, Echo, chi, and Fiber. In library mode the framework matters, because the application's own routes and middleware run on it.

**Options considered:**

- *A key that chooses the adapter.* The image would have to carry every adapter and its dependencies. The gin adapter's `go.mod` alone has 34 requirement lines, among them `bytedance/sonic` and `quic-go`. Each adapter would also need the container tests.
- *net/http alone.* `nethttp` is in the root module and needs nothing outside the standard library. Since Go 1.22, `ServeMux` matches methods and `{param}` wildcards, which is all that Behemoth's routes need.

**Decision:** net/http alone. `httpapi` makes the paths, the bodies, the error codes, and the headers, so a client sees the same answers whatever the adapter. The adapters differ only where no route matches: the mux answers a wrong method with 405 and an `Allow` header. Routing takes microseconds, and a password hash tens of milliseconds, so the speed of another router doesn't show.

**Revisit if:** a custom build needs another router, or a route of its own next to Behemoth's. That would be an option of `Main` in Go, since a key would bring every adapter into the image.

### Every timeout of the server section is positive

**Context:** To net/http, a timeout of 0 means none, or the value of another timeout: an `IdleTimeout` of 0 takes `ReadTimeout`'s value. Every key of the section has a default, so a 0 has to be written in the file.

**Decision:** `checkServer` refuses a timeout that isn't positive. A proxy keeps an idle connection for 60 seconds or more, and an `idle_timeout` of 0 would close it after `read_timeout`, 15 seconds by default, so the proxy would answer some requests with 502. A 0 for the other timeouts would leave a slow client unbounded, and a `shutdown_timeout` of 0 would drop the requests in progress and the queued messages.

`shutdown_delay` isn't a timeout. Its 0 means no delay, which is right without a load balancer in front, and it is the default. A negative delay is refused.

### The probes share the listener of the routes

**Context:** A platform checks a container over HTTP. The probes can be on the listener of the routes, or on a port of their own.

**Options considered:**

- *The same listener.* A deployment has one port. A probe that answers shows that the listener the clients use takes connections. An ingress that forwards only `router.base_path` keeps the probes out of the internet's reach, but with `base_path: /` anyone can call them, and no rate limit covers them.
- *A port of their own.* The ingress never reaches them. It is one more key and one more port in every deployment, and a probe can answer there while the listener of the routes is stuck.

**Decision:** the same listener, as step 4 of the standalone service in `docs/plans.md` decided. M56 in `docs/ongoing.md` records that anyone who reaches `/readyz` can make it read the database.

**Revisit if:** a second port comes anyway, such as the pprof listener that the performance plan considers.

### The delay comes before `shutdown_timeout`

**Context:** During `shutdown_delay`, the service serves as before and waits. The work of the stop comes after.

**Options considered:**

- *The delay is part of `shutdown_timeout`.* The platform's wait covers one value. A delay of 5 seconds would leave 3 of the default 8 to the requests in progress and the queued messages, and a longer delay would take time from them without a word.
- *The delay comes first.* `shutdown_timeout` keeps its meaning whatever the delay, and the platform has to wait for the two together.

**Decision:** the delay comes first. The API page says to keep the two together under the platform's wait.

### A body over the limit gets 413 only when its length is known

**Context:** Each plugin decodes its own body with `json.NewDecoder`, and turns any error into `request_validation_error` (400). A limit in front of the mux sees the `Content-Length`, when there is one, and otherwise only the bytes as they come.

**Options considered:**

- *Read each body in front of the mux, up to the limit and one byte, and pass the bytes on.* A body in chunks gets 413 too. The service then reads every body before the route's rate limits, including the bodies of requests that a limit refuses.
- *A decoder in `httpapi` that the plugins share.* It would turn an `*http.MaxBytesError` into 413 in every route, for a library application too. That changes each plugin and the error mapper, which has no category for 413.
- *413 for a `Content-Length` over the limit, and the cut-off alone for a body in chunks.* A client that sends a large body in chunks gets 400, with the code of a body that isn't JSON.

**Decision:** the third, as *Running it* in step 4 of the standalone service in `docs/plans.md` accepts. A client that builds a JSON body in memory, as a browser's `fetch` does, sends its `Content-Length`. L89 in `docs/ongoing.md` records the shared decoder.

### CORS trusts the origins of the origin check

**Context:** A front end on another origin needs CORS answers, and the origin check already has a list of the origins it accepts state-changing requests from.

**Options considered:**

- *A key of its own, such as `server.cors_origins`.* An origin could be allowed to read without being trusted to write, or the reverse. Under a cookie delivery, a front end that can't do both doesn't work, and the two lists can drift.
- *`router.trusted_origins`.* One list for the origin check, the redirects, and CORS.

**Decision:** `router.trusted_origins`, with no new key, as step 4 of the standalone service in `docs/plans.md` planned.

### A preflight's answer is kept for two hours

**Context:** Every route takes a JSON body, so each cross-origin call needs a preflight unless the browser kept an earlier answer. Without `Access-Control-Max-Age`, a browser keeps one for 5 seconds.

**Decision:** `Access-Control-Max-Age: 7200`, the most that Chrome keeps an answer, with no key. A long time costs little: the browser checks `Access-Control-Allow-Origin` again on the answer to the request itself, so an origin removed from the list can't read anything once the service restarts.

### A preflight from another origin gets 403

**Context:** An answer without CORS headers already makes the browser give up. The status is what a person sees in the browser's tools.

**Options considered:**

- *204 without CORS headers.* It reads as a success.
- *The mux's answer.* `ServeMux` answers 405 to an `OPTIONS`, which points at the method and not at the origin.
- *403 with `untrusted_origin`.* The answer of the origin check for the same origin.

**Decision:** 403 with `untrusted_origin`.

### TLS takes two plain paths

**Context:** The service can serve TLS itself, without a proxy in front. The secrets of the file are given as `{file: ...}`, `{dir: ...}` or `{env: ...}`.

**Options considered:**

- *The forms of the secrets.* A variable can't change while the process runs, so a renewal would need a restart. A directory of the secrets section holds the versions of one secret, and a pair isn't one.
- *Two paths, `cert_file` and `key_file`.* A Kubernetes TLS Secret mounts as two files, and Go's `ListenAndServeTLS` and most servers take two paths.

**Decision:** two paths. The key file still follows the rule of the secret files on its mode.

### The files are read again at an interval, with a key

**Context:** A renewed certificate has to be served without a restart. A mounted Secret changes on disk up to a minute or more after the Secret itself, and a certificate is renewed weeks before it expires.

**Options considered:**

- *A watch through inotify.* It is instant, but it needs a dependency. Kubernetes changes the files by replacing a link, which a watch on the files themselves misses, and some file systems, such as NFS, don't report changes.
- *A reload on `SIGHUP`.* Kubernetes doesn't send one when a Secret changes.
- *A fixed interval.* Reading two small files every 30 seconds costs nothing, and a key can be added later.
- *An interval with a key, `server.tls.interval`.* The operator can choose it, as `secrets.interval` chooses the master secret's.

**Decision:** an interval with a key. Left out or `0s`, it is 30 seconds, as for `secrets.interval`. The key can't be removed once it ships: if the files are ever watched for changes, it stays as the interval of a fallback poll, or is accepted and documented as unused.

### An expired certificate gets a warning

**Context:** When a renewal stops, the files keep the old certificate, and the service serves it past its expiry. Until 2026-12-25 the log gave the expiry once, at Info, and the first sign was the clients' failures.

**Options considered:**

- *Refuse to start with an expired certificate.* A restart would then take the service down for every client, including the probes, which don't verify the certificate.
- *A metric with the expiry.* It needs an alert that the operator sets up. cert-manager exports the expiry of the certificates it manages.
- *A warning in the log, a fixed time before the expiry.* Let's Encrypt issues certificates of 6 days, which would get a warning a week before their expiry from their first day on.
- *A warning in the log, from a share of the lifetime.*

**Decision:** the last one: a sixth of the lifetime, and 14 days at most. cert-manager renews when a third is left by default, so a renewal that works gives no line, and one that fails has had at least half of that time to try again. The line repeats once a day. At each read, it would repeat 2,880 times a day with the default interval.

### The service sizes the password hashes to the container's memory

**Context:** `crypto.PasswordLimit.MaxConcurrent` defaults to `GOMAXPROCS`, which follows a container's CPU limit since Go 1.25. Many Kubernetes deployments set a CPU request and no CPU limit, and the container then sees every CPU of its node: 64 hashes of 64 MiB on a 64-CPU node, in a pod that may have 1 GiB. Core reads no file of the system, as [`service_ready_components.md`](../guidelines/service_ready_components.md) requires, so the library can't do it, and ADR-0010 left it to the service's `main`.

**Options considered:**

- *A cap on the library's default, such as `min(GOMAXPROCS, 8)`.* It is arbitrary on a large machine, and still too high for a small container.
- *The bound from the container's memory limit, in `serve`.* It reads cgroup v2 files, which a program may do.
- *Only the documentation.* Every operator would have to compute the bound.

**Decision:** the bound from the memory limit. The running hashes get at most half of the limit, at least one hash and at most `GOMAXPROCS`. The other half is for the rest of the process and the garbage of finished hashes. `serve` also sets Go's memory limit to 90% of the container's: at the default `GOGC` the heap grows to twice what is live before a collection, and the hashes alone could reach the container's limit. A value that the file or `GOMEMLIMIT` sets stays, so there is no key to turn this off. Only cgroup v2 is read, since Kubernetes has kept cgroup v1 in maintenance mode since 1.31. A process on cgroup v1 keeps the library's default, and the log line says why.

Since 2026-12-22, that default follows Go's memory limit when one is set (ADR-0019). Where `serve` finds a container limit, the container's limit counts before `GOMEMLIMIT`, since the process is killed at the container's limit and Go's limit only makes the collector run sooner.

### Traces and metrics follow the variables of OpenTelemetry

**Context:** The service sends traces and metrics over OTLP. Platforms set OpenTelemetry up with the standard variables (`OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_SERVICE_NAME`, and others): the OpenTelemetry Operator injects them, and so do the Helm charts of most backends. The exporters of the Go SDK read them.

**Options considered:**

- *A `telemetry` section in the file.* Its keys would repeat the variables under other names, and an operator who has the variables already would write the settings twice.
- *The variables, as the exporters read them.* The SDK ignores a value it can't parse, logs it, and goes on with its default: a typo in the protocol sends to the wrong port, and an exporter that it doesn't have sends nothing.
- *The variables, with a check of those that choose what goes out.* The service checks the exporter, the endpoint, and the protocol of each signal, and refuses a value it can't honor at the start and in `config validate`. The exporters read the rest.

**Decision:** the variables, with a check. A signal goes out only when an endpoint variable is set, or its exporter variable says `otlp`. The specification's default is to send to `localhost:4318`, which in a pod without a collector would add a failed send to the log every few seconds. The check reads the `environ` that `Main` passes, and the SDK reads the process's environment. The two are the same in the program, and the tests set the variables in the process with `t.Setenv`. The guideline lets the composition root read the environment, and `service` is one.

### OTLP over `http/protobuf` and `grpc`

**Context:** `OTEL_EXPORTER_OTLP_PROTOCOL` takes `grpc`, `http/protobuf`, or `http/json`. In SDK v1.47.0, the HTTP exporter of the traces has JSON and that of the metrics doesn't.

**Options considered:**

- *`http/protobuf` alone,* as `examples/init` does. A collector listens on 4318 for it by default.
- *`http/protobuf` and `grpc`.* Operators often point the variables at port 4317, which is gRPC. The HTTP exporters link gRPC already, since `go.opentelemetry.io/proto/otlp` imports it, so the gRPC exporters add 0.44 MB.
- *All three.* With `http/json`, the metrics would go out as protobuf, unlike what the variable says.

**Decision:** `http/protobuf`, the default, and `grpc`, chosen by the user on 2026-12-21. `http/json` is refused. With the SDK, the stripped binary grew from 15.4 MB to 24.6 MB, nearly all of it the SDK, protobuf, and gRPC.

### `serve` sets OpenTelemetry's error handler and logger

**Context:** OpenTelemetry reports the problems it meets in the background, such as a failed send, to a global error handler, and its own messages to a global logger. Both write text to standard error by default, which breaks the one stream of JSON lines.

**Decision:** `startExporting` sets both, to the JSON handler of the log, with the component `opentelemetry`. They are package-level state of OpenTelemetry, set by the composition root, and only when a signal is sent: the other commands, and a `serve` that sends nothing, leave them alone. The logger is the logr bridge over slog, which writes a message of verbosity `n` at the slog level `-n`. OpenTelemetry writes its warnings, such as attributes dropped at a limit, at verbosity 1, which would be under Info, so the handler `warnings` raises the level -1 to Warn. Its messages at verbosity 4, such as the settings of a provider, stay at Debug.

### A send that fails doesn't fail the stop

**Context:** The stop sends what the providers still hold, after the instance has closed and before the database does. A collector that is down makes the send fail.

**Options considered:**

- *Join the error to those of the stop.* The exit code would be 1, as when the queued messages weren't sent.
- *A line at Warn, and the exit code stays.*

**Decision:** a line at Warn. The traces and metrics describe the service's work and are no part of it: a mail that wasn't sent is lost work, and a span that wasn't sent is lost information about it. A collector outage during a rollout would otherwise mark every stopped pod as failed. The provider of the metrics returns its failure to `flush`, which logs `the traces and metrics weren't all sent`. That of the traces reports it to the error handler, which logs `opentelemetry failed`.

### The Go runtime's metrics go out with Behemoth's

**Context:** `serve` sets Go's memory limit from the container's (`fitMemory`). An operator who tunes it needs the heap and the garbage collector over time.

**Decision:** with the metrics, `startExporting` starts OpenTelemetry's runtime instrumentation (`go.opentelemetry.io/contrib/instrumentation/runtime`), chosen by the user on 2026-12-21. It sends `go.memory.used`, `go.memory.limit`, `go.goroutine.count`, and the other metrics of the Go semantic conventions.

### The listener continues a caller's trace

**Context:** The router starts `behemoth.request` from the request's context, and reads no trace header: in library mode, the application's middleware puts the caller's trace there, and often starts a server span of its own. The service has no such middleware. A trace viewer draws the graph of the services from the kinds of the spans, and needs a server span under the caller's client span.

**Options considered:**

- *`otelhttp` in front of the mux.* It reads the headers and starts a server span with the attributes of the HTTP semantic conventions. Each request would then have two spans, `otelhttp`'s and `behemoth.request`, and two sets of HTTP metrics, and the probes would need a filter. It adds a module of `contrib`.
- *A handler that only reads the headers, and `behemoth.request` as the server span.* `behemothotel`'s tracer starts `behemoth.request` as a server span when no span of the process encloses it: its parent is absent, or remote. Under an application's middleware span it stays internal, so library mode doesn't change. The route's span has the method, the route's pattern, and the status already.

**Decision:** the handler, `continueTrace`, and the server span, chosen by the user on 2026-12-21. It reads W3C Trace Context only, with `propagation.TraceContext` and not the global propagator, so `OTEL_PROPAGATORS` does nothing. It runs in front of CORS, so that the lines of a refused preflight and of a 413 carry the trace too. A request that the routes don't reach, such as a probe or a 404 of the mux, gets no span. The calls that Behemoth makes to other services carry no trace on: L90 in `docs/ongoing.md`.

### The caller's trace is read when no trace is sent

**Context:** Without a provider, the router starts no span, and `WithTraceIDs` finds none.

**Decision:** `continueTrace` runs whatever the variables say, chosen by the user on 2026-12-21. The context then holds the caller's span context, and `WithTraceIDs` writes the caller's trace ID and span ID on the request's lines. An operator who traces the gateway and not the service can still find the service's lines from a trace. A client chooses the IDs, as it can choose the request ID, so they help to find lines, and no check should trust them. The propagator accepts only IDs in hex of the right length, so a header can't put other text in the log.

### The image is a static binary on distroless

**Context:** The image is what most operators run. It needs the CA certificates for the outbound calls over HTTPS, and a user that isn't root. `service/go.mod` replaces the root module and three adapters with paths in the repository, so the build needs the repository as its context.

**Decision:**

- The build stage runs on the builder's platform and compiles with `GOOS` and `GOARCH` set to the image's. An arm64 image then builds in seconds, without QEMU. Both drivers are pure Go, so the binary is static with `CGO_ENABLED=0`.
- The final stage is `gcr.io/distroless/static-debian12:nonroot`, as in `examples/init`. It has the certificates, the time zones, and the user 65532, and no shell or package manager. `USER 65532:65532` is numeric, so Kubernetes can check `runAsNonRoot` without reading `/etc/passwd`.
- The image has no `HEALTHCHECK`. Docker runs one as a command inside the container, which has no shell and no HTTP client, and Kubernetes ignores it. Kubernetes probes `/healthz` and `/readyz` over HTTP.
- The tags float: `golang:1.26-bookworm` builds with the newest patch release of Go 1.26, so a build picks up a security fix of the standard library without a change here. Pinning a digest would make the build reproducible, and every fix would then wait for a pull request from Dependabot. Its `docker` entry proposes the next minor release of Go.
- `Dockerfile.dockerignore` leaves out the modules the binary doesn't import, the docs, and the tests, so an edit there doesn't rebuild the image. `plugins/adapters/nethttp` is a package of the root module, and stays in.
- The image holds `LICENSE.txt`, and none of the licenses of the dependencies: L91 in `docs/ongoing.md`.

### The image test mounts the files with the group of the test's user

**Context:** `tests/image` mounts the file and the secrets from a temporary directory. A bind mount keeps the files' owner from the host, the test's user, and the image runs as 65532. `secretsource` refuses a secret that other users can read, so mode 0444 isn't an option.

**Decision:** the files have mode 0440 and the directory of the master secret 0750, and the container gets the group of the test's process with `GroupAdd`. User 65532 then reads the files through the group, as with `fsGroup` on Kubernetes, and the image keeps its user. Running the container as the test's user would work too, and would leave the image's `USER` untested. Without the group, the test fails at the first start, on `config.yaml`.

### The Compose example runs the service as the owner of the secrets

**Context:** `examples/service` mounts `./secrets` from the developer's machine. A bind mount keeps the files' owner and mode, `secretsource` refuses a secret that other users can read, and the image runs as 65532.

**Options considered:**

- *`chown` to 65532.* It takes root on the host, and the developer can't read the files afterwards.
- *Mode 0440 and the developer's group through `group_add`,* as `tests/image` does. It takes the group's number, and a `chmod` after each new file.
- *The developer's user and group through `user:`.* It takes both numbers, which the README writes into `.env` as `HOST_UID` and `HOST_GID`. The files keep the mode that `umask 077` gives them, as in [Make the secrets](../../api/service.md#make-the-secrets).

**Decision:** `user:`. The names aren't `UID` and `GID`: bash holds `UID` as a read-only variable, so a CI step couldn't set it. A missing `.env` stops Compose with a message that points to the README.

The service reads its file at the start, and Compose recreates a container only when its definition changes. The README restarts the service after an edit of `config.yaml` with `up -d --force-recreate migrate serve`, which runs the migration first. A plain `up -d` runs the job again and leaves the service on the old file.

### The Kubernetes example runs the migration as a Job before the rollout

**Context:** `serve` refuses to start on a database that lacks a declared table. The migration has to run once for each rollout, before the new pods start, and its SQL is worth reading first.

**Options considered:**

- *A Job, applied and waited for before the Deployment.* A dry run of the same Job prints the SQL. A pod that starts before the Job is done exits, and restarts until it is.
- *An init container that runs `migrate -confirm` in each pod.* Each rollout migrates by itself, and the lock of the migration makes the other pods wait. Nobody reads the SQL first, and an open question blocks every new pod.

**Decision:** the Job, chosen by the user on 2026-12-22.

- The layout is three kustomizations and a component. `kubernetes/` holds the Deployment and the Service, `migrate/` the Job, and `migrate-review/` the Job without `-confirm`, under the suffix `-review`. `shared/` is the component that they include: the ConfigMap and the image. Both kustomizations then name the same ConfigMap. The review can't be a folder inside `migrate/`, since kustomize refuses a kustomization that includes its own parent.
- A Job can't change once it exists, and applying the same Job again runs nothing. The README deletes the one of the last rollout before it applies the next.
- `configMapGenerator` ends the ConfigMap's name in a hash of the file, chosen by the user on 2026-12-22. An edit changes the pod template, so `kubectl apply` rolls the pods. With a plain ConfigMap, the pods would keep the old file until a `kubectl rollout restart`.
- The pods run as 65532 with `fsGroup: 65532`, and mount the Secrets with `defaultMode: 0440`, whole and without `subPath`, so that a new version of the master secret reaches them. The root filesystem is read-only, the capabilities are dropped, and the service account's token isn't mounted.
- The file sets `shutdown_delay: 5s`, for the time Kubernetes takes to stop sending requests to a stopping pod. `terminationGracePeriodSeconds` is 20, above the delay and `shutdown_timeout` together.
- The memory limit, 512 MiB, sizes the password hashes and `GOMEMLIMIT` through `fitMemory`. There is no CPU limit.
- The example has no database and no Ingress. `scripts/kubernetes_example.sh` starts PostgreSQL in its kind cluster.

### kind runs the Kubernetes example in the job that builds the image

**Context:** The manifests' usual mistakes show only when they run: a Secret's mode, `fsGroup`, a probe's path, a read-only filesystem. A schema check wouldn't see them.

**Decision:** `scripts/kubernetes_example.sh` runs the README's steps in a kind cluster, chosen by the user on 2026-12-22, and checks the result: the review prints SQL, no pod of the service restarts, the probes, a sign-up and a sign-in through a port-forward, and a deleted pod whose log ends with `stopped`. Since 2026-12-26, it also runs four scenarios of `tests/lab` against both pods, through a Service with a port on the node. CI runs it in the job `test-image`, after the image is built, and not in a job of its own that would build the image again. The script reads a kubeconfig of its own, so a local run never changes the current context or touches another cluster. GitHub's Ubuntu images have kind and kubectl.

### The custom build's image is built from its folder

**Context:** `examples/custom-service` is meant to be copied out of the repository, and its Dockerfile with it. Its `go.mod` takes Behemoth's modules from the repository's folders with `replace` lines, which point outside the example's folder, so a build whose context is that folder can't read them.

**Decision:** the Dockerfile is the one that a copy uses, with the folder as its context, chosen by the user on 2026-12-22. In the repository, `go mod vendor` first copies the replaced modules into `vendor/`, which git ignores, and `go build` reads them from there. A copy has a `go.mod` of its own, and its build downloads the modules. With the repository root as the context, as in `service/Dockerfile`, a copy would also have to change the Dockerfile's `COPY` lines.

- The Dockerfile copies the folder and builds in one step. A layer that only runs `go mod download` would fail in the repository on the `replace` paths, so the module cache is a cache mount, and a rebuild downloads only what changed.
- The rest follows `service/Dockerfile`: the cross-compiled static binary, `static-debian12:nonroot`, user 65532, and `serve` as the default command.
- The folder holds no license, so the image has none, not even Behemoth's: L91 in `docs/ongoing.md`.
- CI builds the image in the job `test-image`, after `go mod vendor`, and runs `config validate` on the example's file with it, chosen by the user on 2026-12-22. That fails when the plugin isn't in the binary or its section doesn't decode. A sign-up through the plugin, in `tests/image`, would also show that its hook runs, for the cost of another container test. The plugin's tests cover the hook, and a run by hand on PostgreSQL showed the 403.
- The build in CI has no layer cache: its context holds the vendored modules, so a change anywhere in Behemoth compiles it again.

### The parts are an argument of `Main`

**Context:** a custom build adds a plugin, or a storage that `behemothd` doesn't ship, without a change here. With an argument of `Main` for each kind of part, a new kind, such as the key-value storages of step 3e, stops every custom build from compiling.

**Decision:** `Main` takes one struct, `Components`, chosen by the user on 2026-12-22. A later kind of part is a new field. `Builtin` returns the parts of `behemothd` in one value, and a custom build adds to that value, so it gets the new kind along with `behemothd`.

### A key-value storage that is down stops the start

**Context:** with a `key_value` section, the rate-limit counters and the copies of the sessions are in Redis. Under the default settings, the service refuses a request that a rate limit covers while Redis is down.

**Decision:** `start` fails when the storage doesn't answer, as it does for the database, chosen by the user on 2026-12-22. A service without its counters refuses every sign-in, and a wrong URL then shows at the first start. `migrate` and `generate` don't open the storage, so their job needs no secret for it.

### go-redis writes to the service's log

**Context:** go-redis reports some problems to a logger of its own besides returning them, such as a connection it can't open. By default the logger writes text to standard error.

**Decision:** `openKeyValue` sets go-redis's logger to `redisLog`, which writes to the service's log at Warn, with the component `go-redis`. The logger holds for the whole process, so the composition root sets it, and `redis.Opener` doesn't. go-redis passes no level with a message, so every line is at Warn.

### `behemothd` is in the service's module

**Context:** `go install PKG@VERSION` refuses a module whose `go.mod` has `replace` lines. Every module here but the root has them, so the command `behemoth` is in the root module.

**Decision:** `behemothd` is in the service's module, although `go install` can't install it. In the root module, it would bring the YAML library and the database drivers to every application that imports Behemoth. People will run it from an image, or build a `main` of their own, and neither needs `go install`.

**Revisit if:** the published modules drop their `replace` lines.

### The check of a start is `Boot` itself

**Context:** `config validate -database` tells whether the service can start. `Boot` records the versions of the master secret it holds, and refuses a later start that lacks one.

**Options considered:**

- *The checks alone, called from the service.* They would be a second list beside `Boot`'s, and a check added to `Boot` could be missing from it.
- *A normal `Boot`, closed at once.* A secret that was only validated would be recorded, and the service in production would refuse to start without it.
- *An option of `Boot` that leaves out its effects.* One more field in `BootConfig`.

**Decision:** the option, `BootConfig.CheckOnly`. It also starts no secret watch, no purges, and no background work of a plugin. A plugin's `Init` still runs. The first-party plugins write nothing there, and a plugin of a custom build has to keep to that for the check to change nothing.

### The file can list questions to leave

**Context:** A migration that can lose data stops and asks. An answer is a flag of one run, and a job that a platform starts has the same arguments every time.

**Options considered:**

- *Flags only.* Somebody who wants to keep a longer column has to pass the answer on every run.
- *Answers in the file.* An answer such as `Apply alter` would outlast the change it was written for, and could shorten the column again at a later upgrade.
- *A list of questions to leave.* It can't lose data.

**Decision:** the list, as `migration.leave`. An ID also settles a later change to the same column, so each run prints the columns that were left. `generate_only` keeps its answers in the folder's `draft.json`, and refuses the key.

## Left to `Boot`

`config validate` finds these problems only with `-database`, because `Boot` checks them:

- a plugin that sends mail or SMS, in a file without the section for it
- a session cookie that doesn't fit the base URL (`checkCookieAgainstBaseURL` in `engine`)
- a service's key that can't be read, is malformed, or belongs to another service too (`loadServices` in `engine`)
- a secret or a database that can't be read
