# 0018. Migrate a database without a migration folder

- **Status:** Proposed
- **Date:** 2026-12-19
- **Affects:** `migration` (`MigrationConfig`, `Migrate`, `RunOptions`, `RunResult`, an optional driver interface, a new read-only check), the PostgreSQL, MySQL, and SQL Server drivers, and later the `migrate` and `serve` commands of the standalone service

## Context and problem

On the managed path (`PathManaged`), two commands with a review between them bring a database up to date. `generate` compares the declared tables with the snapshot in the database and writes the next migration to a folder. A developer reviews and commits it, and `migrate` applies it. The database keeps the ledger, which lists the applied migrations, and the snapshot, which holds the declared schema as of the last one.

The standalone service has no developer between the two commands. Its schema depends on its configuration file, since the file chooses the plugins, so one image can't ship one set of migrations (L71). Its `migrate` runs unattended, as a Kubernetes Job or an init container, before a rollout.

The folder is in the way there:

- A folder with two or more migrations can't set up an empty database. `migrate` refuses it, so a folder committed for one environment doesn't set up the next one (M53).
- With the folder lost, `generate` and `migrate` both refuse to run on a database that has a ledger.

Three more facts shape the design. The first and the last come from probes on 2026-12-19, on PostgreSQL and MySQL:

- Two runs at once do no harm. One applies the migration. The other fails with the database's own error, such as a table that already exists.
- Planning never drops a table that is no longer declared: it only looks at declared ones. A column that is no longer declared is a question, "Drop column" or "Leave as-is", and a run with an open question stops. Going back from a file with the `username` plugin to one without it raised two such questions, so the older release's `migrate` stops, and a rollback with it. The columns that Behemoth's plugins add to `users` are all nullable, so an insert works without them.
- MySQL can't roll back DDL. A run that failed after 26 of 30 operations left them in place with nothing recorded. Every later run failed on the first table, which already existed, also after the cause of the failure was gone.

## Decision drivers

In priority order:

1. No run loses data without an explicit answer for that change.
2. An empty database, and one that is several releases behind, reach the declared schema in one unattended command.
3. A rollback to an older release or an older file isn't blocked by its own `migrate`.
4. The schema, the ledger, and the snapshot agree after every run on a database with transactional DDL.
5. An operator can read the SQL before it runs.
6. An application that uses a folder sees no change.

## Options considered

### Option A: a folder that the operator commits and mounts

The operator runs `generate` with the new image and file, commits the result, and mounts the folder into the Job.

- **Pros:** The review is a pull request. Every environment runs the same file. The only change in `migration` is the fix for M53.
- **Cons:** Each new image and each change of the plugins takes a generate against a database, a commit, and a mount before the rollout.
- **Fails when:** an operator deploys the image to an empty database with a file of their own and expects it to start, which is what the service is for.

### Option B: a folder on a volume

One Job runs `generate` and `migrate` against a folder on a persistent volume.

- **Pros:** No new code.
- **Cons:** The volume has to outlive every Job, and belongs to one database. Nobody reviews the files.
- **Fails when:** the volume is lost. Both commands then refuse to run.

### Option C: migrations written by hand, shipped by each plugin

Each plugin ships an ordered list of SQL files for each database, and the ledger records each plugin's files.

- **Pros:** Every deployment runs the same reviewed SQL. Many services in other ecosystems work this way.
- **Cons:** Every plugin writes and tests its files for each database it supports, third-party plugins included. The declaration and the files describe the schema twice and can disagree. The migration engine, which derives one from the other, goes unused.
- **Fails when:** a custom build adds a plugin whose author wrote PostgreSQL files only, and the deployment runs MySQL.

### Option D: compare with the live database and apply

`migrate` introspects the live tables, as `generate_only` does, and applies the difference.

- **Pros:** It sees what somebody changed by hand. It needs no ledger and no snapshot.
- **Cons:** The live database can't say which columns Behemoth created, so an operator's own column and a removed plugin's look the same. A live column equals its declaration only after normalization, and a mistake in a driver's rules would become DDL that runs unreviewed.
- **Fails when:** a driver reads a column back in a form its rules don't cover. Each run then alters the column again.

### Option E: compare with the snapshot and apply

`migrate` compares the declared tables with the snapshot, as `generate` does today, and applies the result in the same run. Nothing is written to a folder.

- **Pros:** Planning, the drivers, the ledger, and the snapshot are used as they are. One run covers any number of releases.
- **Cons:** No file in a repository shows what will run or what ran. A change made by hand goes unnoticed, as on the managed path today.
- **Fails when:** an application has migrations written by hand (`CustomMigration`). Only the files record which ones ran.

## Decision

Chosen - Option E, as a setting of the managed path: `MigrationConfig.NoFolder`. `PathGenerateOnly` and the managed path with a folder stay as they are.

```go
type MigrationConfig struct {
	// ...
	NoFolder bool // PathManaged only: Migrate plans and applies in one run
}

type RunOptions struct {
	// ...
	Answers map[string]string // for this run: option labels, by question ID
	Leave   []string          // question IDs that every run answers with the option that loses nothing
}

type RunResult struct {
	// ...
	Script     string     // the migration's SQL
	Questions  []Question // the questions that have no answer
	Undeclared []Question // for each column that stays although nothing declares it, the question that drops it
	Left       []Question // for each column left different from its declaration, the question that changes it
}
```

**Running.** `Migrate` plans from the snapshot. Without `Confirm` it returns the migration and its script, and changes nothing. With `Confirm` it plans again and applies the result. `Generate` returns a configuration error, since it has nowhere to write. So does `Prepare` for `NoFolder` with a `FolderPath`, with `PathGenerateOnly`, or with a custom migration. So does `Migrate` with a `RunOptions.Presenter`: a presenter keeps its answers in a draft file for a later run.

**What the database holds** decides where a run starts:

| Ledger | Declared tables that exist | `Migrate` |
| --- | --- | --- |
| no table, or no row | none | plans everything from scratch |
| no table, or no row | one or more | refuses, and names the tables: another tool made them, or an earlier run on MySQL stopped partway |
| rows, and a snapshot of the last one | any | plans the difference from the snapshot |
| rows, and a snapshot that is missing or of another migration | any | refuses: the two disagree |

**Numbering and two runs at once.** The new migration's number is the snapshot's version plus one. Two runs that planned from the same snapshot pick the same number, and the ledger accepts it once. When applying fails, the run reads the snapshot again. If its version has moved, another run was faster, and this run plans again. It then finds nothing to do, or only what its own declaration adds. If the version hasn't moved, the run returns the error.

Another run can also finish, or be halfway, while this one is still working out where to start. It then sees a ledger and a snapshot that disagree for a moment. On MySQL, it can also see new tables with no ledger row yet, which looks like a run that stopped partway. Before it refuses for either reason, the run takes the migration lock, gives it back, and reads the database again. It refuses when nothing has changed. The lock is the driver's, so an optional interface, `MigrationWaiter`, gives access to it.

**Questions.** An open question stops the run, as today, and the result lists it with its options. `Answers` settles one run, and an answer to a question that the run doesn't raise is an error. `Leave` is for answers that a configuration file keeps. It can only leave things as they are, and an ID that the run doesn't raise is ignored. A column that either of them leaves different from its declaration is in `Left`, on every run: the ID of a question doesn't name the change, so one in `Leave` can settle a change that nobody has seen. A run that plans again keeps its answers: when the faster run has settled a question, the answer for it isn't an error. The result comes with the error: its status is `open_questions`, and `Questions` holds the open ones.

**A possible rename.** A column that stays can look like the old name of a new one, when the two have the same type and length. The question offers a rename, a drop and an add, or "Keep `<old>`, add `<new>`", with a folder and without one. `Leave` picks the last. "Leave as-is" isn't offered, since it would leave the declared column out of the database. A column of the primary key can only be renamed, so its question has that one option, and `Leave` can't settle it. The question has to stay: adding the new column without a word would make a real rename look like lost data.

**Columns that nothing declares anymore.** They stay, and the result lists them in `Undeclared`. They raise no question unless `Answers` asks for the drop, as in `drop_column_users_username` with the label `Drop column username`. With a folder, each of these columns is a question, as today.

One kind of column is the exception: `NOT NULL`, without a default, and not numbered by the database itself. Nothing fills it anymore, so every insert into its table would fail. It stays a question, and the question says so. "Leave as-is" is then accepted from `Answers` and not from `Leave`, so that a configuration file can't settle it for good. The same goes for the old column of a possible rename. A group of columns that could each be the old name also needs an answer for the run, because its question's ID (`rename_group_users_group_1`) doesn't name them. The definition comes from the snapshot.

**Check at start.** A new function compares the declared tables with the live database through the `SchemaIntrospector`, and returns the declared tables and columns that are missing. It changes nothing and works on both paths. The service's `serve` refuses to start while something is missing.

## Rationale

Option E meets driver 2 with what the managed path already has. The snapshot holds the whole schema, so the distance to the declaration is one difference, whatever the number of releases between them. An empty database is the case where the snapshot is empty.

Options A and B keep the file, and with it the two refusals that a deployment runs into. Option A is still the better choice for a team that wants its SQL reviewed in a pull request. `generate_only` gives it that, and the service offers both paths. Option C trades the engine for hand-written files per plugin and database, and its cost falls on every plugin author. Option D loses the difference between an operator's column and Behemoth's, which driver 1 depends on.

Leaving undeclared columns meets driver 3 and breaks no other. Nothing is lost by a column that stays. Dropped tables already work this way, and so does `generate_only`, which ignores extra columns. The alternative is to stop on each one. A rollback would then need an answer that the older file can't hold, because nobody knew the question when the file was written.

`Leave` holds no answer that drops, renames, or narrows, because a lasting answer outlives its question. A question's ID names only the column, such as `alter_column_users_plan`. An "Apply alter" kept in a file would also approve the next narrowing of that column, unseen. The draft file drops its used answers for the same reason.

The number follows the snapshot and isn't read from the ledger. A run that planned from an old snapshot and then read a newer number from the ledger would be accepted, and would overwrite the snapshot with one that lacks the other run's change.

## Consequences

- **Gains:**
  - One command sets up an empty database, and brings any older one up to date.
  - A rollback's `migrate` succeeds when the newer release only added tables and nullable columns.
  - Several replicas can run `migrate` in an init container at once.
- **Costs and risks:**
  - No repository holds the migrations. The ledger records each one's number and time. Its SQL is in the output of the run that applied it and nowhere else.
  - The SQL that a run without `Confirm` printed is not pinned. When the image, the file, or the database changes before the confirmed run, other SQL runs.
  - On MySQL, a run that stops partway needs a person. They undo the operations that the error lists, or drop the database if it was new, and run again. An image that starts `migrate` with a short deadline makes this more likely.
  - A rollback can still stop on a question, such as a column that the newer release made longer. `Leave` settles it. It also drops the indexes that the newer release added, as any run does today, and the next upgrade creates them again.
  - Columns of removed plugins pile up until somebody asks for the drop.
  - Moving from a folder to `NoFolder` works, since the database holds the ledger and the snapshot. Moving back doesn't: the folder would lack the migrations that ran without it.
  - A database whose tables another tool created can't start on this path. With a folder, the managed path records such tables in a baseline.
  - The snapshot knows only what Behemoth created. A `NOT NULL` column that somebody added to a table by hand makes inserts fail, and neither `migrate` nor the check at start reports it.
  - The check at start finds missing tables and columns. It doesn't report a missing index or a column of another type.
- **Follow-up work:** in this order:
  1. `NoFolder`, the state table, the script in the result, and the refusals.
  2. `Answers`, `Leave`, and `Undeclared`.
  3. Planning again when another run was faster, and waiting for a run that is still applying before the refusals of the state table.
  4. The check at start.
  5. Docs: `migration_design_decision.md`, `cli.md`, and the API docs.

  Container tests on PostgreSQL and MySQL cover an empty database, an added plugin, a removed plugin, a rollback and the upgrade after it, a database that a folder started, two runs at once, and a run that stops partway.

## Invariants

- Without a folder, a migration's number is always the version of the snapshot it was planned from, plus one. The ledger's refusal of a second row is what keeps two runs apart.
- Nothing that a configuration file keeps can approve a drop, a rename, or a narrowing. Each needs an answer for the run that makes the change.

## Revisit when

- Users ask for a reviewed migration to be the one that runs. A run could then take the hash of the script that was printed, and refuse another one.
- Users ask which SQL ran in the past. The ledger can then store the operations.
- A MySQL deployment gets stuck on a run that stopped partway. The driver would need to record each operation as it runs.
- An application that uses `NoFolder` needs a custom migration. The ledger would have to record its name.
- Somebody wants to adopt existing tables without a folder.

## References

- `migration/path_managed.go`: `RunManagedGenerate`, `RunManagedApply`, and `DetermineRunState`
- `migration/generator.go`: `buildMigrationPlan` and `nextMigrationID`
- `migration/planner.go`: which changes raise a question
- `migration/resolver.go`: `FilePresenter`, and `consumeAnswers` on why a used answer is dropped
- `storage/adapters/postgres/driver.go` (`inMigrationTx`) and `storage/adapters/mysql/driver.go` (`withMigrationLock`): the locks and the ledger row
- [`../migrations/migration_design_decision.md`](../migrations/migration_design_decision.md): the two paths, the run states, and *Apply order under best-effort atomicity*
- [`../plans/migration_questions.md`](../plans/migration_questions.md): *Stop an unattended run on an open question*, and step 6, answers as data
- `docs/ongoing.md`: L71 and M53
