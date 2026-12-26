# MySQL migration driver

`storage/adapters/mysql` holds `MySQLDriver` next to `MySQLAdapter`. It targets MySQL 8.0.13 and later, the first version with expression defaults, and was probed against 8.0.36. MariaDB is not covered: its `JSON` is an alias of `LONGTEXT` and its catalog reports defaults differently.

Type mapping (`renderMySQLType`, reverse in `mysqlTypeMapping`):

| Canonical | Created as | Read back as |
| --- | --- | --- |
| `string` | `VARCHAR(n)`, 255 without a length | `string` (`CHAR` too) |
| `text` | `LONGTEXT` | `text` (all four `TEXT` sizes) |
| `int` | `INT` | `int` (`TINYINT`, `SMALLINT`, `MEDIUMINT` too) |
| `bigint` | `BIGINT` | `bigint` |
| `real` | `DOUBLE` | `real` (`FLOAT` too) |
| `numeric` | `DECIMAL(65,30)` | `numeric` |
| `bool` | `TINYINT(1)` | `bool` |
| `datetime`, `timestamp` | `DATETIME(6)` | `datetime` (`TIMESTAMP` too) |
| `uuid` | `CHAR(36)` | `string(36)` |
| `json` | `JSON` | `json` |
| `bytes`, `blob` | `LONGBLOB` | `blob` (`BINARY`/`VARBINARY` read back as `bytes`) |

`ENUM`, `SET`, `DATE`, `TIME`, `YEAR`, `BIT`, spatial types and generated columns are reported as text with an ambiguity.

How each operation is applied:

| Operation | Statement |
| --- | --- |
| create table | `CREATE TABLE` with the columns, `PRIMARY KEY (...)` and one `UNIQUE KEY` per unique column |
| add column | `ALTER TABLE ... ADD COLUMN ...`, plus `, ADD UNIQUE KEY ...` in the same statement for a unique column |
| alter column | `ALTER TABLE ... MODIFY COLUMN <full definition>`, plus `, ADD UNIQUE KEY ...` / `, DROP INDEX ...` when `PrevColumn` says uniqueness changed |
| rename column | `ALTER TABLE ... RENAME COLUMN ... TO ...` |
| drop column | `ALTER TABLE ... DROP COLUMN ...`; MySQL removes the column from its indexes |
| add / drop index | `CREATE [UNIQUE] INDEX ... ON ...` / `DROP INDEX ... ON ...` (index names are per table, so `OpDropIndex` needs its `Table`) |
| add / drop foreign key | `ALTER TABLE ... ADD CONSTRAINT ... FOREIGN KEY ...` / `ALTER TABLE ... DROP FOREIGN KEY ...` |

Every operation is one statement, and MySQL 8 runs a single DDL statement atomically. A column and its unique key therefore succeed or fail together.

## Apply order

MySQL commits each DDL statement as it runs, so the driver reports `AtomicityBestEffort` and `ApplyMigration` works in this order:

1. Plan every statement. A malformed migration fails here.
2. Create the bookkeeping tables, and look the ID up in the ledger. A recorded migration fails here.
3. Run the DDL.
4. Write the ledger row and the snapshot in one transaction.

A failure in step 3 leaves the earlier operations applied and the migration unrecorded, and the error lists them. Everything runs on one `*sql.Conn` that holds `GET_LOCK('behemoth.migration.<hash of the ledger table>', -1)`, so two migrators can't interleave. [ADR-0024](../decisions/0024-migrating-the-schema.md) has the reasons for this order and for `DATETIME(6)`.

## Design decisions

### Indexes on `TEXT` and `BLOB` columns

**Context:** MySQL can't index a `TEXT` or `BLOB` column whole; the key part needs a prefix length. The canonical `Index` has no such field, and core's own schema and the driver suite index `text` columns.

**Options considered:**

- *Fail.* The limit is visible, but `text` columns could then never be indexed or unique on MySQL.
- *Always add a prefix.* Not valid on other column types.
- *Add a prefix where the column needs one.* The builder has to know the column's type, which an `OpAddIndex` doesn't carry.

**Decision:** the third, with a fixed prefix of 255 (`keyPrefixLength`; 1020 bytes in utf8mb4, so three such columns fit InnoDB's 3072-byte key). `keyPrefixes` learns column types from the migration's own operations (create table, add, alter, and rename column) and reads `information_schema.COLUMNS` for any other column. This is why `RenderMigration` should run against the database the migration will be applied to. The introspector ignores `SUB_PART`, so the index reads back as declared. A unique key or unique index on such a column enforces uniqueness of the first 255 characters only. Changing an indexed column to `text` fails with MySQL's error 1170; drop the index first.

**Revisit if:** `schema.Index` gains per-column lengths.

### Unique columns are named unique keys

**Context:** MySQL has no unique constraint apart from a unique index, so `Column.Unique` and a declared `Index{Unique: true}` on one column are the same kind of object live. The introspector has to tell them apart, and `OpAlterColumn` has to drop the key of a column that stops being unique.

**Options considered:**

- *Inline `UNIQUE`.* MySQL names the key after the column, or `<column>_2` when that name is taken, so the name can't be predicted.
- *A named key, `<table>_<column>_key`.* The same convention as the Postgres driver.

**Decision:** the named key (`uniqueKeyName`, from physical names). A name over 64 characters, which MySQL rejects, is cut and ends in a hash of the full name. `classifyKeys` reads a single-column unique key as `Column.Unique` when it has that name or the column's own name (what an inline `UNIQUE` on an existing table produced); any other unique key is an `Index`. `MODIFY COLUMN` never mentions uniqueness, so an alter without `PrevColumn` leaves it alone, as on Postgres.

### Adding a `NOT NULL` column without a default

**Context:** Postgres and SQLite reject adding such a column to a table with rows, and the driver suite expects that. MySQL fills the rows with the type's implicit value (`''`, `0`) instead, even in strict mode (observed).

**Options considered:** let MySQL fill the rows; or check for rows first.

**Decision:** `ApplyMigration` runs `SELECT 1 FROM <table> LIMIT 1` right before the statement and fails when a row exists (`emptyTableGuard`). The check is not a statement, so the rendered script doesn't contain it: someone running the script by hand gets MySQL's behavior.

### The index MySQL creates for a foreign key

**Context:** InnoDB needs an index on a foreign key's columns. When none starts with them, `ADD CONSTRAINT` creates one named after the constraint (after the first column for an unnamed constraint), and `DROP FOREIGN KEY` leaves it behind.

**Decision:** the introspector leaves that index out (`classifyKeys`: non-unique, on exactly the key's columns, named after the key or its first column), so it never shows as an extra live index. `OpDropForeignKey` drops the constraint only: the operation can't tell an index MySQL created from one the application declared under the same name. Once the key is gone the index is reported like any other index.
