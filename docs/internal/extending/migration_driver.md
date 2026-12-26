# Add a migration driver

A migration driver lets Behemoth create and change the tables on one kind of SQL database. It runs migrations, writes them as scripts, and reads the live schema. [`overview.md`](../migrations/overview.md) explains the engine that calls it, and [`mysql_driver.md`](../migrations/mysql_driver.md) and [`sqlserver_driver.md`](../migrations/sqlserver_driver.md) describe two of the drivers.

Use the driver of the closest database as the model: `storage/adapters/postgres` if the database can roll back a `CREATE TABLE`, and `storage/adapters/mysql` if it can't. For MongoDB, read [`mongo_migration_driver.md`](../database/adapters/mongo_migration_driver.md).

## Probe the database first

Databases differ in how they store a type, a default, and an implicit index. Create a table with one column for each case, read the catalog, and record what you see. [Guidance for a new driver](../migrations/column_comparison.md#guidance-for-a-new-driver) has the checklist.

## Implement the interfaces

One type usually has all the methods. The interfaces are in `migration/driver.go` and `migration/types.go`:

| Interface | Methods | Needed for |
| --- | --- | --- |
| `SchemaDriver` | `ApplyMigration`, `RecordBaseline`, `AtomicityLevel` | applying migrations |
| `SchemaIntrospector` | `TableExists`, `Introspect` | reading the live schema |
| `ColumnNormalizer` | `NormalizeColumn` | comparing a declared column with a live one |
| `MigrationRenderer` | `RenderMigration`, `FileExtension` | writing a script next to the migration file |
| `MigrationWaiter` | `WaitForMigration` | waiting for another run |

The methods follow these rules:

- `ApplyMigration` writes the ledger entry and the snapshot in one transaction. If the database can roll back schema changes, they belong to the same transaction, and `AtomicityLevel` returns `AtomicityFull`. Otherwise it returns `AtomicityBestEffort`.
- `ApplyMigration` holds a lock for the ledger table, so that two replicas don't apply the same migration. A driver without `AtomicityFull` also needs `WaitForMigration`, which waits for that lock. Without it, a second run can mistake a half-applied migration for a damaged database.
- `RecordBaseline` writes the same two records and changes no table.
- `RenderMigration` and `ApplyMigration` build their statements with the same code.
- `NormalizeColumn` returns a column as `Introspect` would report it. It repeats only what the driver's own statements do. [Contract for implementers](../migrations/column_comparison.md#contract-for-implementers) has the rules.
- Every method takes Behemoth's table and column names, and maps them with the resolver.

Give the driver a `DriverName` constant. A column can declare another type or default for one database under this name, in `schema.Column.Overrides`.

Name a unique key with `adapters.UniqueKeyName`. The adapter reads the column of a conflict from that name.

## Export the backend

Add a `MigrationBackend` function that returns a `migration.Backend` with the introspector, the renderer, the driver, and the adapter. The driver and the adapter must have the same resolver, or they look for the ledger under different names.

## Test the driver

`tests/storage/migrations` has a suite for every driver:

1. Write a `DriverTestManager`, which reads and seeds the database without the driver.
2. Add a test to `migration_driver_test.go` that calls `RunDriverTests`. Copy the subtests of `TestPostgreSQLDriver`, which cover the ledger, the backend, a run without a migration folder, and two runs at once. Copy `ScriptWentStale` from `TestMySQLDriver` if a script depends on the state of the database.
3. Write the four normalizer tests that [Contract for implementers](../migrations/column_comparison.md#contract-for-implementers) lists.

The scenario tests migrate a database under load. If requests fail while a migration runs, record it in the driver's page.

## Update the docs

The docs describe each driver in three places:

1. Add a page for the driver to `docs/internal/migrations/`, with the probe table and how each operation maps to statements.
2. Add the driver's rules to [Current rules](../migrations/column_comparison.md#current-rules).
3. Add the database to `docs/api/cli.md`.

[`database.md`](database.md) has the steps for the adapter that the driver belongs to.
