# Add a database adapter

A database adapter runs Behemoth's reads and writes on one kind of database, or through one library such as GORM. It implements `behemoth.Database` in `storage.go`. For the migrations of a SQL database, also read [`migration_driver.md`](migration_driver.md).

Read `storage/adapters/postgres` for a SQL database, `storage/adapters/bun` for a library over several databases, and `storage/adapters/mongo` for a database without SQL.

## Implement `behemoth.Database`

The comments in `storage.go` are the contract. Mistakes in these points cause wrong results without an error:

- `UpdateOne` and `DeleteOne` check the expression in the write itself. Two callers can use a one-time token at the same moment, and one of them has to get `NotFound`. See [`single_row_writes.md`](../database/adapters/single_row_writes.md).
- `FindMany` and `Count` return a complete result or an error. Check `Rows.Err` after the last row, because a connection that breaks halfway looks like the end of the rows.
- `Update`, `UpdateOne`, `Delete`, and `DeleteOne` return `NotFound` when no row matches. `UpdateMany`, `DeleteMany`, and `DeleteAll` return nil. An update without changes does nothing.
- A row that matches and already has the new values counts as matched. MySQL reports it as not affected.
- `Transaction` on an adapter that is already in a transaction joins it. Hook handlers write through such an adapter. See [`transactions.md`](../database/adapters/transactions.md).
- Match operators escape their value, so that `%` in a search finds a percent sign. See [`match_operators.md`](../database/adapters/match_operators.md).

The constructor takes a `behemoth.SchemaResolver`, which maps Behemoth's table and column names to the ones in the database. Nil keeps every name.

### Use the shared helpers

`storage/adapters` has the parts that the SQL adapters share:

| Helper | What it does |
| --- | --- |
| `BuildSQLWhereClause` | turns a `clause.Expression` into SQL, with the options of the database in `ClauseOptions` |
| `MapStdSQLErrors`, `Classify` | turn an error into one of the `errs` categories |
| `ConstraintKind`, `MissingTable`, `Deadlock` | recognize a failure without knowing the driver |
| `ExpectOneRow`, `ByPrimaryKey` | check a write to one row, and find a row by its key |
| `LogQueries` | logs each statement, for the adapter's `WithLogger` |
| `KeyFinder`, `UniqueKeyName`, `CatalogQuery` | find the column of a unique key violation |

### Classify the errors

The store decides by the category of an error. A duplicate key becomes a 409, and a deadlock or a missing table has its own error. Map the driver's codes for a duplicate key, a foreign key, a missing table, and a deadlock.

Applications can also reach the database through GORM or Bun, so teach `ConstraintKind`, `MissingTable`, and `Deadlock` the new codes. For a unique key, add a `Dialect` in `storage/adapters/unique.go` with the query that reads the key's columns. [`unique_keys.md`](../database/adapters/unique_keys.md) explains how the store uses it.

### Add the checks for `Boot`

`Boot` calls these optional interfaces when the adapter has them:

- `behemoth.TransactionChecker`: refuses a deployment that has no transactions, such as a single MongoDB server
- `behemoth.ForeignKeyChecker`: refuses a database that doesn't enforce foreign keys, such as SQLite without its setting
- `engine.IndexChecker`: refuses a database without the indexes that enforce uniqueness, when no migration driver creates them

## Export an opener

An opener lets `behemothd` open the database by a name in its configuration file. Export a function that returns a `database.Opener`, as `storage/adapters/postgres/open.go` does:

1. Open one connection pool with the database driver that the program names, and set the pool's limits.
2. Ping it once. On an error, close the pool.
3. When the DSN is malformed, return an error of your own. The driver's error can quote a piece of the password. `dsn.go` in the PostgreSQL folder has the check.
4. Return the adapter and the migration backend, both on the same pool.

[`opening.md`](../database/adapters/opening.md) explains the design.

## Test the adapter

These steps run the shared test suites on the database:

1. Add `StartNAME` to `tests/testutils/test_setup.go`. It starts the database in a container, from a default image that an environment variable can replace. Pull the image through `PulledImage`.
2. Add the database to `Databases()` in `tests/testutils/databases.go`. A SQL database is a `sqlDatabase` value, and the list then has it with GORM and Bun too. Any other database is a `Database` value, as MongoDB is.
3. Add its names to `TestDatabasesListsEveryCombination`, which fails until you do.
4. In `tests/storage/database_suite_test.go`, write a `ModelManager`, which creates the tables of the suite, and a test that runs `NewDatabaseTestSuite`. Run the suite a second time with a resolver that changes the names, as `TestSQLiteAdapterWithPhysicalNames` does.
5. Add the adapter to the map in `tests/storage/broken_reads_test.go`, which breaks a connection in the middle of a read.

The store's contract test then runs on the database without another change:

```sh
cd tests
go test ./store -run 'TestStoreContract/sql/NAME'
```

`NAME` is the name in `Databases()`.

### Tests that depend on the database's name

Some tests skip a case or change a limit for a database by its name. When one of these fails on a new database, first find out whether the adapter is wrong. Add the name only for a limit of the database itself:

- `purge_concurrent_contract_test.go` and `delete_account_contract_test.go` in `tests/store`: databases that have one writer at a time, that refuse a second write at once, or that find a deadlock slowly
- `webhook_events_contract_test.go` and `secret_versions_contract_test.go` in `tests/store`: databases whose adapter runs a transaction again after a conflict, or that create a missing table at the first write
- `tests/lab/migrations.go` and `migrations_test.go`: databases that lose requests during a migration, and the number of rows for the migration under load
- `TestDeleteUserRemovesSessionsAndAccounts` and `TestSessionsChangedDuringTheirUsersDeletionStayOutOfTheCache` in `tests/store`: each has a list with one adapter for each database. Add the new database to both, because nothing fails without it.

## Register the database

The other lists that name each database are in the CI workflows, the service, and the docs:

1. Follow [Add a Go module](overview.md#add-a-go-module).
2. Add the names to the matrix in `.github/workflows/scenarios.yml`. `TestNightlyRunHasEveryComponent` fails until you do.
3. Add the images of the oldest and the newest supported release to the matrix in `.github/workflows/go.yml`.
4. If `behemothd` should offer the database, add the opener to `Databases` in `service/builtin.go`, its name to `TestOpenersFindTheirDrivers`, and an entry to `dialects` in `tests/image/image_test.go`.
5. Add the database to `docs/api/supported-databases.md`, `docs/api/cli.md`, and the README.
