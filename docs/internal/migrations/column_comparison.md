# Column comparison

This page defines when a declared column and a live (or previously recorded) column are the same and, when they aren't, whether altering one into the other is **narrowing**. Planning uses both answers. A match produces nothing, a widening difference an automatic `OpAlterColumn`, and a narrowing one a confirmation issue.

## The problem normalization solves

A driver's DDL can't always preserve every distinction a declaration makes, and the introspector can only report what the database stored. A column that the driver created can therefore read back differently from its declaration:

| Declared | Created as | Read back as |
| --- | --- | --- |
| `uuid`, `bytes` (SQLite) | `BLOB` | `blob` |
| `json` (SQLite) | `TEXT` | `text` |
| `blob` (Postgres) | `BYTEA` | `bytes` |
| `bytes` (MySQL) | `LONGBLOB` | `blob` |
| `uuid` (MySQL, SQL Server) | `CHAR(36)` / `NCHAR(36)` | `string(36)` |
| `json` (SQL Server) | `NVARCHAR(MAX)` | `text` |
| `bytes` (SQL Server) | `VARBINARY(MAX)` | `blob` |
| `string` longer than 4000 (SQL Server) | `NVARCHAR(MAX)` | `text` |
| `timestamp` (MySQL) | `DATETIME(6)` | `datetime` |
| `string`, no length (all) | `VARCHAR(255)` | `string(255)` |
| `text` with a `Length` (all) | `TEXT` (`LONGTEXT` on MySQL) | `text`, no length |
| `bigint` + `AutoInc` (SQLite) | `INTEGER PRIMARY KEY AUTOINCREMENT` | `integer` |
| primary key declared nullable / unique (all) | `NOT NULL`, no separate `UNIQUE` | not nullable, not unique |
| default `-1` on an integer (Postgres) | `'-1'::integer` | literal `-1` only if parsed with the column type in mind |

Without normalization, every such column differs on every run, and the planner proposes changing it into what it already is. On SQLite, that is a table rebuild.

## `ColumnNormalizer`

```go
type ColumnNormalizer interface {
	// NormalizeColumn returns col as Introspect would report it after the
	// driver created it in table (canonical name).
	NormalizeColumn(table string, col schema.Column) schema.Column
}
```

It is an optional capability of the `SchemaIntrospector`, discovered by type assertion. The question it answers is *"if I create this declared column and read it back, what do I get?"*: the same lossy mapping the DDL performs, applied in advance.

### Where core applies it

Core applies normalization in these places:

- Equality in `RunIntrospection` (the generate-only path, and the managed path's baseline): `diffColumns` compares `normalize(declared)` against the live column.
- Rename matching (`matchRenameCandidates`): structural signatures compare the normalized declaration, so a renamed blob column still pairs with its live bytes counterpart.
- Narrowing: every finding with both sides carries `ColumnFinding.Normalized`, and the planner judges narrowing on it (see below).

Snapshot diffs (`RunIntrospectionFromSnapshotDiff`, the managed path after the baseline) don't use it. Both sides are declarations there, so there is nothing to normalize, and `nil` is passed.

Normalization decides only whether something changed. Findings always carry the original declaration in `ColumnFinding.Declared`, and every operation (`OpAddColumn`, `OpAlterColumn`, rename) is built from it, so the renderer receives what was declared.

### Baseline recording

A baseline (the managed path, with existing tables) records tables into the snapshot that every later snapshot diff compares declarations against. For a column that matched, the baseline records the declaration and not the live column. The two are equal only after normalization, and recording the live shape (for example `bytes` for a declared `blob`) would make the column differ on every run after the baseline. Columns that differ, and undeclared live columns, are recorded as found live.

### Contract for implementers

An implementation follows these rules:

- Replay what the renderer does, and nothing else. Every rule must correspond to something the driver's own DDL does. A rule that only makes a comparison pass hides real changes.
- Share code with the introspector wherever both sides go through the same transformation. For defaults, the normalizer runs the declared default through the driver's renderer and then through the parser that the introspector uses (`pgDefaultFromStored`, `sqliteDefaultFromStored`), so the two can't drift apart.
- Apply the driver's own override first (`Overrides[driver].Type`, `.AutoInc`, `.Default`), as the renderer does, and drop other drivers' overrides, which never reach this database.
- Leave names alone (`Name`, `PhysicalName`). Name mapping is the resolver's job.
- Change it together with the renderer. `NormalizeColumn` lives in the introspector file next to the reverse type mapping, and its comment lists the renderer functions it mirrors.
- Write the tests that every driver must have:
  1. unit tests for each rule, including other drivers' overrides being ignored and an already-normal column passing through unchanged;
  2. an integration test that creates one column per rule through the driver and expects every column to match after `RunIntrospection`;
  3. the same test with the normalizer hidden (`struct{ migration.SchemaIntrospector }{driver}`), which expects every column to differ and so proves that the normalizer makes them match;
  4. a "real changes still differ" test: a different length, type, or nullability is still reported.

### Current rules

**Postgres** (`storage/adapters/postgres/introspector.go`):

| Rule | Because the DDL... |
| --- | --- |
| `Overrides["postgres"].Type` / `.AutoInc` replace the declared ones | renders the override |
| string without a length -> length 255 | renders `VARCHAR(255)` |
| `blob` -> `bytes` | renders both as `BYTEA` |
| every type except `string` -> length 0 | only `VARCHAR` carries a length |
| primary key -> not nullable, not unique | renders `NOT NULL`; the key implies uniqueness |
| default -> `pgDefaultFromStored(renderDefaultExpr(col))`, none on an identity column | see [`defaults.md`](defaults.md) |

**SQLite** (`storage/adapters/sqlite/introspector.go`):

| Rule | Because the DDL... |
| --- | --- |
| `Overrides["sqlite"].Type` / `.AutoInc` replace the declared ones | renders the override |
| `uuid`, `bytes` -> `blob`; `json` -> `text` | renders `BLOB` and `TEXT` |
| string without a length -> length 255 | renders `VARCHAR(255)` |
| every type except `string` -> length 0 | only `VARCHAR` carries a length |
| `AutoInc` -> `integer` | `AUTOINCREMENT` is only valid on `INTEGER PRIMARY KEY` |
| primary key -> not nullable, not unique | renders `NOT NULL`, or the column is a rowid alias (never NULL) |
| default -> `sqliteDefaultFromStored(storedDefault(col))` | see [`defaults.md`](defaults.md) |

**MySQL** (`storage/adapters/mysql/introspector.go`):

| Rule | Because the DDL... |
| --- | --- |
| `Overrides["mysql"].Type` / `.AutoInc` replace the declared ones | renders the override |
| `uuid` -> `string`, length 36 | renders `CHAR(36)` |
| `timestamp` -> `datetime` | renders `DATETIME(6)` for both |
| `bytes` -> `blob` | renders `LONGBLOB` for both |
| string without a length -> length 255 | renders `VARCHAR(255)` |
| every type except `string` -> length 0 | only `CHAR`/`VARCHAR` carry a length |
| primary key -> not nullable, not unique | renders `NOT NULL`; the key implies uniqueness |
| default -> `mysqlDefaultFromStored(storedDefault(col))`, none on an `AUTO_INCREMENT` column | see [`defaults.md`](defaults.md) |

`boolean` needs no rule: it is rendered as `TINYINT(1)`, and the introspector reads `tinyint(1)` back as `boolean` (any other `TINYINT` is an integer).

**SQL Server** (`storage/adapters/sqlserver/introspector.go`):

| Rule | Because the DDL... |
| --- | --- |
| `Overrides["sqlserver"].Type` / `.AutoInc` replace the declared ones | renders the override |
| `uuid` -> `string`, length 36 | renders `NCHAR(36)` |
| `json` -> `text` | renders `NVARCHAR(MAX)` |
| `bytes` -> `blob` | renders `VARBINARY(MAX)` for both |
| string without a length -> length 255; longer than 4000 -> `text` | renders `NVARCHAR(255)`; `NVARCHAR(n)` stops at 4000, so `NVARCHAR(MAX)` |
| every type except `string` -> length 0 | only character types carry a length |
| primary key -> not nullable, not unique; `AutoInc` -> not nullable | renders `NOT NULL`; an identity column can't be `NULL` |
| default -> `sqlServerDefaultFromStored(renderDefaultExpr(col))`, none on an identity column | see [`defaults.md`](defaults.md) |

`datetime` and `timestamp` need no rule here: they are `DATETIME2(6)` and `DATETIMEOFFSET(6)`, which read back as themselves.

## Equality: `columnsEqual`

| Field | Compared | Notes |
| --- | --- | --- |
| `Name` | yes | Live physical names are mapped back to canonical before comparing. |
| `Type`, `Length` | yes | After normalization. |
| `Nullable`, `PrimaryKey`, `Unique` | yes | After normalization. |
| `AutoInc` | yes | |
| `Default` (+ override `Default`s) | yes | `defaultsEqual`, see [`defaults.md`](defaults.md). |
| other `Overrides` fields | no | `Type`/`AutoInc` overrides are already folded in by normalization. |
| `Check` | no | Removed from the model; see [`constraints.md`](constraints.md). |

Findings are produced in declaration order (then live order for extras), never map-iteration order, for columns, indexes, and foreign keys alike. Baselines are regenerated and compared against the confirmed file (`migrationsEqual`), so a random order would read as "the live schema changed".

## Narrowing: `isNarrowingChange(live, declared)`

`declared` is the normalized declaration (`ColumnFinding.Normalized`), so both sides use the database's terms. A change is narrowing, raised as a `PlanIssue` (*Apply alter* or *Leave as-is*), when any of these holds. Otherwise it is planned as an automatic `OpAlterColumn`:

| Change | Narrowing | Why |
| --- | --- | --- |
| any type change | yes | Whether existing values convert depends on the data, which planning never reads, including usually-safe changes (integer -> bigint, string -> text). A type the driver stores identically (uuid in SQLite's `BLOB`) is not a change, because the comparison is normalized. |
| nullable -> `NOT NULL` | yes | Existing NULLs are rejected. |
| `NOT NULL` -> nullable | no | |
| length shrinks | yes | Longer values are rejected or truncated. |
| length grows | no | |
| auto-increment added | yes | A new generator can hand out values that already exist (drivers start it past the existing maximum, but the change still alters how ids are produced). |
| auto-increment removed | yes | Every insert that leaves the column out breaks. |
| default added or changed | no | A default only applies to future inserts, never to existing rows. |
| default removed | yes | Inserts relying on it start failing (or storing NULL). |

A new default on a column that also becomes `NOT NULL` is narrowing through the nullability rule. The existing rows are at risk, and the default never fills them.

### Applying an auto-increment change

An `OpAlterColumn` that changes `AutoInc` has to change it in the database, otherwise the column differs again on the next run. Drivers act only when `PrevColumn` says `AutoInc` changed:

- Postgres: *adding* runs `DROP DEFAULT` (an identity and a default can't coexist), `ADD GENERATED BY DEFAULT AS IDENTITY`, then `setval(pg_get_serial_sequence(table, column), COALESCE(MAX(column), 0) + 1, false)` so the sequence starts past existing values. *Removing* runs `DROP IDENTITY IF EXISTS`, emitted before the default clause, since Postgres rejects `SET/DROP DEFAULT` on an identity column. A legacy `serial` column loses its `nextval()` default through the ordinary default clause. Adding to a non-integer column is rejected.
- SQLite: the alter is a table rebuild that re-renders the column, so `AUTOINCREMENT` follows the declaration; the rebuild preserves `sqlite_sequence`, so ids continue past the existing maximum. `AUTOINCREMENT` is only valid on a lone `INTEGER PRIMARY KEY`. Removing it from a rowid alias still lets SQLite assign rowids (possibly reusing them).
- MySQL: every alter is a `MODIFY COLUMN` that restates the whole column, so `AUTO_INCREMENT` follows the declaration whether or not `PrevColumn` is set. Added to a populated column, MySQL continues past the largest existing value on its own (observed: ids 3 and 7, next insert 8). The column must be a key, which MySQL reports itself; a non-integer column is rejected by the driver.
- SQL Server: `IDENTITY` can't be added to or removed from a column in place. The driver compares the live column with the declaration and, when `AutoInc` differs, rebuilds the table (`rebuildTable`, see [`sqlserver_driver.md`](sqlserver_driver.md)). Rows are copied with `IDENTITY_INSERT ON`, which moves a new identity past the largest copied value (observed: ids 3 and 7, next insert 8).

## Guidance for a new driver

[`../extending/migration_driver.md`](../extending/migration_driver.md) has the steps for a new driver. This section covers the comparison of columns.

Probe the database before you write a rule. Every storage rule above was observed on the real database, with a throwaway container or in-memory instance, a probe table with one column per case, and the catalog query the introspector uses. A new driver starts the same way and records its probe table in this document. The points below say what to probe for. Don't rely on them as facts.

Checklist:

1. Types: list every canonical type the renderer collapses, and every type the database stores differently from how it was written; each becomes a normalization rule.
2. Lengths: which types carry one, what a length-less string becomes.
3. Keys: whether primary keys are implicitly `NOT NULL` / unique, and how the catalog reports it.
4. Auto-increment: how it is declared, how the catalog reports it, whether it can be added or removed in place, and how to start it past existing values.
5. Defaults: the catalog's stored form for literals (quoting, casts, negatives, booleans), keywords, functions, and parenthesized expressions; share one parser between `Introspect` and `NormalizeColumn`.
6. Tests: the four tests in [Contract for implementers](#contract-for-implementers), plus a defaults round-trip test like `DefaultsMatch`.

Points to probe per database (expected, unverified):

- MongoDB / other document stores: no DDL-level defaults or auto-increment, and no enforced lengths. The driver's `NormalizeColumn` clears `Default`, `AutoInc`, and `Length` (whatever the database doesn't store), so those fields always compare equal; core needs no special case. Row consistency is the application's concern there (see [`constraints.md`](constraints.md) for validation).
  MongoDB has no driver yet. Its indexes are created by the adapter's `EnsureIndexes` and checked at `Boot`. [`../database/adapters/mongo_indexes.md`](../database/adapters/mongo_indexes.md) records what was probed about indexes on MongoDB 6.0. [`../database/adapters/mongo_migration_driver.md`](../database/adapters/mongo_migration_driver.md) describes how each operation maps, what the introspector can and can't report, and what to reuse from the adapter.

## Invariants

These invariants hold:

- Normalization decides only whether something changed. Every operation is built from the original declaration, so the renderer receives what was declared.
- A rule of `NormalizeColumn` corresponds to something that the driver's own DDL does. A rule that only makes a comparison pass hides real changes.
- A baseline records a matching column as declared. The live shape would make the column differ on every later run.
