# Behemoth

[![CI](https://github.com/go-behemoth/behemoth/actions/workflows/go.yml/badge.svg?branch=dev)](https://github.com/go-behemoth/behemoth/actions/workflows/go.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/go-behemoth/behemoth.svg)](https://pkg.go.dev/github.com/go-behemoth/behemoth)
[![Go Report Card](https://goreportcard.com/badge/github.com/go-behemoth/behemoth)](https://goreportcard.com/report/github.com/go-behemoth/behemoth)
[![Coverage](https://codecov.io/gh/go-behemoth/behemoth/branch/dev/graph/badge.svg)](https://app.codecov.io/gh/go-behemoth/behemoth/tree/dev)

Behemoth is a plugin-based authentication library for Go. You choose the plugins and the database, and Behemoth sets up the tables, routes, sessions, hooks, and telemetry around them.

Behemoth is at `v0.x`, and the API can change between minor versions until `v1.0.0`. The [changelog](./CHANGELOG.md) lists every change. Pin the version in your `go.mod` and read the changelog before you upgrade.

[Website](https://go-behemoth.dev) · [Guides](https://go-behemoth.dev/docs) · [Reference](https://go-behemoth.dev/reference) · [Go package documentation](https://pkg.go.dev/github.com/go-behemoth/behemoth)

## Features

Behemoth comes with these plugins, and you add the ones you need:

| Plugin | What it does |
| --- | --- |
| [`emailpassword`](./docs/api/emailpassword.md) | Sign-up, sign-in, and password reset |
| [`username`](./docs/api/username.md) | Unique usernames and sign-in by username, on top of `emailpassword` |
| [`phonenumber`](./docs/api/phonenumber.md) | A phone number confirmed by one-time code, sign-in by code or password, and password reset by code |
| [`magiclink`](./docs/api/magiclink.md) | Sign-in by a link sent to the user's email |
| [`emailverification`](./docs/api/emailverification.md) | Confirms a user's email address by link |
| [`oauth`](./docs/api/oauth.md) | Sign-in through an OAuth 2.0 or OpenID Connect provider such as Google or GitHub, linking provider accounts to a user, and stored provider tokens |
| [`twofactor`](./docs/api/twofactor.md) | A second factor at sign-in: an authenticator app, a code by email or text message, and recovery codes. Experimental. |
| [`webhooks`](./docs/api/webhooks.md) | Calls your own service at a hook point, such as before a sign-up, to continue, change, or reject the operation. Also sends it events, such as a new user, and tries again until it has them. Experimental. |

Behemoth also provides the following:

- Migrations come from the tables that your plugins and your own schema declare. The `behemoth` command line builds them from your application's directory and writes them to a folder for you to review. It can also apply them, with or without a folder.
- Hooks run your code before or after a user is written, or around a whole flow such as sign-up. A handler can change data, stop an operation, or react afterwards.
- Sessions live in your database or a key-value store, and the session token travels in a cookie or a header.
- Router adapters mount the routes on `net/http`, Gin, Echo, chi, or Fiber.
- Telemetry covers logs, audit events, metrics, and traces, with an adapter for OpenTelemetry.
- Rate limiting and Argon2id password hashing are on by default.

## Installation

Behemoth needs Go 1.26 or later.

```bash
go get github.com/go-behemoth/behemoth
```

Database and router adapters are separate modules, so you download only what you use:

```bash
go get github.com/go-behemoth/behemoth/storage/adapters/postgres
go get github.com/go-behemoth/behemoth/plugins/adapters/gin
```

The adapter for the standard library's `http.ServeMux` needs no other dependency, so it is part of the core module. Import it from `github.com/go-behemoth/behemoth/plugins/adapters/nethttp`.

Use the same version for every Behemoth module in your `go.mod`.

## Quick start

This quick start builds a server with email and password sign-in on PostgreSQL and `net/http`. You need Go 1.26 or later, Docker, and `openssl`.

In your code, setup takes two calls. `Prepare` collects what your plugins and schema declare, without a database. `Boot` connects those declarations to a database and a router, and returns an instance that you close when the server stops.

1. Start PostgreSQL, and set the two variables the application reads:

   ```bash
   docker run -d --name behemoth-db -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=behemoth -p 5432:5432 postgres:17
   export DATABASE_URL='postgres://postgres:postgres@localhost:5432/behemoth?sslmode=disable'
   export BEHEMOTH_SECRET=$(openssl rand -hex 32)
   ```

   `BEHEMOTH_SECRET` is the master secret, and Behemoth derives every key from it. Keep the same value as long as you keep the database: with a different one, the server refuses to start. If the server stops with `BEHEMOTH_SECRET is not set`, export the variable in the terminal that runs the server. To read the secret from a mounted file instead, or to rotate it, see [Secrets](./docs/api/secrets.md).

2. Create a module:

   ```bash
   mkdir myapp && cd myapp
   go mod init example.com/myapp
   ```

3. Put the setup in `auth/behemoth.go`. The server and the `behemoth` command line both start from this file, so a migration creates the same tables that the server reads:

   ```go
   // Package auth holds the quickstart's Behemoth setup. The server and the
   // behemoth command line both start from Prepare, so the tables a migration
   // creates are the tables the server reads.
   package auth

   import (
   	"context"
   	"database/sql"
   	"os"

   	"github.com/go-behemoth/behemoth/core"
   	"github.com/go-behemoth/behemoth/engine"
   	"github.com/go-behemoth/behemoth/migration"
   	"github.com/go-behemoth/behemoth/plugins/emailpassword"
   	"github.com/go-behemoth/behemoth/storage/adapters/postgres"
   	_ "github.com/lib/pq"
   )

   // Prepare returns what the application declares. It opens no connection.
   func Prepare() (*engine.PreparedApp, error) {
   	plugins := []core.Plugin{emailpassword.New(emailpassword.Options{})}
   	return engine.Prepare(plugins, engine.PrepareConfig{
   		Migration: migration.MigrationConfig{
   			FolderPath: "migrations",
   			Path:       migration.PathManaged, // Behemoth applies the migrations itself
   		},
   	})
   }

   // MigrationBackend opens the database the command line compares with.
   func MigrationBackend(ctx context.Context, app *engine.PreparedApp) (migration.Backend, error) {
   	db, err := OpenDB(ctx)
   	if err != nil {
   		return migration.Backend{}, err
   	}
   	return postgres.MigrationBackend(db, app.Resolver), nil
   }

   // OpenDB opens the PostgreSQL database that DATABASE_URL names.
   func OpenDB(ctx context.Context) (*sql.DB, error) {
   	db, err := sql.Open("postgres", os.Getenv("DATABASE_URL"))
   	if err != nil {
   		return nil, err
   	}
   	if err := db.PingContext(ctx); err != nil {
   		db.Close()
   		return nil, err
   	}
   	return db, nil
   }
   ```

4. Write the server in `main.go`:

   ```go
   // Command quickstart is the smallest Behemoth application: email and
   // password sign-up and sign-in on PostgreSQL and net/http.
   package main

   import (
   	"context"
   	"log"
   	"net/http"
   	"os"
   	"os/signal"
   	"syscall"
   	"time"

   	"github.com/go-behemoth/behemoth/core"
   	"github.com/go-behemoth/behemoth/crypto"
   	"github.com/go-behemoth/behemoth/engine"
   	"github.com/go-behemoth/behemoth/httpapi"
   	"github.com/go-behemoth/behemoth/plugins/adapters/nethttp"
   	"github.com/go-behemoth/behemoth/secretsource"
   	"github.com/go-behemoth/behemoth/storage/adapters/postgres"

   	"example.com/myapp/auth"
   )

   func main() {
   	ctx := context.Background()

   	// 1. Declarations: plugins and schema. No database yet.
   	app, err := auth.Prepare()
   	if err != nil {
   		log.Fatal(err)
   	}

   	// 2. Storage, bound to the resolver that Prepare derived.
   	sqlDB, err := auth.OpenDB(ctx)
   	if err != nil {
   		log.Fatal(err)
   	}
   	defer sqlDB.Close()
   	db := postgres.NewPostgresAdapter(sqlDB, app.Resolver)

   	// 3. Runtime: sessions and the routes, on your own mux.
   	mux := http.NewServeMux()
   	inst, err := engine.Boot(ctx, app, db, engine.BootConfig{
   		Crypto: crypto.Config{
   			// The master secret, read from BEHEMOTH_SECRET: 64 hex
   			// characters, from `openssl rand -hex 32`.
   			Secrets: secretsource.Variable{Name: "BEHEMOTH_SECRET"},
   		},
   		HTTP:    nethttp.New(mux),
   		Session: core.SessionConfig{ExpiresIn: 24 * time.Hour},
   		// The session token travels in a header, which curl shows.
   		Router: httpapi.RouterConfig{
   			Carrier: httpapi.TokenCarrierConfig{Delivery: httpapi.DeliveryHeader},
   		},
   	})
   	if err != nil {
   		log.Fatal(err)
   	}

   	// 4. Serve until Ctrl-C or SIGTERM. The server finishes its requests,
   	// then Close stops what Boot started.
   	stopped, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
   	server := &http.Server{Addr: ":8080", Handler: mux}
   	go func() {
   		if err := server.ListenAndServe(); err != http.ErrServerClosed {
   			log.Fatal(err)
   		}
   	}()
   	<-stopped.Done()
   	stop() // from here, a second Ctrl-C ends the process at once
   	if err := server.Shutdown(ctx); err != nil {
   		log.Print(err)
   	}
   	if err := inst.Close(ctx); err != nil {
   		log.Print(err)
   	}
   }
   ```

5. Download the modules the code imports, install the command line, and create the tables. `generate` writes the first migration to `./migrations`, and `migrate` applies it:

   ```bash
   go mod tidy
   go install github.com/go-behemoth/behemoth/cmd/behemoth@latest
   behemoth generate -confirm
   behemoth migrate -confirm
   ```

6. Run the server, and in another terminal sign up and sign in:

   ```bash
   go run .
   ```

   ```bash
   curl -X POST localhost:8080/api/auth/sign-up/email \
     -d '{"email":"ada@example.com","password":"correct horse battery"}'
   curl -i -X POST localhost:8080/api/auth/sign-in/email \
     -d '{"email":"ada@example.com","password":"correct horse battery"}'
   ```

   Sign-up answers `201 Created` with the new user. Sign-in answers `200 OK` and puts the session token in the `Set-Auth-Token` header. Your client sends the token back as `Authorization: Bearer TOKEN`, where `TOKEN` is the value of that header. Without the `Router` setting in `main.go`, the token travels in a cookie instead.

   At startup, the server writes one warning: `RateLimitConfig.Timeout` is not set. The quick start keeps the default. Before you deploy, set a timeout, as described in [Choose what happens when counting fails](./docs/api/hooks.md#choose-what-happens-when-counting-fails).

7. Stop the server with Ctrl-C. When you are done, remove the PostgreSQL container with `docker rm -f behemoth-db`.

To protect your own routes and read who is signed in, see [Sessions](./docs/api/sessions.md). To call the same flows from code, without a router, see [Email and password](./docs/api/emailpassword.md#call-the-flows-from-code).

## Examples

The [`examples`](./examples) directory holds applications you can run:

- [`examples/quickstart`](./examples/quickstart) is the quick start above.
- [`examples/cli`](./examples/cli) is a small application on PostgreSQL and `net/http` that gets its migrations from the `behemoth` command line. Its [README](./examples/cli/README.md) covers running it with Docker, changing the schema, and answering the questions that a change raises. To run it, use `docker compose up --build` in that directory.
- [`examples/init`](./examples/init) is a complete application on PostgreSQL and Gin. It shows migrations, a custom plugin, hooks, telemetry with OpenTelemetry, and sign-in with GitHub, Google, or another OpenID Connect provider.

## Supported databases

| Kind | Options |
| --- | --- |
| `database/sql` | PostgreSQL, MySQL, SQLite, SQL Server |
| Document | MongoDB |
| ORM | Bun, GORM |
| Key-value (sessions, rate limits) | Redis |

[Supported databases](./docs/api/supported-databases.md) lists the releases of each database that Behemoth supports and tests on.

Behemoth generates migrations for PostgreSQL, MySQL, SQLite, and SQL Server. MongoDB has no migrations. Its adapter creates the declared indexes with `EnsureIndexes`, and `Boot` checks them.

## Documentation

The [guides](https://go-behemoth.dev/docs) and the [reference](https://go-behemoth.dev/reference) are on the website. The reference comes from the following pages, which you can also read on GitHub:

| Page | Covers |
| --- | --- |
| [Email and password](./docs/api/emailpassword.md) | The plugin's options, routes, and hook points |
| [Username](./docs/api/username.md) | Usernames on top of email and password: the rules, sign-up, sign-in by username, and rate limits |
| [Phone number](./docs/api/phonenumber.md) | Confirming a number by one-time code, sign-in by code or password, password reset by code, and rate limits |
| [SMS and one-time codes](./docs/api/sms.md) | The SMS sender that plugins use, and the code manager |
| [Magic link](./docs/api/magiclink.md) | Sign-in by emailed link: setup, sending the link, routes, redirects, and rate limits |
| [Two-factor authentication](./docs/api/twofactor.md) | A second factor at sign-in: TOTP, codes by email or SMS, recovery codes, the lock, routes, and rate limits |
| [OAuth](./docs/api/oauth.md) | Sign-in through an OAuth 2.0 or OpenID Connect provider: providers, the callback page, linking provider accounts, the provider's tokens, routes, and rate limits |
| [Email verification](./docs/api/emailverification.md) | Confirming a user's address: when a link is sent, routes, requiring a verified email, and changing an address safely |
| [Configuration files](./docs/api/configuration-files.md) | Building the plugins from a YAML, TOML, or JSON file: the factories, how values are read, the options only code can set, and the errors |
| [The service](./docs/api/service.md) | `behemothd`, which sets up Behemoth from one configuration file: the file's sections, overriding a key with an environment variable, checking a file with or without its database, migrating the database, and serving requests. Experimental. |
| [Secrets](./docs/api/secrets.md) | The master secret that every key comes from: choosing a source, mounting it on Kubernetes or Docker Compose, rotating it, retiring a version, and OAuth client secrets |
| [Mail](./docs/api/mail.md) | The mail sender that plugins use, and waiting or background sends |
| [Post messages to a URL](./docs/api/message-posting.md) | The senders that post each email and text message as signed JSON, for a program with no code of its own to send them, and how to write the service that receives the messages |
| [Router adapters](./docs/api/routers.md) | Mounting the routes on `net/http`, Gin, Echo, chi, or Fiber, and what is specific to each |
| [Callers and permissions](./docs/api/callers.md) | Who a call runs for: reading the caller, naming your own code, authenticating another transport, and the permissions that flows require |
| [Sessions](./docs/api/sessions.md) | Session settings, how the token travels (cookie, header, body), the sign-in response, and protecting your own routes |
| [Session tokens](./docs/api/session-tokens.md) | Short-lived JWTs that tell another service who a request is from, and the published keys that the service checks them with |
| [Gateways](./docs/api/gateways.md) | Having nginx or Traefik check the session of each request, so that a service behind it reads the user from a header |
| [Service keys](./docs/api/service-keys.md) | Letting another service call Behemoth with a key of its own: its permissions, asking whether a user's session is active, and replacing a key without a restart |
| [JWT verification](./docs/api/jwt-verification.md) | Checking a JWT signed with an asymmetric key, such as a session token in another Go service: the checks, the key set cache, and the errors |
| [Outbound calls](./docs/api/outbound.md) | The client that Behemoth uses to call other services: its settings, the rules that every call follows, and how to use it in your code |
| [Hooks](./docs/api/hooks.md) | Hook points, handlers, ordering, and failure behavior |
| [Webhooks](./docs/api/webhooks.md) | Handling a hook point in a service of your own: the signed requests, the answers, how events are delivered, and what happens when the service is down |
| [Telemetry](./docs/api/telemetry.md) | Loggers, audit, metrics, tracing, and the OpenTelemetry adapter |
| [Command line](./docs/api/cli.md) | `behemoth generate` and `behemoth migrate`: setup, the launcher, the questions it asks, and the draft file. Also `behemoth secret generate`, which prints a new master secret |
| [Core tables](./docs/api/core-tables.md) | Writing Behemoth's tables from a plugin |
| [Secrets in a plugin](./docs/api/plugin-secrets.md) | Sealing or hashing a secret in a plugin, and moving or dropping it when a version of the master secret retires |
| [Background work in a plugin](./docs/api/plugin-background-work.md) | Running work in a plugin that no request waits for: how it starts and stops, and what it must handle |
| [Supported databases](./docs/api/supported-databases.md) | The releases of PostgreSQL, MySQL, SQL Server, MongoDB, Redis, and SQLite that Behemoth supports, and running the tests against another release |
| [MongoDB](./docs/api/mongodb.md) | What the server needs, and creating the indexes that a schema declares |

## Contributing

Contributions are welcome. Before you send a large pull request, open an issue to discuss the change.

To contribute a change:

1. Fork the repository, and create a branch from `dev`.
2. Format the code with `gofmt`, and follow the Go Code Review Comments.
3. Add tests for your change, and run `go test ./...`. The `tests` module and each adapter module have their own `go.mod`, so run their tests from their directories. The container suites in `tests` need Docker. CI runs every module.
4. Update the docs in `docs/` together with the code.
5. Open a pull request against `dev`.

To learn how the system works, read the [internal docs](./docs/internal).

## License

MIT. See [LICENSE.txt](./LICENSE.txt).
