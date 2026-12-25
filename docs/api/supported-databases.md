# Supported databases

This page lists the database releases Behemoth supports, the releases its tests run against, and what the adapters need from each database.

## Supported releases

Behemoth supports a release while its maker publishes security fixes for it. When the maker ends support for a release, Behemoth can stop supporting it in the next minor version, and the [changelog](../../CHANGELOG.md) says so.

| Database | Minimum release | Tested on | Notes |
| --- | --- | --- | --- |
| PostgreSQL | 15 | 15, 18 | The migration driver and the adapter also pass the tests on 13 and 14. Releases before 13 are not supported: UUID columns default to `gen_random_uuid()`, which is built in from 13. |
| MySQL | 8.4 | 8.4, 9 | The tests also pass on 8.0, whose maker ended support in April 2026. MariaDB is not supported. |
| SQL Server | 2019 | 2019, 2022 | The adapter uses nothing newer than SQL Server 2016. Releases before 2019 are not tested. |
| MongoDB | 7.0 | 7.0 | The tests also pass on 6.0. A replica set is required. See [MongoDB](./mongodb.md). |
| Redis | 6.2 | 6.2, 7.2, 8 | The adapter uses `GET`, `SET` with an expiry, `DEL`, and `HMGET`, and runs Lua scripts for the rate-limit counters and the session cache. `redis.Opener` also sends `PING`. A Redis user that an ACL restricts needs the scripting commands. |
| SQLite | 3.53 | 3.53, 3.55 | The SQLite library comes with the driver. See [SQLite](#sqlite). |

"Tested on" lists the releases the full suite of storage and store tests ran on without a failure. The releases between a minimum and a tested release are supported but not tested one by one.

## Open a database by name

A program configured by a file can open PostgreSQL or MySQL by the name the file gives, with `database.Open` and the opener of the adapter module: `postgres.Opener` or `mysql.Opener`. See [Open the database](configuration-files.md#open-the-database). For the other databases, your program opens the connection and builds the adapter itself.

## SQLite

SQLite has no server to install. The SQLite adapter uses the `github.com/mattn/go-sqlite3` driver, which compiles the SQLite library into your program. The adapter requires a driver release whose library has the security fixes of SQLite 3.53, so the SQLite version your program runs is the one that driver release carries, or a later one if your `go.mod` requires it.

The driver needs cgo. Build with a C compiler installed and `CGO_ENABLED=1`.

### Foreign keys

SQLite starts every connection with foreign keys off, and Behemoth's tables declare them. Without them, a sign-in that races the deletion of its user can leave a session for a user that no longer exists. `Boot` therefore refuses a SQLite database that does not enforce foreign keys, and the error says how to switch them on. This applies to the SQLite adapter, and to the Bun and GORM adapters on SQLite.

Open the database with foreign keys on, in the DSN, so that every connection of the pool has them:

```go
db, err := sql.Open("sqlite3", "file:app.db?_foreign_keys=on") // github.com/mattn/go-sqlite3
```

With `modernc.org/sqlite`, the DSN parameter is `_pragma=foreign_keys(1)`. A `PRAGMA foreign_keys = ON` that you run yourself covers only the connection it ran on.

To start without them, set `BootConfig.AllowUnenforcedForeignKeys`. `Boot` then logs a warning. Use it for a throwaway database, not for one that holds users.

### Transactions at the same moment

Open the database with `_txlock=immediate` as well:

```go
db, err := sql.Open("sqlite3", "file:app.db?_foreign_keys=on&_txlock=immediate")
```

Some transactions read before they write, such as the one that deletes a user. Without the setting, two transactions at the same moment can fail with "database is locked", and the client gets a `500`. With it, the second one waits for the first, for up to 5 seconds.

`modernc.org/sqlite` takes the same parameter. It doesn't wait by default, so add `_pragma=busy_timeout(5000)`.

## MySQL

### Unique text and binary columns

MySQL indexes only the first 255 characters of a `schema.ColTypeText` column, and the first 255 bytes of a `schema.ColTypeBytes` or `schema.ColTypeBlob` column. If you declare such a column `Unique`, or put it in a unique index, two values with the same beginning count as duplicates, even when they differ later. The second write fails.

To compare whole values, declare the column as `schema.ColTypeString` with a `Length`. MySQL accepts a unique string column of up to 768 characters.

### Rename a unique column

When you rename a column declared `Unique`, its index keeps the old name. The column stays unique, but later runs look for the index under its new name:

- A migration that makes the column not unique fails with "Can't DROP 'crates_code_key'; check that column/key exists" (error 1091). `migrate` then stops at this migration on every run.
- With `migration.PathGenerateOnly`, `generate` plans a second index for the column.

To prevent both, rename the index in each database after you rename the column. For a column of the table `crates` that you renamed from `sku` to `code`, run this statement:

```sql
ALTER TABLE crates RENAME INDEX crates_sku_key TO crates_code_key;
```

If a migration already failed this way, run the statement, then run `migrate` again.

A table that you created yourself with an inline `UNIQUE` can fail with the same error, because MySQL names that index after the column. Rename the index from the column's name to the name in the error.

### Migrations that fail partway

MySQL can't undo the statements that already ran. See [Repair a MySQL migration that stopped partway](cli.md#repair-a-mysql-migration-that-stopped-partway).

## SQL Server

### Text, JSON, and binary columns in an index

SQL Server can't index a column of type `schema.ColTypeText`, `schema.ColTypeJson`, `schema.ColTypeBytes`, or `schema.ColTypeBlob`. If you declare one `Unique`, or put it in an index or a key, `generate` fails with error 1919.

Declare the column as `schema.ColTypeString` with a `Length` of 850 or less. An index entry holds 1,700 bytes, and SQL Server refuses a longer value when you write it.

To keep the column a text column on the other databases, change its type for SQL Server only. The other databases ignore `Length` on a text column:

```go
schema.Column{
	Name: "note", Type: schema.ColTypeText, Length: 850, Unique: true,
	Overrides: map[string]schema.ColumnOverride{
		"sqlserver": {Type: schema.ColTypeString},
	},
}
```

### Foreign keys to a nullable column

On SQL Server, a foreign key can't reference a column that is both `Nullable` and `Unique`. `generate` fails with error 1776. Behemoth leaves rows without a value out of that column's index, so that several rows can have none. SQL Server doesn't accept such an index as the target of a foreign key.

Reference the table's primary key, or make the column not nullable.

## Run the tests against another release

The container suites in `tests/` start the minimum release of each database. Set an environment variable to start another release. These are the newest releases:

```bash
BEHEMOTH_TEST_POSTGRES_IMAGE=postgres:18 \
BEHEMOTH_TEST_MYSQL_IMAGE=mysql:9 \
BEHEMOTH_TEST_MONGO_IMAGE=mongo:8 \
BEHEMOTH_TEST_MSSQL_IMAGE=mcr.microsoft.com/mssql/server:2025-latest \
BEHEMOTH_TEST_REDIS_IMAGE=redis:8-alpine \
  go test ./storage/... ./store/...
```

Each variable takes a container image name and tag. A variable you leave out keeps the minimum release. MongoDB 8 does not start on Linux 6.19 to 7.0.13, which includes the 7.0 kernels of Ubuntu ([SERVER-121912](https://jira.mongodb.org/browse/SERVER-121912)).
