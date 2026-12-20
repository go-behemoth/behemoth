package service

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/storage/database"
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
// The one command so far is "config validate", which checks a configuration
// file without a database and without the secrets.
func Main(factories []core.PluginFactory, openers []database.Opener) {
	os.Exit(run(os.Args[1:], os.Environ(), os.Stdout, os.Stderr, factories, openers))
}

// run runs the command that the arguments after the program's name (args)
// name, and returns its exit code. environ is the environment, in the form of
// os.Environ. Results and the usage that was asked for go to stdout, and
// everything else to stderr.
func run(args, environ []string, stdout, stderr io.Writer, factories []core.PluginFactory, openers []database.Opener) int {
	if len(args) > 0 && isHelp(args[0]) {
		usage(stdout)
		return exitOK
	}
	if len(args) > 1 && args[0] == "config" && args[1] == "validate" {
		return configValidate(args[2:], environ, stdout, stderr, factories, openers)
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

const validateSummary = "Check the configuration file, without a database and without the secrets."

func usage(w io.Writer) {
	fmt.Fprintf(w, "Usage: %s <command> [flags]\n\nCommands:\n  %-16s %s\n\n\"%s <command> -h\" lists a command's flags.\n",
		program, "config validate", validateSummary, program)
}

// configValidate runs "config validate" with the arguments after it (args).
// Its other parameters are those of run.
func configValidate(args, environ []string, stdout, stderr io.Writer, factories []core.PluginFactory, openers []database.Opener) int {
	name := program + " config validate"
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	path := flags.String("config", defaultConfigPath, "the configuration `file`")
	flags.Usage = func() {
		fmt.Fprintf(stderr, "Usage: %s [-config file]\n\n%s\nA variable named %s and a key's path, such as\n%sDATABASE__ADAPTER, overrides the key.\n\nFlags:\n",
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

	_, app, err := prepare(*path, environ, factories, openers)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitFailure
	}
	plugins := "none"
	if len(app.Order) > 0 {
		plugins = strings.Join(app.Order, ", ")
	}
	fmt.Fprintf(stdout, "%s: no problem found. Plugins: %s.\n"+
		"Not checked: the secrets, the database, and what the service checks when it starts, such as whether a plugin has the mail sender it needs.\n",
		*path, plugins)
	return exitOK
}
