package service

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/internal/migratecmd"
	"github.com/go-behemoth/behemoth/internal/secretcmd"
	"github.com/go-behemoth/behemoth/storage/database"
	"github.com/go-behemoth/behemoth/telemetry"
)

// The exit codes of the program, which are those of package cli.
const (
	exitOK      = 0 // the command did what it was asked
	exitFailure = 1 // the command failed, or the file has a problem
	exitUsage   = 2 // an unknown command, an unknown flag or a stray argument
)

// program is the name the commands are documented under.
const program = "behemothd"

// defaultConfigPath is where the program looks for the configuration file
// when -config isn't given.
const defaultConfigPath = "/etc/behemoth/config.yaml"

// Main runs the command that os.Args names, and exits the process with 0, 1
// when the command failed, or 2 when it was called wrong. The configuration
// file can use the plugins that factories builds and the databases that
// openers opens:
//
//	func main() { service.Main(service.Factories(), service.Openers()) }
//
// That is the program behemothd. A build of your own adds its plugins and
// databases to the two lists.
//
// The commands:
//
//   - "serve" runs the service: it serves the routes of the file's plugins
//     until SIGTERM or an interrupt, and then stops. Its log goes to
//     standard output, as JSON lines. It sends its traces and metrics over
//     OTLP when the standard variables of OpenTelemetry, such as
//     OTEL_EXPORTER_OTLP_ENDPOINT, ask for them.
//   - "config validate" checks a configuration file, and the variables of
//     OpenTelemetry that serve reads. With -database, it also checks
//     whether the service can start with the file's secrets and database.
//   - "migrate" shows the next migration of the file's database, and applies
//     it with -confirm.
//   - "generate" writes the next migration to a folder, for a file that
//     leaves the migrations to another tool.
//   - "secret generate" prints a new master secret, or with -webhook a secret
//     that signs the posted messages. It reads no configuration file.
//
// An interrupt and SIGTERM, which a container's platform sends to stop it,
// cancel the command. serve then stops within server.shutdown_timeout.
func Main(factories []core.PluginFactory, openers []database.Opener) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Environ(), os.DirFS("/"), os.Stdin, os.Stdout, os.Stderr, factories, openers)
	stop()
	os.Exit(code)
}

// run runs the command that the arguments after the program's name (args)
// name, until it ends or ctx does, and returns its exit code. environ is the
// environment, in the form of os.Environ, and root the file system at "/",
// where serve reads the container's memory limit. "generate" reads the
// answers to its questions from stdin when that is a terminal. Results and
// the usage that was asked for go to stdout, and everything else to stderr.
func run(ctx context.Context, args, environ []string, root fs.FS, stdin io.Reader, stdout, stderr io.Writer, factories []core.PluginFactory, openers []database.Opener) int {
	if len(args) > 0 && isHelp(args[0]) {
		usage(stdout)
		return exitOK
	}
	if len(args) > 0 && args[0] == "serve" {
		return serve(ctx, args[1:], environ, root, stdout, stderr, factories, openers)
	}
	if len(args) > 1 && args[0] == "config" && args[1] == "validate" {
		return configValidate(ctx, args[2:], environ, stdout, stderr, factories, openers)
	}
	if len(args) > 0 && args[0] == "secret" {
		return secretcmd.Run(program, args[1:], rand.Reader, stdout, stderr)
	}
	for _, cmd := range migratecmd.Commands() {
		if len(args) > 0 && args[0] == cmd.Name {
			return runMigration(ctx, cmd, args[1:], environ, stdin, stdout, stderr, factories, openers)
		}
	}
	if len(args) > 0 {
		// Two words at most: the rest could be anything.
		fmt.Fprintf(stderr, "%s: unknown command %q\n\n", program, strings.Join(args[:min(len(args), 2)], " "))
	}
	usage(stderr)
	return exitUsage
}

// isHelp reports whether arg asks for the usage.
func isHelp(arg string) bool {
	switch arg {
	case "help", "-h", "-help", "--help":
		return true
	}
	return false
}

const validateSummary = "Check the configuration file. With -database, also check its secrets and its database."

func usage(w io.Writer) {
	fmt.Fprintf(w, "Usage: %s <command> [flags]\n\nCommands:\n", program)
	fmt.Fprintf(w, "  %-16s %s\n", "serve", serveSummary)
	fmt.Fprintf(w, "  %-16s %s\n", "config validate", validateSummary)
	for _, cmd := range migratecmd.Commands() {
		fmt.Fprintf(w, "  %-16s %s\n", cmd.Name, cmd.Summary)
	}
	fmt.Fprintf(w, "  %-16s %s\n", "secret generate", secretcmd.Summary)
	fmt.Fprintf(w, "\n\"%s <command> -h\" lists a command's flags.\n", program)
}

// configFlag adds the flag -config to flags, which sets path to the
// configuration file's path.
func configFlag(flags *flag.FlagSet, path *string) {
	flags.StringVar(path, "config", defaultConfigPath, "the configuration `file`")
}

// configValidate runs "config validate" with the arguments after it (args).
// It checks the variables of OpenTelemetry in environ too (planExport), as
// serve does. Its other parameters are those of run.
func configValidate(ctx context.Context, args, environ []string, stdout, stderr io.Writer, factories []core.PluginFactory, openers []database.Opener) int {
	name := program + " config validate"
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	var path string
	configFlag(flags, &path)
	withDatabase := flags.Bool("database", false, "also check whether the service can start with the file's secrets and database, without changing the database")
	flags.Usage = func() {
		fmt.Fprintf(stderr, "Usage: %s [-config file] [-database]\n\n%s\nA variable named %s and a key's path, such as\n%sDATABASE__ADAPTER, overrides the key.\n\nFlags:\n",
			name, validateSummary, overridePrefix, overridePrefix)
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if flags.NArg() > 0 {
		fmt.Fprintf(stderr, "%s: unexpected argument %q\n\n", name, flags.Arg(0))
		flags.Usage()
		return exitUsage
	}

	cfg, app, err := prepare(path, environ, factories, openers)
	_, exportProblems := planExport(environ)
	if err := errors.Join(append([]error{err}, exportProblems...)...); err != nil {
		fmt.Fprintln(stderr, err)
		return exitFailure
	}
	plugins := "none"
	if len(app.Order) > 0 {
		plugins = strings.Join(app.Order, ", ")
	}
	if !*withDatabase {
		fmt.Fprintf(stdout, "%s: no problem found. Plugins: %s.\n"+
			"Not checked: the secrets, the database, and what the service checks when it starts, such as whether a plugin has the mail sender it needs. Add -database to check them.\n",
			path, plugins)
		return exitOK
	}
	if err := checkStart(ctx, cfg, app, openers, stderr); err != nil {
		fmt.Fprintf(stderr, "%s: the file has no problem, and the service can't start with it: %v\n", path, err)
		return exitFailure
	}
	fmt.Fprintf(stdout, "%s: no problem found, and the service can start. Plugins: %s.\n", path, plugins)
	return exitOK
}

// checkStart reports whether the service can start with the secrets, the
// certificate and the database of a configuration file, without changing the
// database. cfg and app
// are the results of prepare for the file, and openers are the databases it
// could name. Warnings about the settings go to stderr.
func checkStart(ctx context.Context, cfg *Config, app *engine.PreparedApp, openers []database.Opener, stderr io.Writer) error {
	tel := telemetry.New(telemetry.NewTextLogger(stderr, slog.LevelWarn), nil, nil)
	if cfg.Server.TLS.on() {
		if _, err := loadCertificates(ctx, cfg.Server.TLS, tel.Logger); err != nil {
			return err
		}
	}
	svc, err := start(ctx, cfg, app, openers, nil, tel)
	if err != nil {
		return err
	}
	return svc.close(ctx)
}
