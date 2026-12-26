# Schema migration

This page explains how Behemoth migrates schema definitions, and where the code is. Moving existing data into Behemoth's structure is a separate topic, and not covered here.

A migration goes through these stages. Each has a page:

| Page | What it explains |
| --- | --- |
| [`introspection.md`](introspection.md) | Compare the declared tables with the live database, and report the differences |
| [`column_comparison.md`](column_comparison.md) | When two columns are equal, and which changes are narrowing |
| [`defaults.md`](defaults.md) | How each database stores a column default, and how defaults are compared |
| [`planning.md`](planning.md) | Turn the differences into operations and questions |
| [`resolution.md`](resolution.md) | Ask the questions, and keep the answers in a draft |
| [`generation.md`](generation.md) | Order the operations, build their reverse, and name the migration |
| [`applying.md`](applying.md) | Record a baseline, and apply migrations, with or without a folder |
| [`custom_migrations.md`](custom_migrations.md) | Migrations that the application writes by hand |
| [`constraints.md`](constraints.md) | Why check constraints can't be declared, and a design for typed ones |
| [`mysql_driver.md`](mysql_driver.md), [`sqlserver_driver.md`](sqlserver_driver.md) | What is special about these drivers |
| [`cli.md`](cli.md) | The command line |

Two related pages are in other folders: [`contributed_columns.md`](../models/contributed_columns.md) on the columns that plugins and applications add to a table, and [`mongo_indexes.md`](../database/adapters/mongo_indexes.md) on MongoDB, which has no migration driver. [ADR-0024](../decisions/0024-migrating-the-schema.md) holds the main decisions.

## The two paths

An application chooses one of two paths. Both can start from an empty database or from existing data:

- The managed path (`PathManaged`): Behemoth plans, generates, and applies the migrations. It suits a service that handles only authentication and user management, whose developers then don't need a separate tool.
- The generate-only path (`PathGenerateOnly`): Behemoth stops at the generated file, and the application's own tool applies it. It suits a larger service that has a tool for all its migrations.

## Where things live

| Package | Holds |
| --- | --- |
| `schema` | The declaration vocabulary shared across packages: `schema.Table`, `Column`, `Index`, `ForeignKey`, `ColumnOverride`, the `ColumnType` and `FK*` action constants, the contribution types, and `schema.Registry` (`DefaultRegistry`, `NewRegistry`). It never imports `core` (see *Invariants*). |
| `migration` | Everything about migrating: operations, `Migration`, `MigrationConfig`, `CustomMigration`, introspection/diff, planning, resolution, generation, the runner, `BuildSchemaResolverTable`, the driver capability interfaces below, and `Backend` with `Generate` and `Migrate`, which bundle those capabilities and pick the entry point by path (see [Entry points](#entry-points)). |
| `storage/adapters/postgres`, `storage/adapters/sqlite`, `storage/adapters/mysql`, `storage/adapters/sqlserver` | One module per database. Each holds the `behemoth.Database` adapter and the migration driver, built with the same `SchemaResolver` so that application queries and migrations agree on physical names. SQLite is its own module so that only applications using it link `go-sqlite3` (and therefore cgo). The Postgres and MySQL modules also have `MigrationBackend`, which returns both as one `migration.Backend`. |
| `cli`, `cmd/behemoth` | The command line: the commands as a library an application links, and the launcher that builds that link for it. Described in [`cli.md`](cli.md). |

## Declaration

Tables are declared once, during `Prepare` (`engine`), in a single registry. Each declarer gets a scoped registry that stamps the declarer's name as `Owner`, so a table can't be attributed to the wrong one. The scoped registry refuses `Freeze`. The declarers are, in this order:

1. Core: `CoreDeclareSchema(ic)`, then `CoreDeclareSecretVersions(ic)` unless `PrepareConfig.SkipSecretVersions` is set, with the owner `"core"`.
2. Each plugin, in dependency order: inside its existing `Declare(ic)`, through `ic.Schemas`, with the plugin's name as the owner. There is no separate schema interface. Tables are declared next to hooks, tokens, and rate limits.
3. The application: `PrepareConfig.Schema`, with the owner `"app"`. It comes last, so that it can also extend plugin tables.

`Prepare` then freezes the registry and derives the `SchemaResolver` from it (`BuildSchemaResolverTable`). The resolver is therefore complete before any adapter or migration driver exists, and the application builds both with `PreparedApp.Resolver`. Migration tooling calls `Prepare` only. It never needs `Boot` or a running application.

Every migration entry point (`Generate`, `Migrate`, and `RunGenerateCLI`, `RunManagedGenerate`, `RunManagedApply` below them) takes the declaration as one value, `migration.Declared{Schemas, Custom}`, which `PreparedApp.Declared()` builds (see [`custom_migrations.md`](custom_migrations.md)). Introspection and baselining use only `Declared.Schemas`.

## Entry points

```go
func Generate(ctx context.Context, cfg MigrationConfig, declared Declared, backend Backend, opts RunOptions) (*RunResult, error)
func Migrate(ctx context.Context, cfg MigrationConfig, declared Declared, backend Backend, opts RunOptions) (*RunResult, error)
```

An application or the command line calls one of these two. `Generate` writes the next migration and never changes the database, and `Migrate` applies what `Generate` wrote.

| | `PathGenerateOnly` | `PathManaged` |
| --- | --- | --- |
| `Generate` | `RunGenerateCLI`: compares with the live database | `RunManagedGenerate`: compares with the snapshot |
| `Migrate` | configuration error: the application applies the files with its own tool | `RunManagedApply`, or `migrateWithoutFolder` with `NoFolder` |
| Needs from `Backend` | `Introspector`; `Renderer` for a script | `Introspector`, `Driver` and `DB`; `Renderer` likewise |

`opts.Confirm` means the same in every cell. Without it, the call reports what it would do. With it, `Generate` writes the file and `Migrate` applies it.

`Backend` holds one database's side of a run. A dialect module returns it from one constructor (`postgres.MigrationBackend(db, resolver)`), so the caller passes one value and doesn't build the runner. `core` still imports no database, because the fields are its own interfaces.

Both entry points build what the two paths share: the `FilePresenter` on `DraftPath(cfg)` (`draft.json` inside `FolderPath`), the `DefaultMigrationGenerator` and, for `PathManaged`, the `MigrationRunner`. The presenter serves planning only, because a baseline asks no questions.

Both return a configuration error, before they create the folder or read the database, when `Declared.Schemas` or `Backend.Introspector` is nil, when `PathManaged` lacks `Driver` or `DB`, or when the path is unknown.

`RunGenerateCLI`, `RunManagedGenerate`, and `RunManagedApply` stay exported for a caller that brings its own presenter, generator, or runner. Each refuses another path's configuration (`checkPath`). Without that check, `RunGenerateCLI` with a managed configuration would dereference the nil `Runner`.

## The check at start

```go
func MissingTables(ctx context.Context, declared Declared, backend Backend) ([]MissingTable, error)
```

A migration and the start of the application are separate steps, so a process can start before the migration has run. `MissingTables` (`migration/missing.go`) lists the declared tables and columns that the live database lacks, so that the process can refuse to start. `Boot` doesn't call it, because an application decides for itself. The service's `serve` always calls it.

- It reads the live database through `SchemaIntrospector`, and not the ledger. The generate-only path has no ledger, and a ledger says nothing about a table that somebody dropped.
- It compares names and ignores types, defaults, and indexes. A live column equals its declaration only after normalization, and a mistake in a driver's rules would then keep a working service from starting.
- It ignores tables and columns that nothing declares. The old version can then still start during a rolling upgrade, and after a rollback that only removes plugins.
- A view or another object under a table's name counts as missing. `RunIntrospection` treats it as a blocking problem too.

The names in the result are the physical ones, since whoever reads the message looks at the database. An introspector returns physical column names, so they are compared as they are, without `canonicalNames`.

## Driver capabilities

| Interface | Required | Purpose |
| --- | --- | --- |
| `SchemaDriver` | for the managed path | `ApplyMigration`, `RecordBaseline`, `AtomicityLevel`. |
| `SchemaIntrospector` | yes | `TableExists`, `Introspect`: reverse-maps a live table into the canonical model. |
| `MigrationRenderer` | optional | Renders a migration as a script (`.sql`) written next to its `.json`. It must be rendered against the state the migration will be applied to. |
| `MigrationWaiter` | optional; needed by a driver whose runs can overlap and whose `AtomicityLevel` isn't full | Waits until no other run applies a migration. See [The managed path without a folder](applying.md#the-managed-path-without-a-folder). |
| `ColumnNormalizer` | optional; required in practice for any driver whose DDL loses information | Describes how the driver's DDL changes a declared column, so an unchanged column compares equal. See [`column_comparison.md`](column_comparison.md). |

Optional capabilities are discovered by type assertion. The Postgres, MySQL, and SQL Server drivers implement all of them, SQLite all but `MigrationWaiter`, and each declares that at compile time.

How a driver renders a script depends on whether its operations read the live schema:

- Postgres builds every statement with pure SQL builders, so the script is what `ApplyMigration` executes.
- SQLite's table rebuilds read the live schema, so its renderer executes `Up` in a transaction that is always rolled back and records every statement. A baseline renders the existing definitions of the tables it records, since its `Up` is never executed.
- MySQL sits between the two: `ApplyMigration` and `RenderMigration` share one planner whose builders are pure except for an index on a `TEXT`/`BLOB` column, where the column's type is read from the live table unless the migration itself defines the column (see [`mysql_driver.md`](mysql_driver.md)).
- SQL Server renders the way SQLite does, by applying `Up` in a transaction that is rolled back, because most of its operations read the catalog (see [`sqlserver_driver.md`](sqlserver_driver.md)).

## Invariants

These invariants hold:

- A migration that drops, renames, or otherwise destroys data is never applied without an explicit answer from a person. A guess would lose data that nothing can bring back.
- `schema` never imports `core`. `core` is above it, and `PluginInitContext` carries a schema registry, so the import would be a cycle.
- `Prepare` builds the resolver before any adapter or migration driver exists. A driver built with another resolver would create tables under names that the application's queries don't use.
- A migration's ID is its number alone. The ledger, the snapshot's version, and `DependsOn` compare IDs, and the name is only for the reader of the folder.
