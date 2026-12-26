# A migration driver for MongoDB

MongoDB has no migration driver. This page is for whoever writes `MongoDriver`. It says how the adapter's index functions ([`mongo_indexes.md`](mongo_indexes.md)) fit into the migration engine, what the engine needs from the driver, and what in today's code changes then. [`../../extending/migration_driver.md`](../../extending/migration_driver.md) has the steps for any new driver.

## What the engine asks of a driver

| Path | When | Needs from MongoDB |
| --- | --- | --- |
| Managed, later runs (`runOngoing`) | a ledger and snapshot exist | nothing read from the database: the plan is the difference between the snapshot and the declared schema (`RunIntrospectionFromSnapshotDiff`, chosen in `generator.go`). The driver applies operations and stores the ledger entry and the snapshot |
| Managed, first run on an empty database | no collection exists | `TableExists` answers false for every table; the first migration is all `create_table` |
| Managed, first run on a database with collections (baseline) | collections exist, no ledger | `Introspect` has to describe each existing collection as a table. This is the hard part, below |
| Generate only | the developer's own tool applies | `Introspect` on every run, and a `MigrationRenderer` that writes a `mongosh` script (`.js`). Can be left unsupported at first |

So the snapshot carries the driver on every run after the first. A document store can't report its fields, and on those runs nobody asks.

## Operations

| Operation | On MongoDB |
| --- | --- |
| `create_table` | create the collection, then ensure the indexes `DeclaredIndexes` gives for the table's primary key and unique columns. Indexes in `Table.Indexes` arrive as their own `add_index` operations |
| `drop_table` | drop the collection |
| `add_index` | ensure one index: skip when a live index satisfies it, create otherwise. Not a bare `createIndexes`, or case 4 fails the migration |
| `drop_index` | drop by name, but only the index the snapshot recorded. See [Ownership](#ownership-what-makes-dropping-safe) |
| `add_column` | nothing for the field. If the column is `Unique`, ensure its index |
| `alter_column` | nothing for type, length or default. A change of `Unique` creates or drops the column's index. A change of `Nullable` on a unique column replaces the index, because the partial filter changes |
| `rename_column` | `$rename` over every document, then replace every index that names the old field |
| `drop_column` | drop the indexes that name the field, then `$unset` over every document |
| `add_foreign_key`, `drop_foreign_key` | nothing. Say so in the rendered script |

`AtomicityLevel` is `AtomicityBestEffort`, as on MySQL: index builds and collection changes happen outside any transaction, and the ledger entry and snapshot are written in one transaction afterwards. The adapter already requires a replica set, so that transaction is available.

`NormalizeColumn` clears `Default`, `AutoInc`, and `Length`, as [Guidance for a new driver](../../migrations/column_comparison.md#guidance-for-a-new-driver) says, so that columns compare equal where the database stores nothing.

## What to reuse

The migration driver reuses these parts of the index code:

- `DeclaredIndexes` is the mapping from a table to its indexes. The driver needs the same mapping per operation, so split it: a function that turns one table into its primary key and unique column specs, and one that turns one `schema.Index` into a spec.
- `liveIndexes` and `liveIndex.satisfies` are the comparison.
- The body of the loop in `EnsureIndexes` (build the keys and options, create, explain a failure with `createFailure`) becomes an `ensureIndex(ctx, spec)` that both `EnsureIndexes` and the driver's `add_index` call.

## The introspector

`Introspect(ctx, name)` gets a table name and has to return columns, indexes, and foreign keys. MongoDB can answer for indexes only.

The introspector reports these parts:

- Indexes: map each live index back to a `schema.Index`: fields through the canonical names, `Unique` from the index. The indexes that stand for a primary key or a unique column are not `schema.Index` entries in a declaration, so they have to be folded back into the columns (next point) and left out of the list, or the baseline reports them as extra.
- Columns: the introspector has to be built with the declared tables (`NewMongoIntrospector(db, resolver, tables)`) and return the declared columns for the name it is asked about. For each one it sets `Unique` and `PrimaryKey` from the live indexes and not from the declaration. A collection that lacks the unique index on `email` then reports `email` as differing, and the plan contains the operation that creates it. Every other attribute is echoed, because there is nothing to read.
- Foreign keys: report none. A declared foreign key is then planned as missing wherever the plan comes from introspection: after a baseline, and on every run of the generate-only path. The driver does nothing for the operation, and on the managed path the snapshot records the key afterwards, so it is planned once. This was read from the planner, not run. If the empty operations are a nuisance, the engine needs a way for a driver to say "this database has no foreign keys" (an optional interface next to `ColumnNormalizer`), which is a small change in `migration`.
- `TableExists`: `listCollections` with a name filter.

What this cannot do: detect a field that was renamed or removed outside Behemoth. On the managed path that does not matter after the baseline, since the snapshot is compared and not the database.

## Ownership: what makes dropping safe

`EnsureIndexes` never drops because it can't tell whose index it is looking at. The snapshot answers that. The driver should record, for each index it creates or adopts at baseline, the name the index has in the database (a hand-made `email_1` keeps its name). `drop_index`, and the replace steps of `alter_column` and `rename_column`, then act only on names the snapshot holds. An index nobody recorded is never touched.

Replacing an index leaves a moment without it. For a unique index, create the new one first under a temporary name where MongoDB allows two indexes on the same fields (it does when the options differ, see the probe table), then drop the old one. Where the old and new index are identical apart from the name, nothing needs replacing.

## Baseline on a database that used `EnsureIndexes`

This is the upgrade path for every application that runs today's code. The collections and indexes exist, there is no ledger. The first managed run sees baseline candidates, introspects them, and records a baseline without running anything (`RecordBaseline`). With the introspector above, the indexes `EnsureIndexes` created come back as the declared columns and indexes, and the baseline equals the declaration. Test this path first: it is the one existing users take.

## What changes in today's code then

| Today | With the driver |
| --- | --- |
| `EnsureIndexes` is the only way to create the indexes | it stays, for applications that don't use the managed path, and its loop body is shared with the driver. Applications on the managed path stop calling it |
| `CheckIndexes` and the `Boot` check | unchanged. They don't depend on how the indexes were made. The error text should name the migration command next to `EnsureIndexes` |
| "Never dropped or changed" in [the limits of the indexes](mongo_indexes.md#limits-to-know) | true for `EnsureIndexes` only. The driver drops and replaces what the snapshot owns |
| `TestStoreContract`'s `mongo` backend calls `EnsureIndexes` | it calls `createTables` with the driver, like the SQL backends |
| no driver tests | the four tests of [Contract for implementers](../../migrations/column_comparison.md#contract-for-implementers), on a container, plus the [baseline](#baseline-on-a-database-that-used-ensureindexes) path |
| the README says migrations exist for four databases | five, with the limits of a document store stated |
| `docs/api/mongodb.md` tells the user to call `EnsureIndexes` | it describes both ways |
| the entry "MongoDB indexes are created but never dropped or changed" in `docs/ongoing.md` | removed |

The driver does not give MongoDB foreign keys. Deleting a user does not depend on them (`Store.DeleteUser` removes the dependent rows itself); a sign-in that races a delete is the case left open, and has its own entry in `docs/ongoing.md`.
