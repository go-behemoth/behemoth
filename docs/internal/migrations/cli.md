# The command line

This document explains how `behemoth generate` reaches an application's declarations and its database: which parts exist, what each does, and why they are built this way. The migration pipeline the command drives is described in [`migration_design_decision.md`](migration_design_decision.md). This document also covers `behemoth secret generate`, the one command that needs no application.

The code lives in:

- `migration/backend.go`: `Backend`, `Generate`, `Migrate`, `RunOptions`, `DraftPath`
- `storage/adapters/postgres/backend.go`, `storage/adapters/mysql/backend.go`: `MigrationBackend`
- `cli/`: the commands, as a library
- `internal/migratecmd/`: `generate` and `migrate`, which `cli` and the standalone service run
- `cmd/behemoth/`: the launcher, the program a developer installs
- `internal/secretcmd/`: `secret generate`, which `cli`, the launcher, and the standalone service run
- `examples/cli/`: an application that uses both

`[Status]` This is a prototype. It has two migration commands, `generate` and `migrate`, and `secret generate`. Its dialect constructors are for PostgreSQL and MySQL. What is left out is listed under *Deferred*.

## The problem

A migration run needs the inputs below. Before the command line an application supplied all of them by hand (`examples/init/migrate.go`).

| Input | Where it lives | Can a command line derive it? |
| --- | --- | --- |
| Plugin tables and contributions | each plugin's `Declare` | No. It is Go code in the application's build. |
| Application tables, custom migrations | `PrepareConfig.Schema`, `PrepareConfig.Migrations` | No, for the same reason. |
| Folder, ledger table name, path | `PrepareConfig.Migration` | Yes, from `PreparedApp.Migration`. |
| Resolver, declared schema | the result of `Prepare` | Yes, `PreparedApp.Resolver` and `PreparedApp.Declared()`. |
| Database handle and dialect | the application's own code and the adapter module it imports | No. The DSN, the TLS settings and the driver are the application's. |
| Presenter, generator, runner | wiring | Yes. |

Two inputs can't be derived: how to prepare, and how to reach the database. Go links statically, so a `behemoth` binary installed with `go install` contains none of an application's packages and cannot load them at run time. A tool for a JavaScript library can import the user's config file when it runs. Here the application's code has to be compiled into the program that runs the command.

`Prepare` already separates what needs no connection from what does, so the first input is one call the application makes anyway. `Boot`'s configuration (crypto, sessions, mail, router) plays no part in a migration.

## The parts

```
behemoth generate
  cmd/behemoth        finds the setup package, builds a main for it, runs it
    cli.Main          parses the command, calls the application's two functions
      migration.Generate   picks the path's entry point, builds the dependencies
        RunGenerateCLI  introspect, plan, resolve, generate, write

behemoth migrate takes the same route to migration.Migrate and RunManagedApply.

behemoth secret generate
  cmd/behemoth        answers it itself, before it looks for the setup package
    secretcmd.Run     reads 32 bytes from crypto/rand, prints them as hex

A hand-written main takes cli.Main to the same secretcmd.Run, and calls
neither of the application's functions.
```

**`migration.Backend`, `migration.Generate`, and `migration.Migrate`.** `Backend` holds what the pipeline needs from one database: `Introspector`, `Renderer`, `Driver`, `DB`, and `Close`. `Generate` and `Migrate` take it with the configuration and the declarations, and do the wiring. They are described in the design document under *Entry points*. `postgres.MigrationBackend(db, resolver)` and `mysql.MigrationBackend(db, resolver)` fill a `Backend` from one `*sql.DB`.

**The `cli` package.** The commands as a library. An application gives it two functions:

```go
type PrepareFunc func() (*engine.PreparedApp, error)
type BackendFunc func(ctx context.Context, app *engine.PreparedApp) (migration.Backend, error)

func Main(prepare PrepareFunc, backend BackendFunc)                                                          // os.Args, os.Stdin, exits
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, prepare PrepareFunc, backend BackendFunc) int
```

`BackendFunc` receives the prepared application because the backend has to be built with its resolver. `Run` is `Main` without the process: tests call it, and an application can call it to offer the commands from its own binary.

`Run` answers `help` and `secret` without calling the application's functions, so the functions may be nil when the first argument is `help` or `secret`. `secret` goes to `secretcmd.Run`, described below.

**`generate` and `migrate`, in `internal/migratecmd`.** `cli.Run` picks the command, and `migratecmd` runs it. Its `Program` holds what differs between two programs that offer the commands: the name in the messages, flags of their own, the questions that every `migrate` run leaves, and the reasons printed when a command doesn't apply. `cli` names the fields of `MigrationConfig` there, because its user is the developer who set them. The operator of a service knows the keys of a file.

Each command is a `migratecmd.Command` value, and both run the same steps (`Command.Run`):

1. Parse the program's own flags, `-confirm` and `-answer`, and `-no-input` for `generate`, the command that asks its questions in a terminal (`asks`). An unknown flag, a malformed or repeated `-answer` (`answers.Set`), or a stray argument ends with the usage and exit code 2.
2. Call the `PrepareFunc`.
3. Ask the command whether it applies to `app.Migration` (`refuse`), before the database is opened. `generate` refuses `NoFolder`, and `migrate` refuses `PathGenerateOnly`. Each message names the other command. `migrate` also refuses `-answer` for an application with a migrations folder.
4. Call the `BackendFunc`, and call the backend's `Close` when the command ends.
5. For `generate`, put the draft's `FilePresenter` in `RunOptions.Presenter`, with the `-answer` values as its `Given` answers. Without `-no-input`, and with someone to answer on `stdin` (`answerer`), put a `PromptPresenter` over it instead. Its questions go to stderr. For `migrate`, put the `-answer` values in `RunOptions.Answers`.
6. Call `migration.Generate` or `migration.Migrate`. Warnings of the managed path go to stderr through a text logger.
7. Print core's message, then one line per operation of each migration (`describe`): those the run applied, or else those that wait (`concerned`). Then print the answers read from the draft file. With `NoFolder`, print the script and the undeclared columns instead of the answers.

Exit codes are 0 when the command ran, with or without changes, 1 when it failed or stopped on an open question, and 2 for a usage error. `migrate -confirm` also returns 1 when its result is `StatusAwaitingConfirmation`: a script or a baseline has to be reviewed again, and a deployment that runs the command must not go on without the migration.

**The launcher, `cmd/behemoth`.** The program that makes `behemoth generate` work in an application's directory. It contains no migration command. It builds this program inside the application's module and runs it:

```go
// Code generated by the behemoth launcher. DO NOT EDIT.

package main

import (
	"github.com/go-behemoth/behemoth/cli"

	app "example.com/shop/internal/auth"
)

func main() { cli.Main(app.Prepare, app.MigrationBackend) }
```

Its steps (`run` in `cmd/behemoth/main.go`):

1. Parse its own flags. `flag` stops at the first argument that is not a flag, which is the command. Everything from there on is passed through untouched, so `behemoth help` is answered by the application's `cli`, and `behemoth -h` by the launcher.
2. If the command is `secret`, pass the arguments after it to `secretcmd.Run` with `crypto/rand.Reader`, and return its exit code. This comes before the search for the go command and the setup, so `secret generate` works in any directory and without Go.
3. Find the setup package (`findApp`): the directory given with `-app` or `$BEHEMOTH_APP`, otherwise the one directory at or below the current one that holds a file named `behemoth.go`. The walk skips what the go command ignores (names starting with `.` or `_`, `testdata`), `vendor`, directories that hold another `go.mod`, and directories it can't read. No match and several matches are both errors that name `-app`.
4. Ask the go command about the package (`go list -json .`): its import path, its name and its files in the current build configuration.
5. Check the package (`checkEntryPoints`): it must not be `package main`, and its files must declare the functions `Prepare` and `MigrationBackend`. The check reads the files with `go/parser` and looks at names only. Wrong signatures are left to the compiler.
6. Write the main and an overlay file to a temporary directory, and build: `go build -overlay overlay.json -o <tmp>/behemoth-cli <setup package>/behemoth_cli_main`. The last argument is a directory that does not exist. The overlay tells the go command that the generated `main.go` is in it.
7. Run the binary in the current directory with the remaining arguments and the launcher's standard streams, and return its exit code.
8. Remove the temporary directory.

In `examples/cli`, `behemoth generate` takes about half a second with a warm build cache, the build and the link included.

`[Convention, important]` The launcher has no logic of its own. The commands that run are those of the behemoth version in the application's `go.mod`, the version that also boots the application. A newer launcher does not bring newer commands, and an older one does not hold them back. `secret generate` is the one exception, and runs from the launcher's own version. It reads nothing of the application, and prints the same forms, whichever version runs it: 64 hex characters, a `whsec_` secret with `-webhook`, or a `bhsvc_` key with `-service`. A launcher from before a flag existed refuses the flag. Keep it that way: a command whose output depends on the version belongs in `cli` alone.

`[Convention]` The launcher links no database driver. It imports the standard library and `internal/secretcmd`, which imports only the standard library, so `go install` works without cgo whatever database the application uses. `TestLauncherNeedsOnlyTheStandardLibrary` checks the imports of both packages. `TestPackageLayout` can't: it skips imports from outside the module, and its row lets the launcher import `cli`, `engine` and every earlier row.

**`secret generate`, in `internal/secretcmd`.** `secretcmd.Run(program, args, random, stdout, stderr)` runs `behemoth secret` and returns its exit code. `program` is the name in the usage and the messages, `behemothd` for the standalone service. Its one command, `generate`, reads 32 bytes from `random` with `io.ReadFull`, and prints them as 64 lowercase hex characters and a newline. With `-webhook` it prints the bytes as `whsec_` and standard base64, the form `webhook.ParseSecret` takes (ADR-0017). The package can't import `webhook`, so it has the prefix as a constant of its own, and `TestGenerateFeedsAWebhook` checks the output against `webhook`. With `-service` it prints `bhsvc_` and the same hex, a service key ([ADR-0020](../decisions/0020-authenticating-services-with-keys.md)). That prefix is a constant of its own too, and `TestGenerateFeedsAService` checks the output against `auth.ServiceKeys`. The exit codes match `cli`'s:

- 0: it printed the secret, or the usage that `secret help`, `secret -h` or `secret generate -h` asks for
- 1: the read failed or gave fewer than 32 bytes, or the write failed
- 2: no command, a command other than `generate`, an unknown flag such as `-bytes`, `-webhook` and `-service` together, or an argument after `generate`

An error on stderr holds no part of the secret, and a failed read prints nothing on stdout. `cli.Run`, the launcher, and the service pass `crypto/rand.Reader`. The tests pass their own readers, to check the encoding and the failures. The package is under `internal/`, so no application can import it.

## Design decisions

## Who compiles the application's code

**Context:** the declarations exist only as Go code in the application's build, so some program that contains that code has to run.

**Options considered:**

- *A config file that lists plugins by name.* No Go code runs. It cannot express a plugin the application wrote, its own tables or an option that changes what a plugin declares, and it is a second description of the application that can disagree with what `Boot` runs.
- *A manifest.* The application writes its declared schema as JSON, and a prebuilt binary reads it together with a dialect name and a DSN. The application's code still has to run to produce the file, the file can go stale, the binary has to link every driver (which undoes one module per database, `go-sqlite3` and cgo included), and connection setup shrinks to what DSN flags can say.
- *The commands as a library.* The application writes a `main` of a few lines that calls `cli.Main`. Nothing is generated, and it works where there is no Go toolchain, because the application ships the binary.
- *A launcher.* An installed binary writes that `main` and builds it, the way mage and ent's `entc` do. It needs the Go toolchain where it runs.

**Decision:** the library, with the launcher on top of it. The launcher is the library's `main`, generated. That gives `behemoth generate` during development, and leaves the hand-written `main` for places without a toolchain.

**Revisit if:** applications need to run the commands against a schema that is not their own build's, for example to compare two releases. That is what a manifest is good for.

## The generated main is compiled through an overlay

**Context:** the main has to be compiled as part of the application's module. Only there do the module's requirements and `replace` directives apply, and only code inside the module may import one of its `internal` packages.

**Options considered:**

- *Write the file into the application's tree*, in a directory the go command ignores. A crash leaves it behind, and it shows up in editors, file watchers and `git status` while the command runs.
- *A temporary module* that requires the application's module. It cannot import an `internal` package, and it has to copy the application's `replace` directives.
- *`go build -overlay`.* The overlay maps a path inside the module to a file somewhere else. The go command builds as if the file were there.

**Decision:** the overlay. The virtual directory is `behemoth_cli_main` below the setup package, which satisfies the `internal` rule wherever that package is. `virtualDir` picks another name when a directory of that name exists. Nothing is written into the application's tree, which `TestLauncherRunsAnApplication` checks.

**Revisit if:** applications that vendor their dependencies want the launcher. In vendor mode the `cli` package is missing from `vendor/`, because nothing in the application imports it, so the build fails. The hand-written `main` works there.

## Build, then run the binary

**Context:** the command's exit code and output should be its own.

**Options considered:**

- *`go run`.* One step. It exits with 1 for every failure of the program and prints `exit status N` after the program's own output.
- *`go build`, then run the binary.* Two steps and a temporary file. The exit code is the program's, so a usage error is 2 for a script that checks.

**Decision:** build, then run. The compile is cached by the go command. The link is repeated on every run, because the binary goes to a new temporary directory.

**Revisit if:** the link time becomes a nuisance. The binary can then be kept under `os.UserCacheDir()`, keyed by the setup package, where the go command skips an up-to-date link.

## The setup package is found by a file name

**Context:** `behemoth generate` should need no argument, so the launcher has to find the package with `Prepare` and `MigrationBackend`.

**Options considered:**

- *A flag on every call.* Explicit, and it defeats the purpose.
- *A config file at the module root.* One more file to keep, in a format that would need a parser.
- *A file name, `behemoth.go`.* Nothing to configure, and the file is where a reader looks for the setup. A second application in the same directory tree makes it ambiguous.
- *Searching for the two functions by signature.* It needs type information, so the whole module would be loaded on every run.

**Decision:** the file name, with `-app` and `$BEHEMOTH_APP` to name the directory when the search finds none or several. The search starts at the current directory and does not look above it.

**Revisit if:** modules with several applications turn out to be common.

## The command runs in the caller's directory

**Context:** `MigrationConfig.FolderPath` is usually relative (`"migrations"`), and the launcher can be started anywhere in the module.

**Options considered:** run the command at the module root, or in the directory the launcher was started in.

**Decision:** the caller's directory. A relative path then means the same as when the application's own binary runs there, and a module that holds several applications works. The cost: started from another directory, the command creates a second `migrations` folder there and numbers from `0001` again. The API doc says to run it where the application runs.

## `generate` on both paths, `migrate` on one

**Context:** the two paths differ in who applies a migration, not in how one is asked for.

**Options considered:**

- *One command that follows `cfg.Path`.* On the managed path the same command would sometimes write a file and sometimes change the schema.
- *One command per path.* The name says whether the database changes, but `generate` would be unavailable to an application on the managed path, which also generates.
- *`generate` for both paths and `migrate` for the managed one.* The commands describe the two steps of the flow. `generate` never changes the database, and `migrate` is the only command that does.

**Decision:** the third. It needed the managed path's single entry point split in `core` (see the design document, *Generating and applying are separate entry points on the managed path*). `migrate` refuses `PathGenerateOnly` before the database is opened: such an application applies the files with its own tool.

For an application with `MigrationConfig.NoFolder`, the roles change: `generate` refuses to run before the database is opened, and `migrate` plans and applies ([ADR-0018](../decisions/0018-migrating-without-a-migration-folder.md)). `report` then prints `RunResult.Script`, which no file holds, the columns of `RunResult.Left` and `RunResult.Undeclared`, and doesn't look for a draft. `migrate` takes `-answer` for such an application, as `RunOptions.Answers`, and asks nothing in a terminal: `PromptPresenter` saves its answers to a draft. With a folder it refuses `-answer`, since `generate` raises the questions there.

## `Backend` is a struct, and its constructor sets `Close`

**Context:** a command opens a connection through the application's `BackendFunc` and has to release it.

**Options considered:**

- *An interface with a method per capability.* Every dialect would implement methods that return its own driver.
- *A struct of the existing capability interfaces.* A dialect fills the fields it has, and a custom driver can leave `Renderer` empty.
- *For cleanup: a second return value of `BackendFunc`,* or a `Close` field.

**Decision:** a struct with a `Close` field. `postgres.MigrationBackend` sets it to `db.Close`, as wrappers such as `sqlx.NewDb` close the handle they were given. `core` never calls it. The `cli` package does, and a caller that shares the `*sql.DB` leaves it alone.

## The migration commands are in an internal package

**Context:** the standalone service needs `migrate` and `generate` too. It prepares its application from a configuration file, which a `-config` flag names, and its program is `behemothd`. `cli.Run` has neither the flag nor the name.

**Options considered:**

- *An option of `cli`, such as a function that takes the program's name and flags.* Public API that only Behemoth's own service needs, and that has to keep working once it ships.
- *A copy in the service.* The questions, the report and their tests would exist twice, and could drift apart.
- *An internal package that both run.* `service` is a module of its own, and can still import it, because Go decides by the import path.

**Decision:** the internal package, as for `secret generate`. `internal/secretcmd` can't hold the migration commands: the launcher links it, and it may import only the standard library.

## The launcher runs `secret generate` itself

**Context:** `behemoth secret generate` prints a new master secret, a webhook secret, or a service key. It needs nothing of the application, and is useful where there is none: before a project has its setup, or on the machine an operator creates a Kubernetes Secret from.

**Options considered:**

- *In `cli` only, like the migration commands.* The launcher would look for a `behemoth.go` and build the application to print 32 random bytes, and would fail where there is no setup or no go command.
- *A copy in the launcher.* The help, the usage errors, the exit codes and their tests would exist twice, and could drift apart.
- *One package that both run.* It has to import only the standard library, or the launcher would link more of behemoth than the command needs.

**Decision:** the shared package, `internal/secretcmd`. The launcher answers `secret` before it looks for the go command, so the command runs from the launcher's own version. It is the exception to the convention that the launcher has no logic of its own. Two more choices keep the command small:

- No `-bytes` flag. The key manager's floor is 32 bytes, the size of each derived key, so a longer secret adds no strength to the keys. An application that raises `MinSecretBytes` makes its secret another way.
- No flag that writes a file. The secret goes to stdout, where a shell's redirect under `umask 077` creates a file with the mode that `Dir` and `File` require, and where `$(...)` reads it.

**Revisit if:** the command needs the application, for example to make a secret as long as the application's `MinSecretBytes`. It then belongs in `cli` alone, and the launcher passes it through like the other commands.

## Asking the questions

Planning writes a new question to `draft.json` open: `"chosen": null`, with the planner's suggestion in `"default"`. Nobody decides it by default, so a run that nobody can be asked in stops with `unresolved_issues`. [`../plans/migration_questions.md`](../plans/migration_questions.md) has the plan, and the reasoning for stopping.

In a terminal, `generate` asks. `migration.PromptPresenter` embeds the `FilePresenter` of the draft: its `Present` lets the file presenter write the draft, asks each open question on stderr, and saves each answer with `FilePresenter.answer` before it asks the next. A save writes a temporary file next to the draft and renames it over the draft (`replaceFile`), so a read during a save, by an editor or a test, finds the old draft or the new one, and an interrupt during a save leaves the previous draft. `os.WriteFile` empties the file before it writes, which made `TestPromptGivesUpWhenTheContextEnds` fail now and then on an empty read. A read waits in a goroutine (`lineReader`), so an interrupt ends the command while it waits, and the command says that the answers given are kept.

`-answer ID=LABEL` answers without a terminal. The values become `FilePresenter.Given`, which `Present` writes into the draft by label, compared without regard to case, before the prompt asks anything. A given answer replaces the draft's and clears a stale flag. One that names a question the run does not raise, or a label that is not an option, is refused with `invalid_answer`, after the draft is written; the command prints the reason alone, without the operation that refused it. `migrate.sh` in the example passes its arguments to `generate`, so the compose job takes `-answer` too.

`answerer` decides whether someone can answer. A reader that is not an `*os.File` is read, which is how the tests answer. A file is read only when it is a character device other than `os.DevNull`. A container started without a TTY gets its own `/dev/null` as its input, which is a character device. `golang.org/x/term` would be exact, but the launcher builds this package inside the application's module, whose `go.sum` has no checksum for a module only `cli` imports, so the build would fail. The plan's design decisions have the details.

What the command prints of the draft:

- **A run that stopped:** each open question with its description, and each option with its `"chosen"` value, then how to answer, with an `-answer` for the first question as an example (`openQuestions`). The description of a narrowing says what changes ("length 32 -> 16"), from `columnChange` in the planner.
- **A run that went through:** the answers it read, by question (`report`). A "Leave as-is" keeps a difference out of the migration, and the run can then report `No schema changes detected.` while a column differs, so each answer is named.
- Both read `FilePresenter.Questions`, an exported view of the draft's entries (`migration.Question`).

A run that writes a migration removes from the draft the answers it used, those whose option produced operations, and core's message ends with a sentence that says so. See *Draft lifecycle* in the design document.

## Tests

| Test | Covers |
| --- | --- |
| `migration/backend_test.go` | The checks of `Generate` and `Migrate`, the path checks of the entry points below them, the generate-only path from preview to "no changes", and the managed path through both: a new database, an existing one with its baseline, and a baseline that went stale. `memoryDatabase` is an introspector, a driver and a ledger in memory. |
| `migration/several_test.go` | One folder for several databases: a new one, one that is behind, and a baseline with migrations after it. The databases and folders that are refused, a run that fails or stops partway, and runs at once. |
| `migration/without_folder_test.go` | `Migrate` with `NoFolder`: an empty database, one that is behind, one that a folder started, the databases it refuses, the refused settings, questions with `Answers` and `Leave`, undeclared columns, a rollback and the upgrade after it, and runs at once: planning again after a faster run, and waiting before a refusal. |
| `migration/missing_test.go` | `MissingTables`: missing tables and columns, physical names, a view or another object under a table's name, and a database that can't be read. |
| `cli/cli_test.go` | Usage and exit codes, `generate` with and without `-confirm`, `generate` then `migrate` on the managed path, two migrations applied in one run, the exit code for a script that has to be reviewed again, `migrate` refused on `PathGenerateOnly`, failures of the two functions, a run that stops on a question and lists it, a question asked and answered, `-no-input`, an interrupt while asking, `-answer` and its usage errors and refusals, and `secret generate` with nil functions and with functions that fail the test when called. The application is a real `Prepare` with an application table; the database is a map. |
| `internal/migratecmd/*_test.go` | What differs between programs: the name in every message, a program's own flags, its reasons for a refused command, and the caller of a run. `answerer` on a pipe, a regular file and `os.DevNull`, and `describe`. |
| `migration/prompt_test.go` | A new question left open, `Question.Open`, the prompt asking open questions only, saving each answer, asking again on a bad answer, stopping at the end of the input and on an interrupt, `RunOptions.Presenter` through `Generate`, `columnChange`, a draft written without HTML escapes, a draft never read half written while answers are saved. |
| `migration/given_test.go` | `FilePresenter.Given`: an answer matched by label and saved, one that replaces the draft's and clears a stale flag, refused answers, and given answers before the prompt. |
| `cmd/behemoth/main_test.go` | `findApp`, `checkEntryPoints`, the generated source, and `TestLauncherRunsAnApplication`, which writes a module to a temporary directory, runs the launcher in it and checks the migration file, the untouched tree and the exit code. It is skipped with `-short`. `TestLauncherAnswersSecretWithoutAnApplication` runs `secret generate` in an empty directory with an empty `PATH`, where `generate` fails, and with `-app` naming a directory that doesn't exist. `TestLauncherNeedsOnlyTheStandardLibrary` reads the imports of the launcher's and `internal/secretcmd`'s files, those built only on another platform included, and refuses `C` and any path outside the standard library other than the launcher's import of `internal/secretcmd`. |
| `internal/secretcmd/secretcmd_test.go` | The secret of known random bytes, a failed read, a short read and a failed write, the usage errors and the help, and two secrets that the key manager loads through `Dir`, `File` and `Env`. |
| `tests/storage/migrations/backend_test.go` | `postgres.MigrationBackend` and `mysql.MigrationBackend` in containers. `migrationBackend`: physical names in the script, the script applied, a second run without changes, and the driver and the adapter agreeing on the ledger. `migrationPipeline`, over every core table and one of the application's own: the generate-only path, the managed path, a baseline, and `cli.Run`, each with a narrowing that raises a question, and the declarations compared with the live database after each migration. `mysqlScriptWentStale`: an index on a `TEXT` column whose type changes between `generate` and `migrate`, so `migrate` writes the script again and applies nothing. `migrationWithoutFolder`: the managed path without a folder over the same tables, with an added plugin, a rollback, and `MissingTables` before and after each migration. `runsAtOnce` and `waitsForAMigration`: several runs on one database, and the drivers' `WaitForMigration`. The MySQL tests ran on 8.0, 8.4 and 9 on 2026-10-25. |
| `tests/storage/migrations/one_folder_test.go` | The folder of an application with five releases, on SQLite, PostgreSQL, MySQL and SQL Server. The last one drops and alters columns that have a default. `oneFolderForSeveralDatabases`: a new database, one that is behind, a migration that fails partway, a first run that fails, and a baseline that another tool's tables match or don't. `foldersAtOnce`, on the three servers: four runs at once on a new database. |

## Deferred

These parts are deferred:

- **`--previous <id>` and `behemoth schema snapshot`,** which the design document names for `PathGenerateOnly`.
- **Script formats for golang-migrate and goose,** so that an application that applies its migrations with one of them takes the files as they are. Planned in [`../plans/migration_tool_formats.md`](../plans/migration_tool_formats.md).
- **Constructors for SQLite and SQL Server.** Each is the five lines of `postgres.MigrationBackend` or `mysql.MigrationBackend`. Until then an application on one of them fills `migration.Backend` itself.
- **The audit event of an applied migration.** `migrate` sets no audit recorder, so none is written. The audit table may be created by the very migration being applied.
