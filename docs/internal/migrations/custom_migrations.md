# Custom migrations

A `CustomMigration` is a named group of operations written by hand. It is ordered among the generated operations in the dependency graph, frozen into the same `Migration`, and applied on the managed path, or handed off on the generate-only path, like them. It exists for steps the differ can't derive from comparing declared and live shapes.

```go
type CustomMigration struct {
	Name      string            // permanent identity: a custom migration is emitted once
	Up        []SchemaOperation
	Down      []SchemaOperation // optional; nil makes the whole migration irreversible
	DependsOn []string          // generated operation IDs, or other custom migrations by Name
}
```

A custom migration is emitted once. It is frozen into one generated `Migration` and is history from then on. The `Name` is the only thing that tracks this, so names are permanent.

## Declaration of a custom migration

Declaration works as follows:

- The application declares custom migrations in `PrepareConfig.Migrations`. `Prepare` carries them on `PreparedApp.Custom`, and `PreparedApp.Declared()` pairs them with the frozen schema registry into `migration.Declared{Schemas, Custom}`, the single input every migration entry point takes (see [Entry points](overview.md#entry-points)).
- `Prepare` validates them up front, before plugin ordering, via `ValidateCustomMigrations`. Each rule fails `Prepare` with a configuration error:
	- every custom migration has a non-empty `Name`, and names are unique
	- every operation, in `Up` and `Down`, has a non-empty `ID`
	- no operation ID is used by two different custom migrations
	- no operation ID equals a custom migration `Name` (both are node identities in the Generation stage graph)
- These are the checks that need no plan. Collisions with *generated* operation IDs depend on the plan and are checked at Generation.
- Deferred: custom migrations declared by a plugin. `PluginInitContext` lives in `core`, which cannot reference `migration` types without an import cycle. Supporting plugins means moving `SchemaOperation` and `CustomMigration` into `schema`, which is deferred until a plugin needs it.

## Introspection

Introspection and diff treat custom migrations as follows:

- Custom migrations take no part. Introspection compares `Declared.Schemas` against the live database (the generate-only path) or the snapshot (the managed path) only.
- Baseline phase (the managed path, with existing tables): the baseline records live state only and never includes custom migrations. Pending custom migrations go into the first ordinary migration generated after the baseline is recorded.

## Planning

Planning treats custom migrations as follows:

- `buildMigrationPlan` runs `BuildPlan` on the schemas as usual, then sets `MigrationPlan.Custom` to the *pending* custom migrations (`pendingCustomMigrations`):
	1. Read every migration file in `FolderPath` (`ReadDiskMigrations`).
	2. Collect the names listed in each file's `Migration.Custom`.
	3. Keep only the declared custom migrations whose `Name` is not among them, in declaration order.
- Custom migrations never produce `PlanIssue`s and are never tiered. The planner did not derive them from a divergence, so there is nothing for it to propose options for.
- A plan with no generated operations but at least one pending custom migration is still a migration. Generation proceeds and does not report "nothing to generate".

## Resolution

Resolution treats custom migrations as follows:

- Pass-through. `ResolveIssues` copies `MigrationPlan.Custom` into `ResolvedOperationSet.Custom` untouched.
- Custom migrations never appear in the draft file and need no developer decision: declaring one is the decision. The fail-closed gate on unresolved issues applies to generated operations only.

## Generation

Checks, before the graph is built (both abort generation):

- Inline foreign keys: `checkNoInlineForeignKeys` covers each custom migration's `Up`. An `OpCreateTable` carrying `ForeignKeys` is rejected, and the foreign key must be authored as its own `OpAddForeignKey`, same as the planner's output.
- Inline indexes: `checkNoInlineIndexes` does the same for `Indexes`. No driver creates them from the table, so each must be authored as its own `OpAddIndex`.
- Collisions with generated operations: `checkCustomCollisions` rejects a custom migration whose `Name`, or any `Up`/`Down` operation ID, equals a generated operation ID in this plan. Once frozen, `Up` and `Down` are flat lists, and `Down` construction, rendering, and the runner all key on operation IDs, so two operations with one ID cannot coexist in a migration.

Dependency graph:

- Each custom migration is one node, keyed by its `Name`, not one node per operation. Its operations are never interleaved with anything else.
- Rule 1 applies: the node depends on `OpCreateTable` of every table its `Up` operations target, when that table is created in the same plan.
- Rules 2 and 3 do not apply. They are evaluated for generated foreign-key operations only. A custom migration that needs a referenced table created first must say so through `DependsOn`.
- Rule 5 applies: each `DependsOn` entry becomes an edge. An entry may name a generated operation ID or another custom migration's `Name`.
- A `DependsOn` entry naming something not in this plan is dropped without a message, on the same assumption as every other edge: the target was applied in an earlier migration. A typo is therefore dropped as well, and so is a reference to an operation *inside* another custom migration, because those IDs are not graph nodes.
- Cycles through `DependsOn` are authoring errors, reported with `KahnSort`'s cycle path (see [Tables that reference each other](generation.md#tables-that-reference-each-other)).

Freezing:

- `Up`: walking the sorted nodes, a custom node contributes its `Up` operations as one contiguous block, in authored order.
- `Down`: walking the sorted nodes in reverse, a custom node contributes its authored `Down` as written. Nothing inverts or reverses it, so it must already be in execution order. A custom migration with a non-empty `Up` and no `Down` makes the entire migration's `Down` nil, per the all-or-nothing rule in [The reverse of a migration](generation.md#the-reverse-of-a-migration).
- `Migration.Custom`: the names of every custom migration frozen into this migration, sorted so that a regenerated migration compares equal to the one on disk. The field is omitted from the JSON when empty, so migrations without custom migrations keep their existing file shape.

## Writing and rendering

Writing and rendering treat custom migrations as follows:

- The migration file carries `"Custom": [...]`. This field is the only durable record that a custom migration was emitted, and the next Planning stage reads it back.
- Custom operations are `SchemaOperation`s, so the driver's `MigrationRenderer` renders them into the `.sql` script with no special handling.

## Applying

Applying treats custom migrations as follows:

- The managed path: the runner applies the migration's `Up` as a unit through `ApplyMigration`. Custom operations run in the same transaction as the generated ones, where the driver's atomicity level allows. `applyOperationsToSnapshot` folds every `Up` operation, custom ones included, into the next `SchemaSnapshot`, so the snapshot reflects custom changes for the next diff.
- The generate-only path: Behemoth stops at the written files, and the developer's migration tool runs the script.

## After emission

After a custom migration is emitted, these rules apply:

- Editing an emitted custom migration in code has no effect. The frozen file is what applies.
- Deleting an emitted custom migration from code is harmless. It is already history.
- Renaming an emitted custom migration makes it a new one, and it is emitted again under the new name. Reusing an emitted name for a different migration means the new one is never emitted. Neither case is detectable, because the name is the identity.
- A limit of the generate-only path, the same one as `LatestMigrationID`: when the developer moves a generated file out of `FolderPath`, its `Migration.Custom` record goes with it, and every custom migration it contained is emitted again on the next run. As with migration IDs, Behemoth owns no record beyond the staging folder.

## Limits of custom migrations

These limits apply:

- No safe schema-only use yet. The differ converges on the declared schema regardless of custom migrations, so with only schema operations available:
	- a custom operation that overlaps the declared schema (for example adds a column the registry also declares) is generated by the differ as well, because the diff runs before the custom migration is applied. The change is then applied twice, on both paths. If the custom operation happens to reuse the generated operation's ID, the collision check rejects the migration instead;
	- a custom operation that goes beyond the declared schema (for example an index the registry doesn't declare) is planned for removal on the next run on the managed path. The snapshot diff tracks extras, so an extra index or foreign key is dropped and an extra column is raised as a drop issue. The generate-only path ignores live extras (`trackExtraColumns = false`), so the change survives there, as a side effect of that rule.

	A custom migration must therefore end at the declared schema. It is meant for steps the differ can't infer, ordered relative to generated operations, and those are mostly data steps.
- Deferred: data operations. `SchemaOperation` has only structural kinds, so the backfill use case named above is not expressible yet. The intended shape is an `OpExec` kind carrying per-driver SQL and an optional `Down`. Drivers execute and render it like any other operation, and it leaves the snapshot untouched.
- Deferred: custom migrations declared by a plugin, see [Declaration of a custom migration](#declaration-of-a-custom-migration).

## Invariants

These invariants hold:

- The name of a custom migration is permanent. It is the only record of what was emitted: a renamed migration is emitted again, and a reused name is never emitted.
- A custom migration ends at the declared schema. The planner would otherwise undo its change on the next run, or apply it twice.
