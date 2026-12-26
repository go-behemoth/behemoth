# The standalone service

This document explains the `service` module: how a configuration file becomes the input of `engine.Boot`, and why the parts are built as they are. The service is for stacks that can't import a Go library. It is a second composition root over the same packages, as [`../guidelines/service_ready_components.md`](../guidelines/service_ready_components.md) describes.

These pages cover its parts:

- [`configuration.md`](configuration.md): the file, its overrides, and the checks of a start
- [`serving.md`](serving.md): the server, its limits, TLS, and the order of a stop
- [`telemetry.md`](telemetry.md): traces, metrics, and logs
- [`image_and_examples.md`](image_and_examples.md): the container image and the examples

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

The service is built, and experimental: the file's keys can still change. Step 4 of the standalone service in `docs/plans.md` was done on 2026-12-22. The commands are `serve`, `config validate`, `migrate`, `generate`, and `secret generate`, which is the `behemoth` command line's own ([`internal/secretcmd`](../migrations/cli.md)). `service/Dockerfile` builds the image, and `tests/image` runs it on PostgreSQL and MySQL. `examples/service` runs it under Docker Compose, with Redis, and on Kubernetes, and `scripts/kubernetes_example.sh` runs the manifests in kind. `examples/custom-service` builds the program with a plugin of its own, `emaildomains`, and its Dockerfile builds the image from the example's folder. The CI job `test-image` builds that image and checks the example's file with it. Hook handlers in another process come from [the `webhooks` plugin](../plugins/webhooks.md) (step 5), which the service only adds to `Builtin`.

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

These invariants hold:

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

[ADR-0035](../decisions/0035-running-behemoth-as-a-service.md) holds these decisions:

- The file is YAML, in one document
- The image has PostgreSQL and MySQL
- The sections are the library's own structs
- The base URL is required
- The service refuses to start on a database that lacks a table
- The service has one router, net/http
- Traces and metrics follow the variables of OpenTelemetry
- The parts are an argument of `Main`

The decisions below concern this page alone.

### The names are `service` and `behemothd`

**Context:** The module and the program need names. `behemoth` is the name of the command line of `cmd/behemoth`, which a developer runs for migrations.

**Decision:** the module `github.com/go-behemoth/behemoth/service` and the program `behemothd`, chosen by the user. A developer can have both programs on one machine. The `d`, for daemon, marks the one that serves.

### `behemothd` is in the service's module

**Context:** `go install PKG@VERSION` refuses a module whose `go.mod` has `replace` lines. Every module here but the root has them, so the command `behemoth` is in the root module.

**Decision:** `behemothd` is in the service's module, although `go install` can't install it. In the root module, it would bring the YAML library and the database drivers to every application that imports Behemoth. People will run it from an image, or build a `main` of their own, and neither needs `go install`.

**Revisit if:** the published modules drop their `replace` lines.

## Left to `Boot`

`config validate` finds these problems only with `-database`, because `Boot` checks them:

- a plugin that sends mail or SMS, in a file without the section for it
- a session cookie that doesn't fit the base URL (`checkCookieAgainstBaseURL` in `engine`)
- a service's key that can't be read, is malformed, or belongs to another service too (`loadServices` in `engine`)
- a secret or a database that can't be read
