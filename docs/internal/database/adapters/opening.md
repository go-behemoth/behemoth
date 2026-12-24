# Opening a database by name

This document explains how a program configured by a file opens its database: `database.Open` picks an opener by the name in the file, and the opener builds the adapter and the migration backend on one connection pool. It is step 3d of the standalone service in `docs/plans.md`. The service turns a file into the `Prepare` and `Boot` calls, and a file can't hold an open `*sql.DB`. There is no ADR: the user chose to record the decisions here.

The code lives in:

- `storage/database/open.go`: `Opener`, `OpenInput`, `Opened`, `Config`, `Pool`, and `Open`
- `internal/openbyname/openbyname.go`: `Find`, `Current`, and the DSN redaction (`Redact`, `passwordsIn`). `keyvalue.Open`, which opens a key-value storage by name, uses them too.
- `storage/adapters/postgres/open.go`: `postgres.Opener`, and `dsn.go`, which checks that a DSN is well formed
- `storage/adapters/mysql/open.go`: `mysql.Opener`, and its own `dsn.go`
- `tests/storage/open_test.go`: each opener against a real database, with lib/pq and pgx for PostgreSQL
- `tests/engine/open_test.go`: `TestOpenByNameEndToEnd`, from a YAML section to a sign-in, on both databases

## What happens

1. The program decodes the file's `database` section into a `database.Config` with `config.Decode` and `config.With(secretsource.Decode)`.
2. It calls `engine.Prepare`, which builds the resolver.
3. `database.Open` checks the config and the list of openers, reads the DSN from its secret source, and calls the opener the `adapter` key names.
4. The opener opens a `*sql.DB` with the `database/sql` driver the program named, applies the pool settings, and pings once within the context. On a failed ping it closes the pool.
5. `database.Open` sets the backend's `Close` to nil and returns the result. On an error it removes the DSN and its password from the opener's error. For a DSN that isn't well formed, the opener has already left out the driver's error.
6. The program boots on `Opened.Database`, and runs migrations on `Opened.Migration`.
7. At shutdown it calls `Instance.Close`, then `Opened.Close`.

## Decisions

### The contract has a package of its own

`storage/database` holds the contract. Its result holds a `migration.Backend`, and `migration` imports the root package, so the root package can't hold it. The plan put it in `storage/adapters`, which every adapter module imports already. It then imported `crypto` (for `Config.DSN`) and `migration`, and every adapter module, Redis and SQLite included, needed three to five more indirect requirements in its `go.mod`. In a package of its own, only the modules with an opener pay for it. `layout_test.go` puts it in row 7, may import `migration`, and is importable by `storage/adapters/*`.

### The program names the SQL driver

`postgres.Opener("pgx")` takes the name a `database/sql` driver registered. The postgres module imports no driver, as before, and the program's import of the driver registers it. The mysql module imports `github.com/go-sql-driver/mysql` for its error types, so `"mysql"` is always registered there. An opener refuses an empty name, and a name `sql.Drivers()` doesn't list, before it opens anything: `sql.Open` with an unknown name fails with a message that doesn't say to import the driver.

### A list, and no registry

The program builds `[]database.Opener` and passes it. Nothing registers itself from `init()`, as with the plugin factories (`core.PluginFactory`). `Open` checks the whole list, not only the opener it picks, so a mistake in the program shows at the first start whatever the file names.

### The file's key is `adapter`

`driver` would read as the `database/sql` driver, which only the program sets.

### The DSN is a secret source, read once

The DSN holds the database password, so the file names it by reference (`{file: ...}` or `{env: ...}`). `Open` reads it once. A rotated database password takes a restart, as any configuration change does in the service, where Kubernetes rolls the pods.

### One ping, no retry

The opener pings within the context `Open` gets, and returns the error. A database that isn't up fails the start, and the platform restarts the process. A retry loop would hide a wrong DSN behind a long wait.

### No error shows the DSN or the password

lib/pq quotes the whole of a URL that it can't parse, password included: `parse "postgres://app:PASSWORD@db:x/app": invalid port`. `Open` removes the DSN and the password for every opener, a third party's included:

- `passwordsIn` finds the password in a URL (as written and percent-decoded), in key-value pairs (`password=`, `pwd=`, quoted or not, also in a URL's query), and in MySQL's `user:PASSWORD@tcp(...)/db`.
- `Redact` replaces the DSN and each password, the longest first, so that one password inside another doesn't leave a piece of the longer one.
- An error whose text it changed is a new error that doesn't wrap the original, since the original's text still holds them. An error it didn't change is wrapped, so `errors.Is` and the category still work.

L86 in `docs/ongoing.md` records that a password of one or two characters also replaces unrelated text.

### A malformed DSN gets an error of the opener's own

**Context:** `Redact` removes a whole password that it finds in the DSN. It can't recognize a piece of one, and it finds no password in a DSN without its host. The drivers quote both. The password in these examples is `hun` and `ter2` with a special character between them, or `hunter2`:

| DSN | Driver | Its error has |
| --- | --- | --- |
| a URL with an unescaped `/`, `?`, or `#` in the password | lib/pq | `invalid port ":hun" after host` |
| a URL with an unescaped `%` | lib/pq | `invalid URL escape "%zt"` |
| a URL with a `"` or a `\` | lib/pq | the whole URL, escaped, which `Redact` doesn't match |
| a URL without its host, `postgres://app:hunter2/app` | lib/pq | `invalid port ":hunter2" after host` |
| a URL with an unescaped `@` in the password | pgx | `lookup ter2@db: no such host` |
| `password=hun ter2`, with no quotes | lib/pq and pgx | `missing "=" after "ter2"` |
| `app:hunter2/app`, or `app:hun/ter2@tcp(db)` | MySQL | `default addr for network 'app:hunter2' unknown` |

Seen on 2026-12-24 with lib/pq 1.12.3, pgx 5.13.0, and go-sql-driver/mysql 1.11.0.

**Options considered:**

- *Refuse a malformed DSN before the driver gets it.* `redis.Opener` does so. pgx connects with a `#` or a `[` in the password of a URL, and such a DSN would stop working.
- *Look for a few characters in the password.* Many of the errors are failed lookups of a host whose name is a piece of the password, and no short list of characters covers them.
- *After a failure, check that the DSN has the documented form, and leave out the driver's error when it doesn't.*

**Decision:** The third. `wellFormed` in each module's `dsn.go` accepts the documented form and nothing else, and `openError` returns a configuration error with a fixed text for any other DSN. The check is in the opener, since each database has its own syntax: a MySQL password may hold any character unescaped.

With a malformed DSN, a failure that has another cause, such as a database that is down, gets the fixed text too. The text says that the driver's error is left out. Once the DSN is corrected, a failure shows the driver's error again.

`[Limit]` A DSN with two mistakes can be well formed. `postgres://app:X@Y/app` may be the password `X@Y` with the host forgotten, and it reads as the password `X` and the host `Y`, so the error names `Y`. The same goes for `app:X@Ytcp(db)/app` in MySQL's form.

A third-party opener has to do the same for its own syntax; the comment of `Opener.Open` says so.

`TestOpenersShowNoPieceOfThePassword` in `tests/storage/open_test.go` runs such DSNs through the three drivers, and `TestWellFormed` in each module covers the forms.

### The caller closes the pool

`Boot` takes a `Database` it doesn't own, and that doesn't change. The program closes the pool with `Opened.Close` after `Instance.Close`. The backend's `Close` is nil, whatever the opener set, so that the `cli` package, which closes the backend when a command ends, can't close the pool the instance uses.

### The pool settings are data

`max_open_conns`, `max_idle_conns`, `conn_max_lifetime`, and `conn_max_idle_time`, under a `pool` key. `config.Decode` has no embedded structs, and the nested key lets `Config` and `OpenInput` share one `Pool` type. A zero keeps the default of `database/sql`. `Pool.Apply` doesn't pass a zero `MaxIdleConns` on, since `SetMaxIdleConns(0)` keeps no idle connection, where the default keeps 2. A negative value is a configuration error. Each replica has its own pool, so the limits count per replica.

## The key-value storage

`keyvalue.Open` in `storage/keyvalue/open.go` does the same for `BootConfig.KV`, from a section with the keys `adapter` and `url`. It has one opener, `redis.Opener` in `storage/adapters/redis/open.go`, tested against a real server in `tests/storage/open_redis_test.go`. What differs from the database openers:

- The section has no `pool` key. go-redis reads the pool settings from the URL's query, such as `?pool_size=20`.
- The opener sets `ContextTimeoutEnabled`, which go-redis leaves off. Without it, a call to a server that hangs lasts until the read timeout, 5 seconds by default, even when the deadline of the call's context is earlier.
- The opener refuses a URL whose password has an unescaped `/`, `?`, or `#`, and says how to encode them. `redis.ParseURL` reads `redis://:12#34@host` as port 12 of localhost, with no password. With a slash or a question mark, its error quotes a piece of the password, which `Redact` can't recognize. For the same reason, the opener leaves out the text of `net/url` errors.
- The ping can dial more than once. go-redis dials up to five times, 100 ms apart, before the ping fails.

A `rediss://` URL can't name a certificate authority, so the client checks the server against the system's authorities. On Linux, `SSL_CERT_FILE` names another file for Go to read them from.

## Not covered

- SQLite, SQL Server, MongoDB, GORM, and Bun have no opener. Each gets one when the service ships it.
- Redis Cluster and Sentinel. `redis.Opener` connects to one server.
