# Generation

This stage generates the migration, an object with an ordered list of schema operations.

## Steps

Generation runs these steps:

1. Build the dependency graph with structural and explicit edges, and sort it topologically.
2. Build the reverse operation for each schema operation.
3. Compute the next migration ID and create the object.

## The name of a migration

A file is named `<ID>_<Name>`. The ID is a number and the only identity. The name is derived from the operations, such as `add_column_users_plan` (`migrationName` in `naming.go`), and the baseline is always named `baseline`. [ADR-0024](../decisions/0024-migrating-the-schema.md) has the rules and the reasons.

## The dependency graph

Structural edges follow these rules:

- Rule 1: Any operation targeting table T depends on T's own `OpCreateTable`, if T is created within this same `ResolvedOperationSet`.
- Rule 2: `OpAddForeignKey` depends on its `RefTable`'s `OpCreateTable`, if `RefTable` is created within this same set.
- Rule 3: `OpDropForeignKey` must precede its `RefTable`'s `OpDropTable`, if both exist within this same set.
- Rule 4: Explicitly declared dependencies in `SchemaOperation.DependsOn` are added.
- Rule 5: Explicitly declared dependencies in `CustomMigration.DependsOn` are added (see [`custom_migrations.md`](custom_migrations.md)).
- Rule 6: An index or a foreign key is dropped before one of its columns is altered, renamed, or dropped, and added after one is added, altered, or renamed. When its definition changes under the same name, the drop runs before the add (`orderAroundColumns`). Without this rule the alphabetical order decides. It runs `add_index` before `rename_column`, and `drop_column` before `drop_index`, and the database refuses both.

### Declared dependencies

`SchemaOperation.DependsOn` and `CustomMigration.DependsOn` declare an order that no structure shows, such as a data backfill that has to run before or after a change to an unrelated table.

## Foreign keys and indexes after the tables

The ordering has to support cycles that are logically valid, such as two tables with foreign keys that reference each other. Creating each table together with its foreign key can fail, because neither table can come first. The generator therefore creates all the tables of a cycle without their foreign keys and adds those afterward with `ALTER TABLE`.

For this, the planner emits separate operations. `OpCreateTable` carries no foreign keys in its `NewTable.ForeignKeys`, and no indexes in its `NewTable.Indexes`. [ADR-0024](../decisions/0024-migrating-the-schema.md) has the reasons.

### Tables that reference each other

These cases are handled:

- Two or more tables that depend on each other only through foreign keys. Rule 2 resolves them without the developer. The output has `CreateTable(A)` and `CreateTable(B)` first. Their relative order is a tie, which the existing alphabetical or registration-order tiebreak decides. `AddForeignKey(A->B)` and `AddForeignKey(B->A)` follow, in whichever order their own dependencies resolve.
- Reference cycles of any number of tables (A->B->C->A), through the same mechanism. Rule 2 makes every foreign-key edge point at a `CreateTable` and never at another foreign key, so the foreign-key operations themselves can't form a cycle.

These cases are deferred. They are rare and depend on the dialect, so the generator has no logic for them, and the developer writes a `CustomMigration` with an explicit `DependsOn`:

- A pair of mutually dependent NOT NULL foreign-key columns when neither side can initially contain a valid reference. It needs either a multi-step migration that temporarily allows NULLs, or database-specific support for deferred foreign-key constraints (`DEFERRABLE INITIALLY DEFERRED` in Postgres).
	- For example, every `users` row must point to an existing `profiles` row, and every `profiles` row must point to an existing `users` row.
- Circular dependencies through custom or manual migrations, for example a hand-authored data migration that depends on a table which itself indirectly depends (via `DependsOn`) on that same custom migration. The developer writes `DependsOn`, so this cycle is an authoring error, unlike a cycle of foreign keys. Generate detects it and reports it with `KahnSort`'s cycle path, and never resolves it on its own.
- Circular check constraints or triggers that reference each other across tables. They are rare and differ between dialects.

A foreign key from a table to itself (for example, an `employees.manager_id -> employees.id` hierarchy) is not one of these cases, because it isn't a cycle in the graph. By Rule 1, the foreign-key operation depends on the table's own `CreateTable`, which comes first, and no other table is involved.

## The reverse of a migration

`Down` is built as follows:

- Down is computed by walking the finalized `Up` ordering in reverse and inverting each operation (`invertOperation`): `OpCreateTable` becomes `OpDropTable`, `OpAddColumn` becomes `OpDropColumn` (using the retained prior definition), `OpRenameColumn` swaps its two names, `OpAlterColumn` reverts to `PrevColumn`, and `OpAddIndex/FK` becomes `OpDrop*`.
- A migration is reversible as a whole or not at all. If any single step in `Up` can't be inverted (a `CustomMigration` with no authored `Down`, a retained-definition field unexpectedly missing), the entire migration's `Down` is `nil`, which prevents a partial rollback that stops midway.
- Tables that reference each other need no special handling. The `Down` of `[CreateTable(A), CreateTable(B), AddFK(A->B), AddFK(B->A)]` is `[DropFK(B->A), DropFK(A->B), DropTable(B), DropTable(A)]`, which satisfies Rule 3 (`DropForeignKey` before its `RefTable`'s `DropTable`). The reverse of a correctly ordered forward sequence is always correctly ordered backward, given Rules 1 to 5 hold.

## A limit of `LatestMigrationID`

`LatestMigrationID` has a limit for `PathGenerateOnly`. On that path, the user is responsible for putting a generated file in their desired location. Once the file has left `FolderPath`, Behemoth has no way to see it and computes IDs as if that migration never existed, which produces a duplicate ID on the next run. This is an accepted consequence of `PathGenerateOnly` owning no persistent record beyond the staging folder. A possible workaround is an explicit `--previous <id>` CLI override for that mode.

## Invariants

These invariants hold:

- `OpCreateTable` carries no foreign keys and no indexes. The generator refuses one that does, because no driver would create them.
- A migration is reversible as a whole or not at all. A partial `Down` would stop midway and leave a schema that no migration describes.
