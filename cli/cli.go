// Package cli is behemoth's command line as a library.
//
// The migration commands, generate and migrate, need an application's
// declarations, which exist only as Go code in that application's build:
// its plugins' Declare methods and its own schema function. A prebuilt
// binary cannot load them, so the application links this package and hands
// it two functions:
//
//	func main() { cli.Main(auth.Prepare, auth.MigrationBackend) }
//
// The first returns the result of Prepare, the second opens the database.
// Everything else comes from those two: the migrations folder, the path, the
// resolver and the draft file.
//
// That main is written once by hand, or generated on each run by the
// launcher in cmd/behemoth, which is what makes "behemoth generate" work in
// an application's directory.
//
// The migration commands follow what a developer does. generate writes the
// next migration and never changes the database, on either path. migrate
// applies what generate wrote, on PathManaged, and refuses an application
// that applies its migrations with its own tool. An application without a
// migrations folder (migration.MigrationConfig.NoFolder) uses migrate alone,
// which plans the migration, prints its script, and applies it with -confirm.
// It asks nothing, also in a terminal: a run with an open question stops and
// lists it, and -answer answers one for that run.
//
// Some differences have more than one answer, such as a column that becomes
// shorter. generate asks them in a terminal and saves each answer to the
// draft file in the migrations folder. -answer ID=LABEL answers one on the
// command line. Without a terminal, or with -no-input, a run with an open
// question stops and lists it.
//
// secret generate prints a new master secret: 32 random bytes as 64 hex
// characters. The sources of package secretsource read it from a version's
// file, or from an entry in an environment variable. With -webhook it prints a
// secret that signs webhooks, in the form webhook.ParseSecret takes, and with
// -service a key for core.ServiceConfig. It needs no application, so it calls
// neither of the two functions.
//
// Experimental: the command line is a first version. PostgreSQL and MySQL
// have a ready-made setup (postgres.MigrationBackend, mysql.MigrationBackend);
// for SQLite and SQL Server the application fills in migration.Backend
// itself. Its behavior can change between versions.
//
// Deferred: no --previous override and no schema snapshot command. See
// docs/internal/migrations/cli.md.
package cli

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"os/signal"

	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/internal/migratecmd"
	"github.com/go-behemoth/behemoth/internal/secretcmd"
	"github.com/go-behemoth/behemoth/migration"
)

// Exit codes of Run and Main.
const (
	ExitOK      = 0 // the command ran, whether or not it found changes
	ExitFailure = 1 // the command could not run or failed
	ExitUsage   = 2 // unknown command, unknown flag or stray argument
)

// program is the name the commands are documented under. It is the
// launcher's name, and reads the same when an application runs the commands
// from its own binary.
const program = "behemoth"

// PrepareFunc returns the application's declarations: engine.Prepare called
// with the plugins and the configuration the application boots with. It runs
// before any connection is opened, so it should need none, the same as
// Prepare itself.
type PrepareFunc func() (*engine.PreparedApp, error)

// BackendFunc opens the application's database and returns its migration
// backend, for example postgres.MigrationBackend(db, app.Resolver). The
// backend has to be built with app.Resolver. Its Close, when set, is called
// when the command ends.
type BackendFunc func(ctx context.Context, app *engine.PreparedApp) (migration.Backend, error)

// Main runs the command named by os.Args and exits the process with its
// exit code. An interrupt cancels the command's context. Questions are read
// from os.Stdin when it is a terminal.
func Main(prepare PrepareFunc, backend BackendFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := Run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, prepare, backend)
	stop()
	os.Exit(code)
}

// Run runs one command and returns its exit code. args are the arguments
// after the program name. Results go to stdout; errors, usage, warnings and
// the questions generate asks go to stderr.
//
// secret generate calls neither prepare nor backend, so either may be nil
// when args name it.
//
// stdin is where generate reads the answers to its questions. It asks only
// when someone can answer there: stdin is not nil and, when it is an
// *os.File, a terminal. A pipe, a regular file and os.DevNull, which a
// container started without a TTY gets as its input, are not. Any other
// reader is read as answers. Without anyone to answer, a run with an open
// question stops and lists it.
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, prepare PrepareFunc, backend BackendFunc) int {
	if len(args) == 0 {
		usage(stderr)
		return ExitUsage
	}
	switch args[0] {
	case "help", "-h", "-help", "--help":
		usage(stdout)
		return ExitOK
	case "secret":
		// Nothing has called the application's functions yet, so a secret
		// is printed even when they are nil or would fail.
		return secretcmd.Run(program, args[1:], rand.Reader, stdout, stderr)
	}
	for _, cmd := range migratecmd.Commands() {
		if cmd.Name == args[0] {
			return cmd.Run(ctx, migrateProgram(), args[1:], stdin, stdout, stderr, prepare, backend)
		}
	}
	fmt.Fprintf(stderr, "%s: unknown command %q\n\n", program, args[0])
	usage(stderr)
	return ExitUsage
}

// migrateProgram returns what the migration commands need to know about this
// program. The reasons name the fields of migration.MigrationConfig, since
// the user is the developer who set them.
func migrateProgram() migratecmd.Program {
	return migratecmd.Program{
		Name:              program,
		MigrateAnswerHelp: "Only for an application without a migrations folder",
		RefuseGenerate: func(migration.MigrationConfig) string {
			return fmt.Sprintf("MigrationConfig.NoFolder is set: this application has no migrations folder to write to. \"%s migrate\" shows the next migration, and applies it with -confirm", program)
		},
		RefuseMigrate: func(cfg migration.MigrationConfig) string {
			return fmt.Sprintf("MigrationConfig.Path is %q: this application applies its migrations with its own tool, from the files \"%s generate\" writes. Set the path to %q to have %s apply them",
				cfg.Path, program, migration.PathManaged, program)
		},
	}
}

func usage(w io.Writer) {
	fmt.Fprintf(w, "Usage: %s <command> [flags]\n\nCommands:\n", program)
	for _, cmd := range migratecmd.Commands() {
		fmt.Fprintf(w, "  %-16s %s\n", cmd.Name, cmd.Summary)
	}
	fmt.Fprintf(w, "  %-16s %s\n", "secret generate", secretcmd.Summary)
	fmt.Fprintf(w, "\ngenerate never changes the database. migrate does, and is for applications\nwhose MigrationConfig.Path is %q. secret generate needs neither the\napplication nor its database.\n", migration.PathManaged)
}
