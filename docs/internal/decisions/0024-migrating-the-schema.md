# 0024. Migrate the schema in reviewed steps, from declared tables

- **Status:** Proposed
- **Date:** 2026-12-26. Each decision was made earlier, when its component was built.
- **Affects:** `migration`, the four SQL migration drivers, `cli`, `cmd/behemoth`

## Context and problem

Core and the plugins declare their tables in Go. The migration engine compares the declarations with the database, or with a snapshot of the last migration, and derives the operations that close the gap. The databases differ in what they can roll back, how they compare values, and which statements they accept.

This record holds the decisions about who applies a migration, what a developer reviews, how the operations are ordered, and where one database needs a rule of its own. [`migrations/`](../migrations/overview.md) describes how the engine works.

## Decision drivers

In priority order:

1. Never change a database, or lose data, without a decision by a person.
2. Apply exactly what was reviewed.
3. Keep the schema, the ledger, and the snapshot in agreement.
4. Give a declaration the same meaning on every database.

## Decisions

### Who applies a migration decides the path

**Context:** Some applications let Behemoth change their database, and others have a tool that owns every migration. When several modules edit and run migrations, the migrations become inconsistent and fail in several places.

**Options considered:**

- *Split by the state of the database, new or existing.* That describes the first integration only. Both kinds of application can start from an empty database or from existing data, and it says nothing about the years after.
- *Split by who applies the migration.* It holds for the lifetime of the application.

**Decision:** Chosen - split by who applies. With `PathManaged`, Behemoth plans, generates, and applies. With `PathGenerateOnly`, it stops at the generated file, and the application's own tool applies it. Files written for a specific tool, such as goose or golang-migrate, would be a separate package.

### Generating and applying are separate steps

**Context:** The managed path used to have one entry point, `RunMigration`, driven by one `confirm` flag. A run wrote the next migration, and the next confirmed run applied it. What a call did depended on the state it found, so the same command with the same flag sometimes wrote a file and sometimes changed the schema.

**Options considered:**

- *One entry point and one command that follow the path.* A developer can't ask for one of the two things, and a command named after either half misdescribes the other.
- *One command per path.* The name says whether the database changes, but `generate` would be unavailable to an application on the managed path, which also generates.
- *`generate` for both paths and `migrate` for the managed one.* The commands describe the two steps of the flow, and each means the same wherever it runs.

**Decision:** Chosen - `generate` for both paths and `migrate` for the managed one, with an entry point for each step. `RunManagedGenerate` writes and never touches the database. `RunManagedApply` applies or records, and never writes a migration. No single call does both, so a migration can always be reviewed before it is applied. `Generate` also previews on the managed path, where a run used to write its file without being asked to confirm. `migrate` refuses `PathGenerateOnly` before the database is opened, because such an application applies the files with its own tool.

`MigrationConfig.NoFolder` is the exception, for a deployment with nobody between the two steps. `Migrate` then plans and applies in one run, and `Generate` is refused ([ADR-0018](0018-migrating-without-a-migration-folder.md)).

**Revisit if:** a one-shot mode for CI is wanted. It would be a third call that composes the two.

### The managed path writes the script at generate, and checks it at migrate

**Context:** The managed path used to render a migration's script just before applying it and write it just after, so that a script only existed for a migration that ran. With generating and applying apart, the review between them had the `.json` alone to go by.

**Options considered:**

- *Write it at generate only.* The script could then differ from what was executed: SQLite's table rebuilds, most SQL Server operations and MySQL's index on a text column derive statements from the live schema, which can change before `migrate` runs.
- *Write it at generate and overwrite it at migrate.* The file ends up as what ran, but what ran was never reviewed.
- *Write it at generate, and have migrate compare.* `migrate` renders again against the database as it is and applies only when the result equals the script on disk.

**Decision:** Chosen - write it at generate, and have migrate compare. `RunManagedGenerate` writes the `.json` and the script together (`writeForReview`), rendering first so that a failure writes neither, as `RunGenerateCLI` does. `RunManagedApply` renders again and compares byte for byte (`scriptWentStale`). The header carries the migration's `CreatedAt`, which is in the file, so an unchanged migration renders identically. On a difference it writes the new script, applies nothing and reports it; the next `migrate` finds them equal. This is the baseline's rule applied to scripts: what is applied is what was reviewed. On PostgreSQL the script is built from the operations alone and cannot differ.

### An unattended run stops on an open question

**Context:** Some changes need a decision, such as a rename or a narrower column. A new question used to be answered with its default in the same run, so nobody decided it, and the run did not say that a change was left out.

**Options considered:**

- *Keep the default, and report the questions answered by default.* No run stops. The caller has to refuse to write until the draft has been reviewed, which needs a "reviewed" mark in the draft and a rule for when it is set.
- *Leave a new question open, and fail closed.* In a terminal, the prompt asks the developer, so only a run with nobody to ask stops.

**Decision:** Chosen - leave it open and fail closed.

**Cost:** CI and the `docker compose up` job stop until someone answers. A scripted run needs a committed draft, or its answers in the `-answer` flag.

**Revisit if:** unattended runs need to settle a known kind of question on their own. Answers in flags or in a configuration file would do it without a default.

### A migration's name is derived from its operations

**Context:** A file is named `<ID>_<Name>`. The generator set the name to the ID, so every generated file was `0001_0001.json`, and a folder of them said nothing about what each migration does.

**Options considered:**

- *Drop the name when it equals the ID* (`0001.json`). Shortest, and no more telling.
- *Derive it from the operations.* Readable without any input, and the same for a preview and the confirmed run after it.
- *Ask the developer for it.* The best names, and one more thing to supply on every run.

**Decision:** Chosen - derive it (`migrationName` in `naming.go`). One operation is named by its kind and target (`add_column_users_plan`), several on one table by the table (`alter_notes`), new tables by their names (`create_users_sessions`), a mix by the tables it touches (`update_notes_users`), and a migration of custom migrations only by the first of their names. Beyond three tables the name is the first and a count (`create_accounts_and_6_more`). Tables are sorted first, because the planner walks a map. The name is reduced to lower-case letters, digits, and underscores and cut to 60 characters. The baseline keeps its fixed name, `baseline`.

The ID is the number alone and is the only identity: the ledger, the snapshot's version, `DependsOn`, `LatestMigrationID`, and the file pattern read nothing else. Only the file name uses the name. Files generated before this change (`0001_0001.json`) carry their name inside and keep working.

**Revisit if:** developers want to name migrations themselves. A `-name` flag on `generate` would override the derived name.

### Foreign keys and indexes are operations of their own

**Context:** Two tables can hold foreign keys that point at each other. Neither table can then come first if each is created together with its key.

Indexes had a problem of the same shape. No driver creates a table's indexes in its `CREATE TABLE`: each builder reads the columns and the primary key and nothing else. `BuildPlan` used to leave a new table's indexes on the table inside `OpCreateTable` and plan nothing for them. The first migration of a new database therefore created no declared index, unique ones included (`uq_tokens_kind_lookup_hash`, `uq_accounts_provider_account`). On `PathGenerateOnly` a second run found them missing and added them. On `PathManaged` the snapshot recorded the table with its indexes, so no later diff would have.

**Options considered:**

- *Have every driver create `t.Indexes` in its create-table builder.* Four implementations, each with its own rules for an index (MySQL's prefix lengths, SQL Server's NULL filter), next to the `OpAddIndex` builders that already have them.
- *Plan one operation per foreign key and per index.* One change in `core`. It is what the drivers' comments, `BuildBaselineMigration`, and the hand-built schemas of the test suites already assumed.

**Decision:** Chosen - plan one operation for each foreign key and each index. `OpCreateTable` carries neither. For a new table `BuildPlan` clears `Indexes` and `ForeignKeys` on the table it puts in `OpCreateTable`, and plans the indexes with `planIndexes`, the function that plans a missing index of an existing table, so both cases produce the same operation and the same ID (`add_index_<table>_<index>`). The dependency graph orders each index after its table's creation, and each foreign key after the creation of both tables. Tables that reference each other then need no code that detects and repairs cycles. `BuildBaselineMigration` clears `Indexes` too: it already emitted the separate operations, and the snapshot, which is built from the operations, listed each index twice. `checkNoInlineIndexes` makes the generator reject an `OpCreateTable` that still carries an index, as `checkNoInlineForeignKeys` does for foreign keys, so a hand-written custom migration fails instead of losing its indexes.

A database whose tables were created by an earlier first migration needs no special step: the next `generate` finds the indexes missing and adds them.

`TestPlannedTablesGetTheirIndexes` in the driver suite runs the planner's own output through each driver and expects the indexes to exist and a second plan to be empty.

### MySQL checks first, runs the DDL, and records last

**Context:** MySQL commits each DDL statement as it runs, so `ApplyMigration` cannot roll back a migration that fails midway (`AtomicityBestEffort`). The Postgres order (DDL, then the ledger insert, all in one transaction) would run the DDL of an already recorded migration before the duplicate ledger row stops it.

**Options considered:**

- *Postgres order.* Simple, but a reapplied migration executes its DDL and only then fails.
- *Ledger row first, DDL second.* Stops a reapply, but a migration that fails midway is recorded as applied.
- *Check first, DDL second, record last.* Plan every statement, create the bookkeeping tables, look the ID up in the ledger, run the DDL, then write the ledger row and the snapshot in one transaction.

**Decision:** Chosen - check first, DDL second, record last. A malformed migration (unknown kind, missing payload, unrenderable type) and a recorded one both fail before the first statement. A failure during the DDL leaves the earlier operations applied and the migration unrecorded; the error lists the operations that stay applied. Everything runs on one `*sql.Conn` holding `GET_LOCK('behemoth.migration.<hash of the ledger table>', -1)`, MySQL's session-scoped counterpart of Postgres's advisory lock, so two migrators can't interleave. The server releases the lock if the session dies.

**Revisit if:** the runner gains a recovery path for partially applied migrations; it would need the ledger to record which operations ran.

### MySQL stores `datetime` and `timestamp` as `DATETIME(6)`

**Context:** MySQL's `TIMESTAMP` ends in January 2038 and converts values through the session time zone. Expiry times of long-lived tokens can reach past 2038 today.

**Options considered:**

- *`TIMESTAMP(6)` for `timestamp`.* Keeps the two canonical types apart, with the 2038 limit and results that depend on each connection's `time_zone`.
- *`DATETIME(6)` for both.* No range limit, and a value round-trips through `go-sql-driver/mysql` as written (it formats `time.Time` in its `loc`, UTC by default). The two canonical types collapse.

**Decision:** Chosen - `DATETIME(6)` for both, with a normalization rule (`timestamp` -> `datetime`). The introspector maps a live `TIMESTAMP` column to `datetime` as well, so an existing table that uses `TIMESTAMP` matches either declaration instead of raising a type change on every run. Six fractional digits match Postgres's microseconds.

**Revisit if:** the canonical model gains a way to ask for a native type by name.

### SQL Server operations read the live schema

**Context:** On Postgres an operation maps to statements that depend on nothing but the operation. On SQL Server most don't: a default constraint has a generated name, the indexes to drop around `ALTER COLUMN` and `DROP COLUMN` are whatever exists, a unique index's filter depends on its columns' nullability, and an identity change recreates the whole table.

**Options considered:**

- *Pure builders with dynamic T-SQL* (`DECLARE @n sysname; SELECT @n = name FROM sys.default_constraints ...; EXEC(...)`). The script stays independent of the database, but it becomes procedural code nobody can read, and a table rebuild can't be written that way at all.
- *Read the catalog in Go while applying.* Each statement is plain DDL. The statements then depend on the database the migration runs against.

**Decision:** Chosen - read the catalog in Go while applying (`readTable`, `liveIndexes`, `nullableColumns`, `dropDefault`), inside the migration's transaction so an operation sees what the operations before it did. `RenderMigration` follows SQLite's approach: it applies `Up` in a transaction that is always rolled back and prints the statements that ran (`run.exec` records every one). A baseline's tables already exist, so its `Up` is built without being executed (`run.dry`). Rendering therefore takes schema locks on the tables involved for its duration and has to run against the database the migration will be applied to.

**Revisit if:** rendering against a busy production database turns out to block for too long.

### SQL Server builds a unique column as a filtered unique index

**Context:** A SQL Server unique index or `UNIQUE` constraint treats NULLs as equal, so a nullable unique column could hold one NULL. Postgres, SQLite, and MySQL allow any number, and the driver suite adds a nullable unique column to a table with two rows.

**Options considered:** keep SQL Server's behavior and document it; or filter NULLs out of the index.

**Decision:** Chosen - `Column.Unique` is a unique *index* named `<table>_<column>_key` (`uniqueKeyName`), not a constraint, and every unique index, the column's or a declared `Index{Unique: true}`, gets `WHERE c IS NOT NULL` for each nullable key column (`indexSQL`). A row with a NULL in the key is then never indexed and never conflicts, which is Postgres's behavior. Indexes on `NOT NULL` columns have no filter. When `ALTER COLUMN` changes nullability, the column's indexes are recreated so the filter follows. The introspector accepts exactly that filter (`isNullFilter`); an index with any other filter, or with included columns, can't be expressed and is left out. It reads a single-column unique index as `Column.Unique` when it has the driver's name or is a `UNIQUE` constraint. SQL Server doesn't accept a filtered index as the target of a foreign key, so a *nullable* unique column can't be referenced by one.

### SQL Server stores `uuid` as `NCHAR(36)`

**Context:** Models hold ids as text. `database/sql` drivers return a `UNIQUEIDENTIFIER` as 16 bytes in SQL Server's mixed byte order, which `FromMap` would read as garbage.

**Options considered:** `UNIQUEIDENTIFIER` with a conversion in every adapter read; or a character column.

**Decision:** Chosen - `NCHAR(36)`, the same choice as the MySQL driver. The type is `NCHAR` and not `CHAR` because `go-mssqldb` sends Go strings as `NVARCHAR`, and comparing them to a `CHAR` column converts the column and defeats its index. A live `UNIQUEIDENTIFIER` column still reads back as `uuid`, so against a declared `uuid` it shows as a type change the developer can leave as it is.

**Revisit if:** the adapters gain per-type value conversion.

### The commands are a library, with a launcher on top

**Context:** The declarations exist only as Go code in the application's build, so some program that contains that code has to run.

**Options considered:**

- *A config file that lists plugins by name.* No Go code runs. It cannot express a plugin the application wrote, its own tables or an option that changes what a plugin declares, and it is a second description of the application that can disagree with what `Boot` runs.
- *A manifest.* The application writes its declared schema as JSON, and a prebuilt binary reads it together with a dialect name and a DSN. The application's code still has to run to produce the file, the file can go stale, the binary has to link every driver (which undoes one module per database, `go-sqlite3` and cgo included), and connection setup shrinks to what DSN flags can say.
- *The commands as a library.* The application writes a `main` of a few lines that calls `cli.Main`. Nothing is generated, and it works where there is no Go toolchain, because the application ships the binary.
- *A launcher.* An installed binary writes that `main` and builds it, the way mage and ent's `entc` do. It needs the Go toolchain where it runs.

**Decision:** Chosen - the library, with the launcher on top of it. The launcher is the library's `main`, generated. That gives `behemoth generate` during development, and leaves the hand-written `main` for places without a toolchain.

**Revisit if:** applications need to run the commands against a schema that is not their own build's, for example to compare two releases. That is what a manifest is good for.

### Check constraints are not part of the model

**Context:** `Column.Check` and `ColumnOverride.Check` held a raw SQL expression, rendered as a `CHECK` constraint. No introspector reported it and `columnsEqual` never compared it, so a changed check was never migrated and nothing said so. An SQL string also has no meaning for a document store, and the model is meant to describe any database.

**Options considered:**

- *Keep the raw SQL.* It works for a new table. A change to it is lost without a word.
- *Typed constraints that can be compared and migrated.* It closes both gaps. Every driver has to render them, read them back, and normalize what its database rewrites.
- *Remove it until typed constraints are built.* The model declares only what a migration can keep up to date.

**Decision:** Chosen - remove it. SQLite's table rebuild still preserves the `CHECK` constraints that a live table has. [`constraints.md`](../migrations/constraints.md) holds the design of typed constraints for when they are needed.

## Consequences

Gains:

- A developer can read the SQL of every migration before it runs.
- The engine never guesses an answer that a person has to give.
- A nullable unique column, a timestamp, and a `uuid` behave the same on every SQL database.

Costs and risks:

- Two commands where one could do.
- An unattended run stops until someone answers its question.
- On MySQL, a migration that fails midway leaves its earlier operations in place.
- Rendering a script on SQL Server and SQLite reads the live database, so it has to run against the database that the migration will change.

## Invariants

- `OpCreateTable` carries no foreign key and no index. One that does would create a table whose index or key is missing, or fail on tables that reference each other. The generator refuses it.
- A migration's ID is its number alone. The ledger, the snapshot's version, and `DependsOn` read nothing else, so code that reads the name would break when a name changes.
- On the managed path, `migrate` applies the operations in the `.json` file. The script is a rendering of them for review. A script that someone runs by hand leaves the ledger without the migration, and the next `migrate` applies it again.
- `migrate` applies nothing when the script on disk differs from the one it renders.

## References

- [ADR-0018](0018-migrating-without-a-migration-folder.md): the managed path without a folder
- [`migrations/overview.md`](../migrations/overview.md) and [`migrations/cli.md`](../migrations/cli.md)
