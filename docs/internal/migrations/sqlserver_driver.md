# SQL Server migration driver

`storage/adapters/sqlserver` holds `SQLServerDriver` next to `SQLServerAdapter`. It was probed against SQL Server 2019 and uses nothing newer than 2016 (filtered indexes, `THROW`, `DATETIMEOFFSET`). It works in the connection's default schema (`SCHEMA_NAME()`).

DDL is transactional, so the driver reports `AtomicityFull` and applies like Postgres: one transaction holding `sp_getapplock` (`@LockOwner = 'Transaction'`, keyed on the ledger table) around the operations, the ledger insert and the snapshot write.

Type mapping (`renderSQLServerType`, reverse in `mapSQLServerType`):

| Canonical | Created as | Read back as |
| --- | --- | --- |
| `string` | `NVARCHAR(n)`, 255 without a length, `MAX` above 4000 | `string` (`VARCHAR`, `CHAR`, `NCHAR` too) |
| `text` | `NVARCHAR(MAX)` | `text` (`VARCHAR(MAX)`, `TEXT`, `NTEXT` too) |
| `int` | `INT` | `int` (`SMALLINT`, `TINYINT` too) |
| `bigint` | `BIGINT` | `bigint` |
| `real` | `FLOAT` | `real` (`REAL` too) |
| `numeric` | `DECIMAL(38,10)` | `numeric` (`NUMERIC`, `MONEY`, `SMALLMONEY` too) |
| `bool` | `BIT` | `bool` |
| `datetime` | `DATETIME2(6)` | `datetime` (`DATETIME`, `SMALLDATETIME` too) |
| `timestamp` | `DATETIMEOFFSET(6)` | `timestamp` |
| `uuid` | `NCHAR(36)` | `string(36)`; a live `UNIQUEIDENTIFIER` reads back as `uuid` |
| `json` | `NVARCHAR(MAX)` | `text` |
| `bytes`, `blob` | `VARBINARY(MAX)` | `blob` (`BINARY(n)`/`VARBINARY(n)` read back as `bytes`) |

`sys.columns.max_length` counts bytes, so an `NVARCHAR`/`NCHAR` length is half of it. `DATE`, `TIME`, `XML`, `rowversion`, `sql_variant`, spatial types and computed columns are reported as text with an ambiguity.

How each operation is applied:

| Operation | Statements |
| --- | --- |
| create table | `CREATE TABLE` with the columns and `PRIMARY KEY (...)`, then one `CREATE UNIQUE INDEX` per unique column |
| add column | `ALTER TABLE ... ADD ...`, then the unique index for a unique column. SQL Server itself rejects a `NOT NULL` column without a default on a table with rows. |
| alter column | drop the default constraint; if type, length or nullability differ from the live column: drop the indexes on the column, `ALTER COLUMN`, create them again; add the default; add or drop the column's unique index when `PrevColumn` says uniqueness changed. A change of `AutoInc` rebuilds the table instead. |
| rename column | `EXEC sp_rename ..., 'COLUMN'`; filtered indexes on the column are dropped before and created after; the column's unique index is renamed with it |
| drop column | drop its default constraint and every index it is part of, then `DROP COLUMN` |
| add / drop index | `CREATE [UNIQUE] INDEX ... [WHERE ...]` / `DROP INDEX ... ON ...` |
| add / drop foreign key | `ALTER TABLE ... ADD CONSTRAINT ... FOREIGN KEY ... ON DELETE ...` / `DROP CONSTRAINT`. `restrict` is written `NO ACTION`: T-SQL has no `RESTRICT`. |

Observed behavior behind that table (probe, SQL Server 2019): `ALTER COLUMN` accepts a widening or a nullability change on an indexed column with a default, and fails for a type change (`The index ... is dependent on column`); `DROP COLUMN` fails for a column with a default or an index; `sp_rename` fails for a column a filtered index names in its predicate; a unique index treats NULLs as equal; an index on `NVARCHAR(MAX)` is rejected (error 1919).

## What an operation reads

An operation reads the catalog while it is applied, inside the migration's transaction, so it sees what the operations before it did (`readTable`, `liveIndexes`, `nullableColumns`, `dropDefault`). `RenderMigration` applies `Up` in a transaction that is always rolled back and prints the statements that ran. It takes schema locks on the tables involved for that time, and has to run against the database that the migration will be applied to.

`Column.Unique` is a unique index named `<table>_<column>_key` (`uniqueKeyName`). Every unique index gets `WHERE c IS NOT NULL` for each nullable key column (`indexSQL`), so any number of rows can hold a NULL. The introspector accepts exactly that filter (`isNullFilter`). An index with any other filter, or with included columns, can't be expressed and is left out.

[ADR-0024](../decisions/0024-migrating-the-schema.md) has the reasons for both, and for storing a `uuid` as `NCHAR(36)`.

## Limits of `MAX` types

`text`, `json`, `bytes`, and `blob` columns are `MAX` types, which SQL Server can't index, make unique or use in a key at all; there is no prefix index as on MySQL. Give such a column the override `Overrides["sqlserver"].Type = string` (with a `Length`) when it has to be indexed. The driver suite does this for the text columns it indexes (`indexableText`).

## Design decisions

### An auto-increment change rebuilds the table

**Context:** `IDENTITY` can't be added or removed with `ALTER COLUMN`, and the driver contract requires both, keeping existing values.

**Options considered:**

- *Swap the column* (add a new one, copy, drop the old, rename). Values can't be copied *into* an identity column with `UPDATE`, and the column is usually the primary key that other tables reference.
- *`ALTER TABLE ... SWITCH`* into a twin table. Metadata-only, but it needs identical indexes and constraints on both sides and fails for tables that foreign keys reference.
- *Rebuild:* create a new table, copy the rows, drop the old one, rename.

**Decision:** rebuild (`rebuildTable`), in the migration's transaction. The altered column is rendered from its declaration. Every other column is recreated from the catalog in native terms (`liveColumn.nativeDefinition`: type with length, precision, or scale, collation when it isn't the database's, identity seed and increment, nullability, default), so a `VARCHAR` or `MONEY` column stays what it was. The primary key, the indexes, the table's foreign keys and the foreign keys other tables hold on it are dropped and created again, with their `ON DELETE` and `ON UPDATE` actions. The rebuild refuses, changing nothing, when the table has something it can't carry over: a check constraint, a trigger, a computed or `rowversion` column, or an index the introspector can't express. Constraint names SQL Server generated (primary key, defaults) change.

**Revisit if:** check constraints come back into the canonical model.
