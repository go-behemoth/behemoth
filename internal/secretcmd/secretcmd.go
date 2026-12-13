// Package secretcmd runs "behemoth secret", whose one command, generate,
// prints a new master secret: 32 random bytes as 64 hex characters.
//
// Package cli runs it for an application's own binary, and the launcher in
// cmd/behemoth runs it before it looks for an application. The command needs
// no application, and this package imports only the standard library, so
// the launcher still imports nothing else and answers the command in any
// directory, without the go command.
package secretcmd

import (
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
)

// The exit codes of Run, which are those of package cli and of the
// launcher.
const (
	exitOK      = 0 // the secret, or the usage asked for, was printed
	exitFailure = 1 // reading the random bytes or writing the secret failed
	exitUsage   = 2 // an unknown command, an unknown flag or a stray argument
)

// program is the name the command is documented under.
const program = "behemoth"

// secretBytes is the number of random bytes in the secret that generate
// prints. It is the least a master secret may have
// (crypto.KeyManagerConfig.MinSecretBytes can only raise it), and the size
// of each key the key manager derives from one.
const secretBytes = 32

// Summary describes the command in one line, for the usage of the program
// that runs it.
const Summary = "Print a new master secret: 32 random bytes as 64 hex characters."

// help is what "behemoth secret generate -h" prints after Summary: where
// the secret goes, and how to create its file so that other users can't
// read it.
const help = `Put it in a version's file, such as secrets/2, or after its version in an
environment variable, such as 1:<secret>,2:<secret>. A secret file that other
users can read is refused, so create it under umask 077:

  (umask 077; behemoth secret generate > secrets/2)
`

// Run runs "behemoth secret" with the arguments after "secret" (args), and
// returns its exit code: 0 when it printed the secret or the usage asked
// for, 1 when reading random or writing to stdout failed, and 2 for a usage
// error. Its one command is generate, which reads the secret's bytes from
// random, such as crypto/rand's Reader, and prints the secret on stdout.
// Errors and usage go to stderr, except the usage that "secret help" or
// "secret -h" asks for, which goes to stdout.
func Run(args []string, random io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return exitUsage
	}
	switch args[0] {
	case "help", "-h", "-help", "--help":
		usage(stdout)
		return exitOK
	case "generate":
		return generate(args[1:], random, stdout, stderr)
	}
	fmt.Fprintf(stderr, "%s secret: unknown command %q\n\n", program, args[0])
	usage(stderr)
	return exitUsage
}

// usage writes the usage of "behemoth secret" to w.
func usage(w io.Writer) {
	fmt.Fprintf(w, "Usage: %s secret generate\n\nCommands:\n  %-9s %s\n", program, "generate", Summary)
}

// generate runs "behemoth secret generate" with the arguments after
// "generate" (args), which must be empty, and returns the exit code. It
// reads secretBytes bytes from random and prints them on stdout as one line
// of lowercase hex. A read or a write that fails returns exitFailure, with
// an error on stderr that holds no part of the secret.
func generate(args []string, random io.Reader, stdout, stderr io.Writer) int {
	name := program + " secret generate"
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: %s\n\n%s\n\n%s", name, Summary, help)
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

	secret := make([]byte, secretBytes)
	if _, err := io.ReadFull(random, secret); err != nil {
		fmt.Fprintf(stderr, "%s: reading random bytes: %v\n", name, err)
		return exitFailure
	}
	// A write can fail, as when stdout is a file on a full disk. The file
	// then holds no secret, or part of one, and the exit code has to tell
	// the script that redirected stdout.
	if _, err := fmt.Fprintln(stdout, hex.EncodeToString(secret)); err != nil {
		fmt.Fprintf(stderr, "%s: writing the secret: %v\n", name, err)
		return exitFailure
	}
	return exitOK
}
