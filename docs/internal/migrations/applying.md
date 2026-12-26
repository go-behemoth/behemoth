# Applying migrations

This page explains how a migration reaches the database on the managed path: what `generate` and `migrate` do in each state, how existing tables become a baseline, and how a run works without a folder. The last section covers the generate-only path.

## What each command does

Both commands start by reading the run state (`DetermineRunState`): whether the ledger table exists, and which files are in the folder.

| State | `generate` (`RunManagedGenerate`) | `migrate` (`RunManagedApply`) |
| --- | --- | --- |
| No ledger, empty folder, no declared table exists | Plans the first migration from scratch. Writes it with `--confirm`. | Nothing to apply. |
| No ledger, empty folder, declared tables exist | Builds the baseline from the live tables (`PartitionForBaseline`, `buildBaselineMigrationOnly`). Writes it with `--confirm`. | Nothing to apply. |
| No ledger, one baseline file | Builds the baseline again and compares. Unchanged: reports that it is waiting. Changed: writes it again with `--confirm`, to be reviewed again. | Builds the baseline again and compares. Unchanged: records it with `--confirm` (`RecordBaseline`, no DDL). Changed: refuses, and points to `generate`. |
| No ledger, one file that is not a baseline | Reports that it is waiting to be applied. | Applies it with `--confirm`. The driver creates the ledger with it. |
| No ledger, several files | Error, `unapplied_migrations_no_ledger`. | The same error. |
| Ledger, no files | Error, `ledger_without_files`. | The same error. |
| Ledger and files, one unapplied | Reports that it is waiting. Generates nothing: the snapshot the next migration is compared with would be out of date. | Applies it with `--confirm`, after the script check below. |
| Ledger and files, all applied | Plans the next migration from the snapshot. Writes it with `--confirm`, or reports no changes. | Nothing to apply. |

A stale baseline is never recorded. Both commands build the baseline again from the live database and compare it with the file on disk, because the file is a record of the database as it was reviewed. Only `generate` writes the new one.

### The script check

`generate` writes the `.json` file and the script together (`writeForReview`), and renders first, so that a failure writes neither. `migrate` renders the script again and compares it with the one on disk, byte for byte (`scriptWentStale`). The header carries the migration's `CreatedAt`, which is in the file, so an unchanged migration renders identically. When the two differ, `migrate` writes the new script, applies nothing, and reports it. The next `migrate` finds them equal. [ADR-0024](../decisions/0024-migrating-the-schema.md) has the reasons.

A migration without a script on disk is applied without the check and gets its script then: a driver that does not render, a file from before this change, or a script someone deleted. A render failure at `migrate` is a warning.

The script on this path is a rendering for review. `migrate` applies the operations in the `.json`. Running the script by hand leaves the ledger without the migration, and the next `migrate` applies it again.

The fourth row of the table is a new database after its first `generate`: no ledger table exists yet because drivers create it with the first migration they record. `DetermineRunState` returns the ongoing state for it. Several files without a ledger are still refused: the tool never leaves that state behind.

A single file that was applied by hand, before the application moved to this path, is taken for unapplied too. Applying it fails in the database because its tables exist, and on a driver with full atomicity nothing is recorded.

## Adopting existing tables

`generate` and `migrate` work on an empty database and on one with existing tables. This section describes the steps for existing tables, which become a baseline.

### Entry points of the managed path

```go
func RunManagedGenerate(ctx context.Context, cfg MigrationConfig, declared Declared, deps MigrationDeps, confirmWrite bool) (*RunResult, error)
func RunManagedApply(ctx context.Context, cfg MigrationConfig, declared Declared, deps MigrationDeps, confirmApply bool) (*RunResult, error)
```

The two share the steps below. `RunManagedGenerate` does the detection, the introspection and the writing of a baseline (Steps 1, 2 and the first half of 4) and the ordinary generation (Step 5). `RunManagedApply` does the detection again and the recording or applying. The table under [What each command does](#what-each-command-does) lists what each does in each state.

### Step 0: check the path

This stage is reached only when `MigrationConfig.Path == PathManaged`. The generate-only path stops at the generation stage. Both entry points enforce this themselves: any other path is a configuration error, returned before the folder is created.

### Step 1: detect the folder and the tables

Step 1 does the following:

- `EnsureMigrationFolder` creates `cfg.FolderPath` if absent.
- `PartitionForBaseline` checks every table in `declared.Schemas` against live existence via `SchemaIntrospector.TableExists`.
    - No candidates found: a greenfield database. The baseline phase is skipped entirely, and Step 5 follows.
    - One or more candidates found: brownfield adoption. The baseline phase (steps 2 to 4) runs before Step 5 is reached.

### Step 2: introspect

`RunIntrospection` runs against only the candidate tables. The greenfield tables of the declared set have nothing to introspect.

This call always passes `trackExtraColumns` as `true`. The generate-only path's standing introspection call passes `false`. [The `trackExtraColumns` argument](introspection.md#the-trackextracolumns-argument) says why the same function takes different arguments.

### Step 3: types that can't be mapped

A baseline asks no questions. Only the driver maps the types of the live columns, and Behemoth guesses none. If a column's type has no mapping, `RejectAmbiguousTypes` stops the run before a file is written, and the error names the column. [Types that can't be mapped](introspection.md#types-that-cant-be-mapped) says what to do then.

### Step 4: record the baseline

`BuildBaselineMigration(tables map[string]schema.Table) Migration` constructs one `Migration{ID: "0000", Name: "baseline", IsBaseline: true}` (the file is `0000_baseline.json`) whose `Up` comprehensively reflects the recorded state: one `OpCreateTable` per table, plus separate `OpAddIndex`/`OpAddForeignKey` operations for every index and foreign key on that table. The table in `OpCreateTable` carries neither.

A migration's ID is its number alone, and the baseline's is `0000`. The runner stores the ID as the snapshot's version, and `checkNoUnappliedMigrations` compares that version with the number a file name starts with (`LatestMigrationID`). The baseline's ID used to be `0000_baseline`: the two never matched, so every run after a recorded baseline was refused as if a migration were unapplied.

The recorded tables come from the introspection report (`introspectedShape`): a column that matched its declaration is recorded as declared, everything else as found live. See [Baseline recording](column_comparison.md#baseline-recording). Tables are sorted by name and columns, indexes, and foreign keys keep declaration order, so rebuilding the baseline gives an identical migration (it is regenerated and compared with the confirmed file before being recorded).

`OpCreateTable.NewTable.ForeignKeys` is always empty here to prevent table-foreign-key cycles. `NewTable.Indexes` is empty too, so the snapshot built from the operations lists each index once.

The user reviews the file before it is recorded. An edited file is refused, because `RunManagedApply` builds the baseline again from the live database and compares the operations. Then `deps.Runner.Apply(ctx, []Migration{baselineMigration})` is called with this single migration. Because `IsBaseline` is `true`, the Runner's `applyOne` routes it to `driver.RecordBaseline` instead of `driver.ApplyMigration`. [`ApplyMigration` and `RecordBaseline`](#applymigration-and-recordbaseline) says what this means.

### Step 5: go on with ordinary migrations

Once nothing is waiting to be applied, `RunManagedGenerate` plans the next migration from the snapshot (`generateNext`), whether or not a baseline was recorded before. This applies to greenfield and brownfield cases alike. Any divergence between what the baseline recorded and what `current` declares surfaces here, through ordinary Planning and Resolution, as the first generated migration.

## `ApplyMigration` and `RecordBaseline`

Replaying the migrations produces an accurate state without executing the history again. The driver has two methods for this:

- `ApplyMigration` (every ordinary migration) executes every operation in `Up` as real DDL against the live database, atomically with the ledger insert and snapshot upsert, per the driver's own `AtomicityLevel`.
- `RecordBaseline` (the baseline migration, `0000`, only) writes the ledger row and the snapshot upsert with the same atomicity contract, but executes no statement that modifies the schema. The tables already exist live, so issuing `CREATE TABLE` against them would fail.

Nothing runs the baseline's DDL again. A replay reproduces the snapshot in memory: `applyOperationsToSnapshot` computes the resulting canonical state from a migration's `Up` operations identically whether that migration was executed or only recorded. This is how a baseline can seed the history without rewriting it.

## The managed path without a folder

This part is experimental. [ADR-0018](../decisions/0018-migrating-without-a-migration-folder.md) has the design and the options that were rejected. The check that a process makes before it serves is in [The check at start](overview.md#the-check-at-start).

With `MigrationConfig.NoFolder` set, `Migrate` calls `migrateWithoutFolder` (`migration/without_folder.go`), which writes no file:

1. `startingSnapshot` reads the ledger and the snapshot, and decides where the run starts (the table below).
2. `RunIntrospectionFromSnapshotDiff` and `BuildPlan` plan the difference between the snapshot and the declaration, as `generateNext` does with a folder.
3. `keepUndeclaredColumns` changes the questions about columns that nothing declares anymore, and `ResolveIssues` settles them with `givenAnswers`, a presenter that keeps nothing. An open question stops the run.
4. `renderMigrationDDL` renders the script into `RunResult.Script`. A failure stops the run, because no file shows the SQL.
5. With `Confirm`, `Runner.Apply` applies the migration and records it.

When step 4 or 5 fails, the run reads the snapshot again. If its version has moved, another run was faster, and this one starts over at step 1. If it hasn't, the run returns the error.

| Ledger rows | Snapshot | Declared tables that exist | `Migrate` |
| --- | --- | --- | --- |
| none | none | none | Plans everything from scratch, as `0001`. |
| none | none | some | Error, `tables_without_ledger`, which names them. |
| some | of the last one | any | Plans the next migration. |
| any | missing, or of another migration | any | Error, `ledger_snapshot_mismatch`. |

Another run that is halfway can cause either error for a moment. On MySQL, its tables are visible before its ledger row is. `startingSnapshot` therefore waits for that run through `MigrationWaiter`, reads the database again, and refuses only when nothing has changed. The PostgreSQL, MySQL, and SQL Server drivers implement the interface with the lock that `ApplyMigration` holds. SQLite doesn't, and needs no wait: its migration becomes visible all at once.

The number is the snapshot's version plus one, and not the ledger's highest plus one. Two runs that planned from the same snapshot pick the same number, and the ledger's primary key refuses the second.

`ValidateMigrationConfig` refuses `NoFolder` with a `FolderPath`, with `PathGenerateOnly`, and with custom migrations. `Prepare`, `Generate`, and `Migrate` call it. `NewMigrationConfig` leaves `FolderPath` empty when `NoFolder` is set, where it otherwise becomes the working directory. The entry points that bring their own dependencies (`RunManagedGenerate`, `RunManagedApply`, `RunGenerateCLI`) refuse `NoFolder`, since each of them reads a folder.

`RunOptions.Answers` settles a question for one run, and `RunOptions.Leave` for every run. What `Leave` may settle depends on the question (`keepRule`):

| Question | Without an answer | `Leave` |
| --- | --- | --- |
| Undeclared column, inserts work without it | stays, and is listed in `RunResult.Undeclared` | not needed |
| Undeclared column that blocks inserts (`blocksInserts`) | the run stops | refused |
| Narrowing change | the run stops | leaves the column as it is, and lists it in `RunResult.Left` |
| Possible rename of one column | the run stops | keeps the old column and adds the new one, unless the old one blocks inserts |
| Possible rename within a group | the run stops | refused, since the ID doesn't name the columns |

`Leave` never drops, renames, or narrows. Its values can live in a configuration file, where they outlast the change they were written for.

A run reports every declared column that it left different from its declaration (`leftColumns`). A question's ID names the column and not the change, so an ID in `Leave` also settles the next narrowing of the column. Without the list, nobody would learn of it.

A stopped run returns both an error, `unresolved_issues`, and a result with the status `open_questions` and the questions. Every other error of `Migrate` has no result.

## The generate-only path

The generate-only path runs these steps:

1. Run command: the application calls `Prepare` (not `Boot`), builds the migration backend with `PreparedApp.Resolver`, and calls `Generate(ctx, app.Migration, app.Declared(), backend, RunOptions{Confirm: confirmWrite})`, which calls `RunGenerateCLI`. `behemoth generate` is this step as a command (see [`cli.md`](cli.md)).
2. Introspect the live database against `Declared.Schemas` (`trackExtraColumns = false`), normalizing declarations through the driver's `ColumnNormalizer`; reject unmappable types.
3. Plan, attach the pending custom migrations, resolve through the draft file, and generate.
4. Without `confirmWrite`: report the migration that would be written. With it: render the script first (a render failure writes nothing), then write the `.json` and the script to `FolderPath`. Applying it is the developer's own tool's job.

## `MigrationDeps`

```go
type MigrationDeps struct {
	Introspector SchemaIntrospector
	Runner       MigrationRunner
	GenerateDeps GenerateDeps         // Presenter and Generator live here
	Telemetry    *telemetry.Telemetry // optional; used for non-fatal warnings
}
```

`Generate` and `Migrate` fill this struct from a `Backend` (see [Entry points](overview.md#entry-points)).

## `snapshotAsRegistry`

`snapshotAsRegistry` adapts a persisted `SchemaSnapshot` into the read-only `schema.Registry` shape `FromSnapshotDiff` expects as "previous." It only carries values for a diff and accepts no new registrations. `Declare`/`ExtendColumn`/`ExtendIndex` are unreachable on this adapter, and return an `Internal`-classified error if something calls them.

## Invariants

These invariants hold:

- A stale baseline is never recorded. It would describe a database that nobody reviewed.
- `migrate` applies the operations in the `.json` file, and nothing else. The script is a rendering of them for review.
- `RecordBaseline` executes no statement that changes the schema. The tables exist, so a `CREATE TABLE` would fail.
- Without a folder, the number of a migration is the snapshot's version plus one. Two runs from the same snapshot then pick the same number, and the ledger's primary key refuses the second.
- `RunOptions.Leave` never drops, renames, or narrows. Its values can live in a configuration file and outlast the change they were written for.
