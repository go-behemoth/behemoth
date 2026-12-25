# Command line

`behemoth generate` compares the tables your application declares with your database, and writes the migration that makes the database match.

```bash
behemoth generate            # show the next migration
behemoth generate -confirm   # write it to your migrations folder
```

`behemoth migrate` applies it, for applications that let Behemoth apply their migrations.

When a difference has more than one answer, such as a column that becomes shorter, `generate` asks you in your terminal, or takes the answer from `-answer`. See [Questions](#questions).

The command reads your plugins, your schema, and your migration settings from your own code. You don't describe them a second time in a config file.

`behemoth secret generate` prints a new master secret, a webhook secret with `-webhook`, or the key of a calling service with `-service`. It needs no setup and works in any directory. See [`secret generate`](#secret-generate).

Experimental: the command line is a first version, with a ready-made setup for PostgreSQL and MySQL. See [Limits](#limits) for what it does not cover.

## Setup

`generate` and `migrate` need two things from your application: what it declares, and how to reach its database. You give them both as functions.

### 1. Put your setup in a package

Create a file named `behemoth.go` in a package other than `main`, with these two functions:

```go
// internal/auth/behemoth.go
package auth

import (
	"context"

	"github.com/go-behemoth/behemoth/migration"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/storage/adapters/postgres"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
)

// Prepare returns what the application declares. It opens no connection.
func Prepare() (*engine.PreparedApp, error) {
	plugins := []core.Plugin{emailpassword.New(emailpassword.Options{})}
	return engine.Prepare(plugins, engine.PrepareConfig{
		Migration: migration.MigrationConfig{FolderPath: "migrations"},
		Schema:    declareSchema, // your own tables, if you have any
	})
}

// MigrationBackend opens the database the command compares with.
func MigrationBackend(ctx context.Context, app *engine.PreparedApp) (migration.Backend, error) {
	db, err := OpenDB(ctx) // your own function: sql.Open and a ping
	if err != nil {
		return migration.Backend{}, err
	}
	return postgres.MigrationBackend(db, app.Resolver), nil
}
```

On MySQL, return `mysql.MigrationBackend(db, app.Resolver)` instead, from `github.com/go-behemoth/behemoth/storage/adapters/mysql`. For another database, see [Other databases](#other-databases).

Your server calls the same `Prepare` and passes its result to `Boot`:

```go
app, err := auth.Prepare()
// ...
db := postgres.NewPostgresAdapter(sqlDB, app.Resolver)
inst, err := engine.Boot(ctx, app, db, engine.BootConfig{ /* ... */ })
```

Because both start from one function, the tables a migration creates are the tables your server reads. `MigrationBackend` is the only code you write for the command alone.

Keep `Prepare` free of connections and secrets. The command calls it before it opens the database, and a migration needs none of `Boot`'s settings (crypto, sessions, and mail).

### 2. Install the launcher

```bash
go install github.com/go-behemoth/behemoth/cmd/behemoth@latest
```

### 3. Run it where your application runs

```bash
cd my-app
behemoth generate
```

The command resolves a relative `FolderPath` such as `"migrations"` against the directory you run it in, as your own binary does. If you run it from another directory, it starts a second migrations folder there.

## `generate`

```
$ behemoth generate
Migration 0001 ready (not yet written). Re-run with --confirm to write it to migrations.

0001, 31 operation(s):
  create table accounts
  add index idx_accounts_user_id on accounts
  add index uq_accounts_provider_account on accounts
  ...
  create table users
  add foreign key fk_accounts_user on accounts
  add foreign key fk_notes_user on notes
  add foreign key fk_reserved_values_user on reserved_values
  add foreign key fk_sessions_user on sessions
```

Without `-confirm`, the command writes nothing except the draft file described below. With `-confirm`, it writes two more files to your migrations folder:

| File | Holds |
| --- | --- |
| `0001_create_accounts_and_9_more.json` | The migration as Behemoth records it. Keep it in the folder, because the next migration's number comes from it. |
| `0001_create_accounts_and_9_more.sql` | The same migration as a script for your database. Apply this one with your own tool, such as `psql`. |

The name after the number says what the migration does. Behemoth derives it from the schema operations:

| Migration | Name |
| --- | --- |
| One operation | `0002_add_column_users_plan` |
| Several operations on one table | `0003_alter_notes` |
| New tables only | `0001_create_users_sessions_tokens`, or `0001_create_accounts_and_9_more` beyond three |
| Changes across tables | `0004_update_notes_users` |

Only the number identifies a migration. You can't choose the name.

`generate` never changes your database.

After you apply a script, run `behemoth generate` again. When the database matches your declarations, it answers:

```
No schema changes detected.
```

### Questions

Some differences have more than one answer. If a column becomes shorter in your declaration, Behemoth can alter it, which may reject existing rows, or leave it as it is. `generate` asks you:

```
$ behemoth generate
1 question needs an answer. Each answer is saved to migrations/draft.json as you give it.

Question 1 of 1 (alter_column_users_plan)
users: Column "plan"'s definition narrows (may reject or truncate existing data): length 32 -> 16.

  1) Apply alter
  2) Leave as-is (default)
Answer [2]: 1

Migration 0002 ready (not yet written). Re-run with --confirm to write it to migrations.

0002, 1 operation(s):
  alter column users.plan

Answers read from migrations/draft.json:
  alter_column_users_plan: Apply alter
To change an answer, edit the file and run the command again.
```

Type the number of an answer, or press Enter for the default. Each answer is saved to `draft.json` in your migrations folder as soon as you give it, so the answers you gave are kept if you stop the command with Ctrl+C. A question that has an answer isn't asked again.

The questions go to stderr and the rest of the output to stdout, so they still show when you redirect the output to a file.

#### A column that may be renamed

If you replace a column with one of the same type and length, `generate` asks whether you renamed it:

```
Question 1 of 1 (rename_column_notes_title_to_heading)
notes: Column "title" appears renamed to "heading".

  1) Rename title -> heading
  2) Drop old, add new independently
  3) Keep title, add heading (default)
Answer [3]:
```

A rename keeps the values. The other two answers add `heading` without them. If you keep `title`, its values stay there, and the next run asks whether to drop it.

If several old columns match, you can't pick a rename. You drop all of them or keep all of them, and the new column is added either way.

If an old column is `NOT NULL` and has no default, the question warns you that every insert into the table fails while the column stays.

#### A primary key that changes

The only change Behemoth can make to an existing table's primary key is to rename one of its columns. When the declared key column has the same type and length as the old one, `generate` asks whether you renamed it. The rename is the only answer, and there is no default:

```
Question 1 of 1 (rename_column_badges_id_to_badge_id)
badges: Column "id" appears renamed to "badge_id". It is in the primary key, where a rename is the only change behemoth can make.

  1) Rename id -> badge_id
Answer:
```

For any other change, `generate` and `migrate` stop with the error code `primary_key_change` before they write or apply anything:

```
badges: the primary key changes from "id" to "badge_no". The only change to a primary key that behemoth can make is to rename one of its columns, one at a time. For another key, declare a table with a new name and copy the rows into it
```

To give a table another key:

1. Declare a table with a new name and the new key, next to the old one.
2. Generate and apply the migration that creates it.
3. Copy the rows with your own SQL, and change your code to use the new table.
4. Remove the declaration of the old table. Behemoth never drops a table, so drop it yourself.

If you apply scripts with your own tool (`migration.PathGenerateOnly`), you can also change the key in the database yourself. `generate` compares your declarations with the database, and accepts the key once they match.

#### Without a terminal

The command asks only when its input is a terminal. In CI, in a script, or in a container started without a TTY, a run with a question that has no answer stops with exit code 1 and lists the question:

```
behemoth generate: 1 question has no answer:

  alter_column_users_plan
  users: Column "plan"'s definition narrows (may reject or truncate existing data): length 32 -> 16.
    "chosen": 0  Apply alter
    "chosen": 1  Leave as-is (default)

Answer in a terminal, with -answer, such as -answer 'alter_column_users_plan=Leave as-is', or by setting "chosen" in migrations/draft.json (and deleting "stale" where it is set). Then run the command again.
```

`-no-input` makes the command behave this way in a terminal too, for a script that you run from one:

```bash
behemoth generate -confirm -no-input
```

#### Answer on the command line

`-answer` answers a question without a terminal, in a script or in CI. Give the question's id and the label of one of its options, and repeat the flag for each question:

```bash
behemoth generate -confirm -answer 'alter_column_users_plan=Apply alter'
```

The answer works like one given at the prompt:

- The label is compared without regard to case.
- The answer is saved to the draft file, so a later run reads it there. It replaces an answer the file held.
- In a terminal, the command asks only the questions that the flags leave open.

The command refuses an answer for a question the run doesn't raise, or with a label that isn't one of the question's options, and exits with code 1:

```
behemoth generate: the answer "Alter" for alter_column_users_plan is not one of its options: "Apply alter", "Leave as-is"
```

A value without `=`, or an id given twice, is a usage error, with exit code 2.

#### The draft file

The draft file holds each question, its options, and its answer. `chosen` is the position of the answer in `options`, counted from 0. It is `null` until the question is answered. `default` is the answer Behemoth suggests, the one Enter picks, or `-1` when it suggests none:

```json
{
  "entries": [
    {
      "id": "alter_column_users_plan",
      "table": "users",
      "description": "Column \"plan\"'s definition narrows (may reject or truncate existing data): length 32 -> 16.",
      "options": ["Apply alter", "Leave as-is"],
      "default": 1,
      "chosen": null
    }
  ]
}
```

To answer without a terminal, set `chosen` and run the command again.

If the options of an answered question change, for example because a new candidate for a rename appears, the entry gets `"stale": true` and a note. In a terminal, the question is asked again. In the file, check `chosen` against the new options, then delete `stale`.

Commit the file with your migrations. A "Leave as-is" answer stays in it, and a run without a terminal, such as one in CI, reads it instead of stopping on the question again.

#### An answer is used once

An answer that changes your database, such as "Apply alter", is used once. When `generate -confirm` writes the migration, it removes that answer from the file and says so:

```
Migration 0002 written to migrations/0002_alter_column_users_plan.json, with its script at migrations/0002_alter_column_users_plan.sql. Hand off the script to your own migration tool. The 1 answer(s) it used were removed from the draft, so a later change to the same column is asked again.
```

A later change to the same column is a new question. A "Leave as-is" answer stays in the file, so a column you chose to leave as it is isn't asked about again.

## `migrate`

`migrate` is for an application whose `MigrationConfig.Path` is `migration.PathManaged`. There Behemoth applies the migrations itself and keeps a record of them in two tables of its own.

```bash
behemoth generate -confirm   # write the next migration, for you to review
behemoth migrate             # show the migrations that are waiting
behemoth migrate -confirm    # apply them, in order
```

`generate` works as described above, with one difference: while a written migration is unapplied, it generates no further one and tells you to run `migrate` first.

The `.sql` file is there for you to read. `migrate` applies the migration from the `.json` file, so editing the script changes nothing. If you run the script yourself, Behemoth's record does not include it, and the next `migrate` tries to apply the migration again.

`migrate` never writes a migration. It applies those that are waiting, and answers `Nothing to apply` when there is none.

On SQLite, MySQL, and SQL Server, some statements depend on the database as it is when they run. Before `migrate` applies a migration, it compares the script with the database. If the two no longer match, it writes the script again and stops before that migration. Review the script, then run `migrate` once more. On PostgreSQL, the script depends on the migration alone, so this does not happen.

On the default path, `migrate` fails with an error that names the path. There you apply the files with your own tool.

### Use one folder for every database

Commit the migrations folder. The same files set up every database of your application, such as a developer's, the one of a CI run, and the one in production. One run applies every migration that the database lacks:

```
3 migrations applied: 0002, 0003, 0004.
```

Behemoth applies and records each migration on its own. If one fails, those before it stay, and the error names the one that failed. The next run starts with it.

On MySQL, a migration that fails partway needs a repair before the next run. See [Repair a MySQL migration that stopped partway](#repair-a-mysql-migration-that-stopped-partway).

On PostgreSQL, MySQL, and SQL Server, several runs can start at the same time, for example one for each replica of your service. Each migration is still applied once.

`migrate` stops with an error, and changes nothing, in these cases:

- Tables without a record: the database has tables that the files create, but no migration is recorded in it. This happens when somebody runs a script by hand, or when a first run stops partway on MySQL. No command records a migration as applied, so create the database again.
- A gap: the database has a later migration, such as `0003`, and lacks an earlier one, such as `0002`.
- Two files with one number: see [Merge branches that each have a migration](#merge-branches-that-each-have-a-migration).

### Repair a MySQL migration that stopped partway

MySQL can't undo the statements that a failed migration already ran. The migration is not recorded, so the next `migrate` starts it from its first statement and fails there, for example with "Table 'accounts' already exists". To repair the database, follow these steps:

1. Find the operations that stay applied. The error of the failed run lists them. If the run was killed before it could print the error, compare the database with the migration's script, whose statements run in order.
2. Undo these operations by hand. If the database was empty before the run, you can create it again instead.
3. Remove the cause of the failure.
4. Run `migrate -confirm`.

A run that Kubernetes stops at the deadline of its Job can leave the database in this state too. Set a deadline longer than your slowest migration takes.

### Merge branches that each have a migration

`generate` numbers a migration after the last file in the folder. When two branches each generate one, both get the same number, and Git merges the two files without a conflict. `generate` and `migrate` then fail with an error that names both files. To resolve it, follow these steps:

1. Choose the migration to keep. If one of the two is already applied to a shared database, keep that one.
2. Delete the `.json` file and the script of the other migration.
3. If your development database has the deleted migration, create the database again.
4. Run `behemoth migrate -confirm`.
5. Run `behemoth generate -confirm`. It writes the changes of the deleted migration under the next number.

### Start with a database that has tables

If your database already holds some of the declared tables when you start, the first migration `generate` writes is a baseline, `0000_baseline.json`. It describes those tables as they are. `migrate -confirm` records it without changing the database. If the database changes between `generate` and `migrate`, `migrate` refuses the baseline and asks you to generate and review it again.

A baseline doesn't create its tables. To set up another database, first create them with the tool that made them, then run `migrate -confirm`. It records the baseline and applies the migrations after it. If one of the tables is missing or differs from the baseline, `migrate` names it and changes nothing.

### Migrate without a migrations folder

Experimental: this mode is new, and its options can still change.

If nobody can run `generate` and commit its files before a deployment, let `migrate` do both steps. Set `NoFolder`, and leave `FolderPath` out:

```go
Migration: migration.MigrationConfig{Path: migration.PathManaged, NoFolder: true},
```

Behemoth then keeps its history in the database alone:

```bash
behemoth migrate             # show the next migration and its SQL, and change nothing
behemoth migrate -confirm    # plan it again, and apply it
```

One run sets up an empty database, or brings an older one up to date, however many changes lie between. `generate` fails, since it has nowhere to write.

On PostgreSQL and MySQL, several runs can start at the same time, for example one for each replica of your service. One applies the migration. The others wait for it, plan again, and find nothing left to do.

A change that can lose data, such as a shorter column, stops `migrate` before it changes anything. The command lists the question and its options, as `generate` does, but it never prompts. Run it again with an answer, which holds for that run alone:

```bash
behemoth migrate -confirm -answer 'alter_column_users_plan=Apply alter'
```

With the answer `Leave as-is`, the column stays as it is, and `migrate` lists it in its output. The next run asks again.

A column that nothing declares anymore, such as one of a plugin you removed, stays in the database with its data. `migrate` lists these columns on every run, and drops one when you ask for it:

```bash
behemoth migrate -confirm -answer 'drop_column_users_username=Drop column username'
```

One kind of undeclared column does stop the run: `NOT NULL`, with no default, and not numbered by the database. Every insert into its table would fail.

If you add a column with the same type and length as an undeclared one, `migrate` asks whether it's a rename. Besides the rename, you can drop the old column, or keep it and add the new one.

If you call `migration.Migrate` from your own code, pass the same answers in `RunOptions.Answers`. `RunOptions.Leave` lists questions, by ID, that every run settles without losing data. You can keep that list in a configuration file.

An ID in `Leave` names a column, so it also settles the question about a later change to that column. Read `RunResult.Left`, which lists the columns that differ from what you declare because they were left as they are. `migrate` prints the same list.

To keep your application from starting before `migrate` has run, see [Check the database before your application starts](#check-the-database-before-your-application-starts).

This mode has these limits:

- The SQL isn't kept. `migrate` prints the SQL it runs. Keep that output if you need a record of it.
- The preview isn't pinned. If your declarations or the database change after you read the output of `migrate`, `migrate -confirm` runs other SQL.
- No custom migrations: `Prepare` refuses `PrepareConfig.Migrations`. Only the files of a folder record which ones ran.
- No existing tables: if the database has some of your declared tables and no record of a migration, `migrate` names them and stops. Use a folder for such a database.
- A run that stops partway on MySQL needs a [repair](#repair-a-mysql-migration-that-stopped-partway). Without a folder there is no script to compare the database with, so keep the output of `migrate`. After a first run that stopped, the next `migrate` finds the tables it created and stops.
- No way back to a folder: you can move a database from a folder to `NoFolder`. A folder can't take over again, since it lacks the migrations that ran without it.

## `secret generate`

`secret generate` prints a new master secret: 32 random bytes from Go's `crypto/rand`, as 64 hex characters on one line. It calls none of your code, so it needs none of the setup above:

- The launcher runs it in any directory, without the Go toolchain.
- A program of your own that calls `cli.Main` or `cli.Run` runs it without calling `Prepare` or `MigrationBackend`.

Write the secret where your secret source reads it. `secretsource.Dir` reads each version from a file named by its number, such as `secrets/2`, and `secretsource.File` reads one file. Both remove the newline at the end. Outside Windows, they refuse a file that other users can read, so create the file under `umask 077`, which gives it mode `0600`:

```bash
(umask 077; behemoth secret generate > secrets/2)
```

`secretsource.Env` reads every version from one variable that you name, each secret after its number, and the current version from another:

```bash
export BEHEMOTH_SECRETS="1:$(behemoth secret generate)"
export BEHEMOTH_SECRET_CURRENT=1
```

The key manager takes a master secret of at least 32 bytes. If your `crypto.Config` raises `KeyManager.MinSecretBytes` above 32, make a longer secret another way, such as `openssl rand -hex 64`.

[Secrets](secrets.md) covers choosing a source for the secret, setting it up, and rotating it.

### Webhook secrets

With `-webhook`, the command prints a secret that signs the requests Behemoth posts to another service. The secret is `whsec_` followed by 32 random bytes in standard base64, the form that the [Standard Webhooks](https://www.standardwebhooks.com/) libraries take:

```bash
(umask 077; behemoth secret generate -webhook > webhook-secret)
```

Give the same secret to the service that receives the requests, which checks the signatures with it. [Post messages to a URL](message-posting.md) shows both sides. Don't use a master secret for this: whoever holds the master secret can derive every key Behemoth uses.

### Service keys

With `-service`, the command prints a key for a service that calls Behemoth, `bhsvc_` followed by 32 random bytes as 64 hex characters:

```bash
(umask 077; behemoth secret generate -service > support/1)
```

[Service keys](service-keys.md) shows where the key goes. `-webhook` and `-service` can't be used together.

## How the launcher finds your code

The launcher looks for a file named `behemoth.go` in the current directory and the directories below it. The package that file is in must export `Prepare` and `MigrationBackend`.

It does not look in directories whose name starts with `.` or `_`, in `testdata` or `vendor`, or in a directory that is another Go module.

If your setup is somewhere else, or the search finds more than one, name the directory:

```bash
behemoth -app ./internal/auth generate
BEHEMOTH_APP=./internal/auth behemoth generate
```

`-app` goes before the command.

The launcher then builds a small program inside your module and runs it:

```go
func main() { cli.Main(auth.Prepare, auth.MigrationBackend) }
```

As a result:

- It needs the Go toolchain. `go` must be on your `PATH`, as it is where you develop.
- Your module decides the version. The commands that run are those of the Behemoth version in your `go.mod`. Updating the launcher does not change them.
- Nothing is written into your source tree. The launcher builds the program in a temporary directory, and the program can still import a package under `internal/`.

`secret generate` is the exception to the first two. The launcher runs that command itself, with the Behemoth version you installed the launcher from. The command needs neither the Go toolchain nor your module.

## Without the launcher

Write the program yourself, once:

```go
// cmd/behemoth/main.go
package main

import (
	"github.com/go-behemoth/behemoth/cli"

	"example.com/my-app/internal/auth"
)

func main() { cli.Main(auth.Prepare, auth.MigrationBackend) }
```

```bash
go run ./cmd/behemoth generate
```

Use this where there is no Go toolchain, for example when you build the binary into your image, and in a module that vendors its dependencies. The launcher's program is not part of your code, so `go mod vendor` leaves out the `cli` package and the launcher's build fails.

To offer the commands from your application's own binary, call `cli.Run` with the arguments and use its result as the exit code:

```go
if len(os.Args) > 1 && os.Args[1] == "behemoth" {
	os.Exit(cli.Run(ctx, os.Args[2:], os.Stdin, os.Stdout, os.Stderr, auth.Prepare, auth.MigrationBackend))
}
```

## Exit codes

The commands exit with one of these codes:

| Code | Meaning |
| --- | --- |
| 0 | The command ran. It found changes or it found none, or `secret generate` printed a secret. |
| 1 | It failed: `Prepare` returned an error, the database could not be reached, a question has no answer and nobody could be asked, an `-answer` was refused, or the migration could not be built. `migrate -confirm` also returns 1 when it leaves a migration for you to review again. `secret generate` fails when it can't read random bytes or write the secret. |
| 2 | Unknown command, unknown flag, a malformed `-answer`, or an argument it did not expect. |

The launcher returns the command's own exit code. It returns 1 itself when it cannot find or build your setup.

## Other databases

`postgres.MigrationBackend` and `mysql.MigrationBackend` are ready-made. For SQLite or SQL Server, fill `migration.Backend` yourself from the module's driver. `generate` needs `Introspector`, and `Renderer` for the script. `migrate` also needs `Driver` and `DB`: the module's driver and its adapter:

```go
func MigrationBackend(ctx context.Context, app *engine.PreparedApp) (migration.Backend, error) {
	db, err := OpenDB(ctx)
	if err != nil {
		return migration.Backend{}, err
	}
	driver := sqlserver.NewSQLServerDriver(db, app.Resolver)
	return migration.Backend{Introspector: driver, Renderer: driver, Close: db.Close}, nil
}
```

With GORM or Bun, take the `*sql.DB` your ORM holds and build the backend of the database underneath.

### Apply a MySQL script

A MySQL script holds several statements. The `mysql` client runs them all in one call:

```bash
mysql --host=127.0.0.1 --user=root --password behemoth < migrations/0001_create_accounts_and_9_more.sql
```

From Go, `github.com/go-sql-driver/mysql` runs a script in one `Exec` only when the DSN has `multiStatements=true`. That setting lets one call run several statements, so leave it off the connection your application's queries use, and set it only on the one that applies migrations.

MongoDB has no migrations. See [MongoDB](./mongodb.md).

## Without the command line

`migration.Generate` and `migration.Migrate` are what the commands call. Use them from your own code, for example in a test that fails when a migration is missing:

```go
res, err := migration.Generate(ctx, app.Migration, app.Declared(), backend, migration.RunOptions{Confirm: false})
// res.Status is migration.StatusNoChanges when the database matches
```

### Check the database before your application starts

`migration.MissingTables` returns the declared tables and columns that the database lacks. Call it before `engine.Boot`, so that an application doesn't start on a database that still needs a migration. Without the check, it starts, and the first request that uses the missing table fails.

```go
missing, err := migration.MissingTables(ctx, app.Declared(), backend)
if err != nil {
	return err
}
if len(missing) > 0 {
	for _, m := range missing {
		log.Printf("the database lacks the %s", m)
	}
	return errors.New("the database needs a migration")
}
```

Each entry prints what is missing under its name in the database:

```text
the database lacks the table two_factor_methods
the database lacks the columns users.username, users.display_username
```

The check works on both migration paths and changes nothing. It reads `Backend.Introspector` and no other field, so on SQLite or SQL Server you can pass `migration.Backend{Introspector: driver}`.

It looks for names only. A column of another type, or a missing index, passes: `migration.Generate` reports those on the generate-only path. Tables and columns that nothing declares pass too. During a rolling upgrade, the old version can therefore still start on a database that the new version has migrated.

## Limits

The command line has these limits:

- No vendored modules: the launcher can't build in a vendored module. Use the hand-written program.
- Moved files: migration numbers come from the files in your migrations folder. If you move a generated `.json` out of it, the next migration gets its number again.
- Answers while a migration waits: on the managed path, while a written migration waits for `migrate`, `generate` plans nothing, so it reads no `-answer`. Run `migrate -confirm` first.

The [examples/cli](../../examples/cli) directory holds a complete application set up this way.
