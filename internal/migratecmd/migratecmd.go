// Package migratecmd runs the migration commands, generate and migrate, for a
// program. The program says how it prepares its application and opens its
// database, and its name is in what the commands print.
//
// Two programs run it: package cli, for an application's own binary, and the
// standalone service. The commands do what the documentation of package cli
// describes. They call migration.Generate and migration.Migrate, which hold
// the logic of a migration.
package migratecmd

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"

	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/identity"
	"github.com/go-behemoth/behemoth/migration"
	"github.com/go-behemoth/behemoth/telemetry"
)

// The exit codes of Command.Run, which are those of package cli.
const (
	exitOK      = 0 // the command ran, whether or not it found changes
	exitFailure = 1 // the command could not run or failed
	exitUsage   = 2 // an unknown flag or a stray argument
)

// Program is the program that runs a command, as far as its user can tell it
// from another one.
type Program struct {
	// Name is what the user types to run the program, such as "behemoth".
	// The commands print it in their messages, and are the caller of what
	// they run under it. Required.
	Name string

	// Flags adds the program's own flags to a command's, such as the path of
	// a configuration file. They are parsed before Command.Run calls the
	// prepare function. Nil adds none.
	Flags func(*flag.FlagSet)

	// FlagsUsage is how the usage line shows the flags that Flags adds, such
	// as "[-config file]".
	FlagsUsage string

	// RefuseGenerate returns the reason to print when generate doesn't
	// apply, because the application has no migrations folder
	// (migration.MigrationConfig.NoFolder). The reason names the setting as
	// the program's user knows it. Required.
	RefuseGenerate func(cfg migration.MigrationConfig) string

	// RefuseMigrate returns the reason to print when migrate doesn't apply,
	// because the path isn't migration.PathManaged. Required.
	RefuseMigrate func(cfg migration.MigrationConfig) string

	// MigrateAnswerHelp is a sentence to add to the help of migrate's
	// -answer flag, such as which applications it is for. Empty adds none.
	MigrateAnswerHelp string

	// Leave returns the questions that every migrate run settles without
	// losing data (migration.RunOptions.Leave). Command.Run calls it after
	// the prepare function, which can be what reads them. Nil means none.
	Leave func() []string
}

// Command is one of the two migration commands. [Commands] returns them.
//
// Both have the same shape: a -confirm flag, the application's two functions,
// and one call into package migration.
type Command struct {
	// Name is the command's name: "generate" or "migrate".
	Name string
	// Summary describes the command in one line, for the program's usage.
	Summary string

	confirm string // help text of -confirm
	asks    bool   // it asks its questions in a terminal, so it takes -no-input

	// refuse returns why the command doesn't apply to an application with
	// the migration settings cfg, or "". It is asked before the database is
	// opened.
	refuse func(p Program, cfg migration.MigrationConfig) string

	run func(context.Context, migration.MigrationConfig, migration.Declared, migration.Backend, migration.RunOptions) (*migration.RunResult, error)
}

// Commands returns the migration commands, in the order a usage lists them.
func Commands() []Command {
	return []Command{
		{
			Name:    "generate",
			Summary: "Show the next migration. With -confirm, write it to the migrations folder.",
			confirm: "write the migration to the migrations folder",
			asks:    true,
			refuse: func(p Program, cfg migration.MigrationConfig) string {
				if !cfg.NoFolder {
					return ""
				}
				return p.RefuseGenerate(cfg)
			},
			run: migration.Generate,
		},
		{
			Name:    "migrate",
			Summary: "Show the migrations that are waiting to be applied. With -confirm, apply them.",
			confirm: "apply the migrations to the database",
			refuse: func(p Program, cfg migration.MigrationConfig) string {
				if cfg.Path == migration.PathManaged {
					return ""
				}
				return p.RefuseMigrate(cfg)
			},
			run: migration.Migrate,
		},
	}
}

// Run runs the command for the program p and returns its exit code: 0 when it
// ran, 1 when it failed or stopped on a question without an answer, and 2 for
// a usage error. A confirmed migrate also returns 1 when it leaves a migration
// to be reviewed again, so that a deployment stops. args are the arguments
// after the command's name. Results go to stdout. Errors, usage, warnings, and
// the questions generate asks go to stderr.
//
// prepare returns the application, and is called once args are parsed.
// backend then opens its database. Run calls the backend's Close, when it has
// one, before it returns. Run fails when either function is nil.
//
// stdin is where generate reads the answers to its questions. It asks only
// when someone can answer there: stdin is not nil and, when it is an
// *os.File, a terminal.
func (cmd Command) Run(ctx context.Context, p Program, args []string, stdin io.Reader, stdout, stderr io.Writer,
	prepare func() (*engine.PreparedApp, error), backend func(context.Context, *engine.PreparedApp) (migration.Backend, error)) int {
	name := p.Name + " " + cmd.Name
	// The command is code in the process: it names itself as the caller of
	// what it runs.
	ctx = identity.WithCaller(ctx, identity.System(p.Name))

	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	confirm := fs.Bool("confirm", false, cmd.confirm)
	noInput := new(bool)
	given := answers{}
	flags := "[-confirm]"
	if cmd.asks {
		noInput = fs.Bool("no-input", false, "never ask a question, even in a terminal; stop when one has no answer")
		flags += " [-no-input]"
	}
	answerHelp := "answer a question, as `ID=LABEL`: the question's id and the label of one of its options. Repeat it for several"
	if !cmd.asks && p.MigrateAnswerHelp != "" {
		answerHelp += ". " + p.MigrateAnswerHelp
	}
	fs.Var(given, "answer", answerHelp)
	flags += " [-answer ID=LABEL]..."
	if p.Flags != nil {
		p.Flags(fs)
		flags = p.FlagsUsage + " " + flags
	}
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: %s %s\n\n%s\n\nFlags:\n", name, flags, cmd.Summary)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage // Parse has printed the problem and the usage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "%s: unexpected argument %q\n", name, fs.Arg(0))
		return exitUsage
	}

	fail := func(err error) int {
		fmt.Fprintf(stderr, "%s: %v\n", name, err)
		return exitFailure
	}
	if prepare == nil || backend == nil {
		return fail(errors.New("the command line needs both a PrepareFunc and a BackendFunc"))
	}

	app, err := prepare()
	if err != nil {
		return fail(err)
	}
	if app == nil {
		return fail(errors.New("the PrepareFunc returned no application"))
	}
	// Asked before the database is opened: the answer needs no connection.
	if reason := cmd.refuse(p, app.Migration); reason != "" {
		return fail(errors.New(reason))
	}
	if !cmd.asks && len(given) > 0 && !app.Migration.NoFolder {
		return fail(fmt.Errorf("-answer has no question to answer: this application has a migrations folder, so \"%s generate\" raises the questions and takes the answers", p.Name))
	}

	be, err := backend(ctx, app)
	if err != nil {
		return fail(err)
	}
	if be.Close != nil {
		defer be.Close()
	}

	draft := migration.DraftPath(app.Migration)
	opts := migration.RunOptions{
		Confirm: *confirm,
		// The managed path's warnings (a script that could not be written, a
		// driver that is not fully atomic) are lines on stderr. No audit
		// recorder is set, so an applied migration writes no audit event
		// here: the audit table may be the one this migration creates.
		Telemetry: telemetry.New(telemetry.NewTextLogger(stderr, slog.LevelWarn), nil, nil),
	}
	asked := false
	if cmd.asks {
		file := migration.NewFilePresenter(draft)
		file.Given = given
		opts.Presenter = file
		if in := answerer(stdin); !*noInput && in != nil {
			// The questions go to stderr with the other text that is not
			// a result, so they still show when stdout is redirected.
			opts.Presenter = migration.NewPromptPresenter(file, in, stderr)
			asked = true
		}
	} else {
		opts.Answers = given
		if p.Leave != nil {
			opts.Leave = p.Leave()
		}
	}

	res, err := cmd.run(ctx, app.Migration, app.Declared(), be, opts)
	if err != nil {
		if asked && errors.Is(err, context.Canceled) {
			fmt.Fprintf(stderr, "\n%s: interrupted. The answers given so far are saved in %s.\n", name, draft)
			return exitFailure
		}
		if res != nil && len(res.Questions) > 0 {
			listQuestions(stderr, name, res.Questions)
			fmt.Fprintf(stderr, "\nAnswer with -answer, such as -answer '%s'. An answer holds for one run.\n", exampleAnswer(res.Questions[0]))
			return exitFailure
		}
		if errs.IsCode(err, errs.CodeMigrationUnresolvedIssues) && openQuestions(stderr, name, draft, *noInput) {
			return exitFailure
		}
		if de, ok := errors.AsType[*errs.DomainError](err); ok && de.Code == errs.CodeMigrationInvalidAnswer && de.Original != nil {
			// The reason alone: the developer fixes a flag, and the
			// operation that refused it says nothing to them.
			return fail(de.Original)
		}
		return fail(err)
	}

	report(stdout, app.Migration, res)
	if cmd.Name == "migrate" && *confirm && res.Status == migration.StatusAwaitingConfirmation {
		return fail(fmt.Errorf("migration %s is not applied, and the output says why", res.Migration.ID))
	}
	return exitOK
}

// answers is the -answer flag: repeatable, each value ID=LABEL, kept by ID.
type answers map[string]string

func (a answers) String() string {
	ids := make([]string, 0, len(a))
	for id := range a {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	values := make([]string, len(ids))
	for i, id := range ids {
		values[i] = id + "=" + a[id]
	}
	return strings.Join(values, ", ")
}

func (a answers) Set(value string) error {
	id, label, ok := strings.Cut(value, "=")
	id, label = strings.TrimSpace(id), strings.TrimSpace(label)
	if !ok || id == "" || label == "" {
		return fmt.Errorf("%q is not ID=LABEL, such as \"alter_column_users_plan=Apply alter\"", value)
	}
	if _, twice := a[id]; twice {
		return fmt.Errorf("%s is answered twice", id)
	}
	a[id] = label
	return nil
}

// answerer returns stdin when someone can answer there, and nil otherwise:
// no input, or a file that is not a terminal. A terminal is a character
// device other than os.DevNull, which a container without a TTY gets as its
// input. A check with golang.org/x/term would be exact, but the launcher
// builds this package inside the application's module, whose go.sum has no
// checksum for a module only this package imports.
func answerer(stdin io.Reader) io.Reader {
	if stdin == nil {
		return nil
	}
	f, ok := stdin.(*os.File)
	if !ok {
		return stdin
	}
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return nil
	}
	if null, err := os.Stat(os.DevNull); err == nil && os.SameFile(info, null) {
		return nil
	}
	return f
}

// openQuestions reports a run that stopped on open questions: it lists them,
// with the "chosen" value of each option, and says how to answer them, with
// an -answer flag for the first one as an example. noInput says that
// -no-input kept a terminal from being asked. It returns false when the
// draft lists none, for the caller to report the error as it is.
func openQuestions(w io.Writer, name, draft string, noInput bool) bool {
	questions, err := migration.NewFilePresenter(draft).Questions()
	if err != nil {
		return false
	}
	var open []migration.Question
	for _, q := range questions {
		if q.Open() {
			open = append(open, q)
		}
	}
	if len(open) == 0 {
		return false
	}
	listQuestions(w, name, open)
	terminal := "in a terminal"
	if noInput {
		terminal = "in a terminal without -no-input"
	}
	fmt.Fprintf(w, "\nAnswer %s, with -answer, such as -answer '%s', or by setting \"chosen\" in %s (and deleting \"stale\" where it is set). Then run the command again.\n",
		terminal, exampleAnswer(open[0]), draft)
	return true
}

// listQuestions prints the questions without an answer (open), each with its
// options.
func listQuestions(w io.Writer, name string, open []migration.Question) {
	switch len(open) {
	case 1:
		fmt.Fprintf(w, "%s: 1 question has no answer:\n", name)
	default:
		fmt.Fprintf(w, "%s: %d questions have no answer:\n", name, len(open))
	}
	for _, q := range open {
		fmt.Fprintf(w, "\n  %s\n  %s: %s\n", q.ID, q.Table, q.Description)
		if q.Stale {
			fmt.Fprintln(w, "  It was answered before, but its options have changed since.")
		}
		for i, label := range q.Options {
			mark := ""
			if i == q.Default {
				mark = " (default)"
			}
			fmt.Fprintf(w, "    \"chosen\": %d  %s%s\n", i, label, mark)
		}
	}
}

// exampleAnswer is the default answer to q as a value of -answer.
func exampleAnswer(q migration.Question) string {
	label := q.Options[0]
	if q.Default >= 0 && q.Default < len(q.Options) {
		label = q.Options[q.Default]
	}
	return q.ID + "=" + label
}

// concerned returns the migrations whose operations report prints: those the
// run applied, or else those that wait, or else the one it wrote or shows.
func concerned(res *migration.RunResult) []migration.Migration {
	switch {
	case len(res.Applied) > 0:
		return res.Applied
	case len(res.Waiting) > 0:
		return res.Waiting
	case res.Migration != nil:
		return []migration.Migration{*res.Migration}
	}
	return nil
}

// report prints a run's outcome: core's message, the operations of each
// migration it concerns, and the answers it read from the draft. For an
// application without a migrations folder, it prints the migration's script
// in place of the answers, since no file holds the script and there is no
// draft, the columns that were left different from what is declared, and the
// columns that stay although nothing declares them.
func report(w io.Writer, cfg migration.MigrationConfig, res *migration.RunResult) {
	fmt.Fprintln(w, res.Message)

	for _, m := range concerned(res) {
		if len(m.Up) == 0 {
			continue
		}
		fmt.Fprintf(w, "\n%s, %d operation(s):\n", m.ID, len(m.Up))
		for _, op := range m.Up {
			fmt.Fprintf(w, "  %s\n", describe(op))
		}
	}

	if cfg.NoFolder {
		if res.Script != "" {
			fmt.Fprintf(w, "\nScript:\n\n%s", res.Script)
			if !strings.HasSuffix(res.Script, "\n") {
				fmt.Fprintln(w)
			}
		}
		if len(res.Left) > 0 {
			fmt.Fprintln(w, "\nThese columns differ from what is declared, and stay as they are:")
			for _, q := range res.Left {
				fmt.Fprintf(w, "  %s: %s\n", q.ID, q.Description)
			}
			first := res.Left[0]
			fmt.Fprintf(w, "To change one, run migrate with an answer, such as -answer '%s=%s'.\n", first.ID, first.Options[0])
		}
		if len(res.Undeclared) > 0 {
			fmt.Fprintln(w, "\nNothing declares these columns anymore. They stay in the database, with their data:")
			for _, q := range res.Undeclared {
				fmt.Fprintf(w, "  %s: %s\n", q.Table, q.Description)
			}
			first := res.Undeclared[0]
			fmt.Fprintf(w, "To drop one and lose its data, run migrate with an answer, such as -answer '%s=%s'.\n", first.ID, first.Options[0])
		}
		return
	}

	// The answers decided what the migration holds. A "Leave as-is" keeps a
	// difference out of it, and the run can then report no changes while a
	// column still differs, so each answer is named.
	draft := migration.DraftPath(cfg)
	questions, err := migration.NewFilePresenter(draft).Questions()
	if err != nil {
		return
	}
	var answered []migration.Question
	for _, q := range questions {
		if !q.Open() {
			answered = append(answered, q)
		}
	}
	if len(answered) == 0 {
		return
	}
	fmt.Fprintf(w, "\nAnswers read from %s:\n", draft)
	for _, q := range answered {
		fmt.Fprintf(w, "  %s: %s\n", q.ID, q.Options[*q.Chosen])
	}
	fmt.Fprintln(w, "To change an answer, edit the file and run the command again.")
}

// describe is one operation as a line of the report.
func describe(op migration.SchemaOperation) string {
	switch op.Kind {
	case migration.OpCreateTable:
		return "create table " + op.Table
	case migration.OpDropTable:
		return "drop table " + op.Table
	case migration.OpAddColumn:
		return "add column " + op.Table + "." + columnName(op)
	case migration.OpAlterColumn:
		return "alter column " + op.Table + "." + columnName(op)
	case migration.OpDropColumn:
		return "drop column " + op.Table + "." + op.ColumnName
	case migration.OpRenameColumn:
		return "rename column " + op.Table + "." + op.ColumnName + " to " + op.NewColumnName
	case migration.OpAddIndex:
		if op.Index != nil {
			return "add index " + op.Index.Name + " on " + op.Table
		}
	case migration.OpDropIndex:
		return "drop index " + op.IndexName + " on " + op.Table
	case migration.OpAddForeignKey:
		if op.ForeignKey != nil {
			return "add foreign key " + op.ForeignKey.Name + " on " + op.Table
		}
	case migration.OpDropForeignKey:
		return "drop foreign key " + op.ForeignKeyName + " on " + op.Table
	}
	return string(op.Kind) + " " + op.Table
}

func columnName(op migration.SchemaOperation) string {
	if op.Column != nil {
		return op.Column.Name
	}
	return op.ColumnName
}
