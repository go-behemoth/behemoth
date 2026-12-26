# 0035. Run the service as a program over the library, set up by one file

- **Status:** Proposed
- **Date:** 2026-12-26. Each decision was made earlier, when its component was built.
- **Affects:** `service`, `examples/service`

## Context and problem

`behemothd` runs Behemoth as a process of its own, for applications that are not written in Go. An operator sets it up with a file and runs it in a container next to a database.

This record holds the decisions about how much of the service is its own code, what the file looks like, what the image contains, and how a rollout migrates the database. [`service.md`](../service/service.md) describes the service.

## Decision drivers

In priority order:

1. A fix in the library is a fix in the service.
2. A wrong setting or an unready database stops the start, with the reason in the log.
3. An operator uses the tools of the platform.
4. The image stays small and holds one static binary.

## Decisions

### The service is a second composition root, not a second code base

**Context:** A standalone service needs things a library application writes itself: reading a file, choosing a database by name, sending mail, calling out for hooks, scheduling upkeep.

**Options considered:**

- *A separate server with its own logic.* It could be shaped for a service from the start. Two code bases would then implement sign-in, and a fix in one would have to be repeated in the other.
- *Service-only code inside the library, switched on by a mode.* One code base. Every component would carry a second path, and the library would pull in the service's dependencies.
- *A `main` in a module of its own that builds `Prepare` and `Boot` from a file.* What the service needs (a file secret source, a posting mail sender, callouts for hooks) is added to the library as ordinary packages, which a library application can use too. The service module only wires them.

**Decision:** Chosen - a `main` in a module of its own that builds `Prepare` and `Boot` from a file. The rules in [`service_ready_components.md`](../guidelines/service_ready_components.md) are what keep it possible: a component that takes data, holds its state on a value and can be stopped needs no second path.

**Revisit if:** the service needs behavior a library application should not have, such as tenants sharing one process.

### The file is YAML, in one document

**Context:** The file needs a format that people write by hand and that a platform's own files can hold.

**Options considered:**

- *YAML alone.* Kubernetes and Compose files are YAML, it has comments, and YAML reads JSON as well.
- *YAML and TOML.* TOML would decode into the same map, and then into the same structs, so both formats would have the same keys. It costs a dependency, and a second version of each example and test file.
- *JSON alone.* No comments, and every key in quotes.

**Decision:** Chosen - YAML alone. A JSON file works as it is. TOML can be added later without breaking a file. The loader refuses a second document, which the YAML library would skip without an error: a file that holds two would otherwise run on the first alone. A key repeated in one map is an error of the library already.

**Revisit if:** somebody asks for TOML.

### The sections are the library's own structs

**Context:** The library's settings structs have `config` tags, so they decode from a file as they are.

**Options considered:**

- *Structs of the service's own, copied into the library's.* The file's format would not follow a change in the library. Each new setting would be written three times, and a missed copy would be a key that does nothing.
- *The library's structs.* One definition of each key, its default, and its check. A key renamed in the library changes the file's format.

**Decision:** Chosen - the library's structs. The saved lists of keys show a renamed key in review. `migration` is the exception, with a struct of its own, because half of `MigrationConfig` makes no sense in a file: `managed` always sets `NoFolder`, as [ADR-0018](0018-migrating-without-a-migration-folder.md) explains, and `generate_only` always needs a folder.

**Revisit if:** a setting of the library has to change its name while files that use the old one still exist.

### The base URL is required

**Context:** Without a base URL, the origin check compares a request's `Origin` with its `Host` header. The library allows this, for an application that is reached directly.

**Decision:** Chosen - the service refuses a file without `router.base_url`. The service is meant to run behind a proxy or an ingress. A proxy that rewrites `Host` would make the origin check refuse every browser request.

### The service refuses to start on a database that lacks a table

**Context:** `Boot` doesn't compare the schema with the database. A service started before its migration would pass its probes, and fail the first request that needs the missing table.

**Options considered:**

- *Migrate at start.* No separate step. Every replica would change the schema, with the rights to do so, and a change that can lose data needs an answer that nobody is there to give.
- *Check and refuse.* The deployment has to run `migrate` first. The platform shows a service that doesn't start, with the missing tables and the command in its log.

**Decision:** Chosen - check and refuse, on both migration paths. `MissingTables` looks at names only, and ignores what nothing declares. During a rolling upgrade, the previous version therefore still starts on a database that the new version's `migrate` has changed.

### The service has one router, net/http

**Context:** Behemoth has adapters for net/http, Gin, Echo, chi, and Fiber. In library mode the framework matters, because the application's own routes and middleware run on it.

**Options considered:**

- *A key that chooses the adapter.* The image would have to carry every adapter and its dependencies. The gin adapter's `go.mod` alone has 34 requirement lines, among them `bytedance/sonic` and `quic-go`. Each adapter would also need the container tests.
- *net/http alone.* `nethttp` is in the root module and needs nothing outside the standard library. Since Go 1.22, `ServeMux` matches methods and `{param}` wildcards, which is all that Behemoth's routes need.

**Decision:** Chosen - net/http alone. `httpapi` makes the paths, the bodies, the error codes, and the headers, so a client sees the same answers whatever the adapter. The adapters differ only where no route matches: the mux answers a wrong method with 405 and an `Allow` header. Routing takes microseconds, and a password hash tens of milliseconds, so the speed of another router doesn't show.

**Revisit if:** a custom build needs another router, or a route of its own next to Behemoth's. That would be an option of `Main` in Go, since a key would bring every adapter into the image.

### The image has PostgreSQL and MySQL

**Context:** `behemothd` can open the databases that have an opener (`storage/database`). There are two: PostgreSQL and MySQL.

**Decision:** Chosen - PostgreSQL through pgx, and MySQL through go-sql-driver. Both drivers are pure Go, so the image stays a static binary built with `CGO_ENABLED=0`. pgx masks the password in its errors, while lib/pq quotes a URL that it can't parse, password included. Either can quote a piece of the password when the DSN isn't well formed, and the opener then leaves the driver's error out (see [`../database/adapters/opening.md`](../database/adapters/opening.md)). Redis is the one key-value storage, through go-redis, which is pure Go too. go-redis links the code of every Redis command, and the stripped binary grew from 25.7 MB to 36.2 MB with it. A database without an opener, such as SQLite or SQL Server, needs an opener and a custom build: see the next decision.

### The parts are an argument of `Main`

**Context:** A custom build adds a plugin, or a storage that `behemothd` doesn't ship, without a change here. With an argument of `Main` for each kind of part, a new kind, such as the key-value storages, stops every custom build from compiling.

**Decision:** Chosen - `Main` takes one struct, `Components`. A later kind of part is a new field. `Builtin` returns the parts of `behemothd` in one value, and a custom build adds to that value, so it gets the new kind along with `behemothd`.

### Traces and metrics follow the variables of OpenTelemetry

**Context:** The service sends traces and metrics over OTLP. Platforms set OpenTelemetry up with the standard variables (`OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_SERVICE_NAME`, and others): the OpenTelemetry Operator injects them, and so do the Helm charts of most backends. The exporters of the Go SDK read them.

**Options considered:**

- *A `telemetry` section in the file.* Its keys would repeat the variables under other names, and an operator who has the variables already would write the settings twice.
- *The variables, as the exporters read them.* The SDK ignores a value it can't parse, logs it, and goes on with its default: a typo in the protocol sends to the wrong port, and an exporter that it doesn't have sends nothing.
- *The variables, with a check of those that choose what goes out.* The service checks the exporter, the endpoint, and the protocol of each signal, and refuses a value it can't honor at the start and in `config validate`. The exporters read the rest.

**Decision:** Chosen - the variables, with a check. A signal goes out only when an endpoint variable is set, or its exporter variable says `otlp`. The specification's default is to send to `localhost:4318`, which in a pod without a collector would add a failed send to the log every few seconds. The check reads the `environ` that `Main` passes, and the SDK reads the process's environment. The two are the same in the program, and the tests set the variables in the process with `t.Setenv`. That guideline lets the composition root read the environment, and `service` is one.

### The Kubernetes example runs the migration as a Job before the rollout

**Context:** `serve` refuses to start on a database that lacks a declared table. The migration has to run once for each rollout, before the new pods start, and its SQL is worth reading first.

**Options considered:**

- *A Job, applied and waited for before the Deployment.* A dry run of the same Job prints the SQL. A pod that starts before the Job is done exits, and restarts until it is.
- *An init container that runs `migrate -confirm` in each pod.* Each rollout migrates by itself, and the lock of the migration makes the other pods wait. Nobody reads the SQL first, and an open question blocks every new pod.

**Decision:** Chosen - the Job. [`image_and_examples.md`](../service/image_and_examples.md#the-kubernetes-example) describes the manifests.

## Consequences

Gains:

- The library has no second code path for the service.
- Every key of the file has one definition, one default, and one check.
- A custom build adds a plugin or a storage in a few lines.
- A rollout shows its SQL before it changes a database.

Costs and risks:

- A renamed key in the library changes the format of the file.
- A database other than PostgreSQL and MySQL needs a custom build.
- A rollout needs a step before the Deployment.

## Invariants

- The file decodes into the structs of the library. A copy of them would let a key exist that does nothing.
- A component takes its settings as data, and the program decides where they come from. A component that read the environment itself would give a setting a second source.
- `serve` never changes the schema.

## References

- [ADR-0013](0013-building-plugins-from-a-configuration-file.md): plugins from a file
- [ADR-0017](0017-posting-mail-and-sms-as-signed-webhooks.md), [ADR-0018](0018-migrating-without-a-migration-folder.md), and [ADR-0021](0021-calling-hook-handlers-over-http.md): mail, migrations, and hooks for a service
- [`service_ready_components.md`](../guidelines/service_ready_components.md)
