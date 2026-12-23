// Package secretcmd runs the command "secret" of a program, such as
// "behemoth secret". Its one command, generate, prints a new secret of 32
// random bytes:
//
//   - a master secret, as 64 hex characters
//   - with -webhook a secret that signs webhooks, as whsec_ and base64
//   - with -service the key of a service that calls Behemoth, as bhsvc_ and 64
//     hex characters
//
// Package cli runs it for an application's own binary, the launcher in
// cmd/behemoth runs it before it looks for an application, and package service
// runs it for the standalone service. The command needs no application, and
// this package imports only the standard library, so the launcher still
// imports nothing else and answers the command in any directory, without the
// go command.
package secretcmd

import (
	"encoding/base64"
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

// secretBytes is the number of random bytes in the secret that generate
// prints. It is the least a master secret may have
// (crypto.KeyManagerConfig.MinSecretBytes can only raise it), and the size
// of each key the key manager derives from one. A webhook secret may have 24
// to 64.
const secretBytes = 32

// webhookPrefix starts a webhook secret. It is webhook.SecretPrefix, which
// this package can't import.
const webhookPrefix = "whsec_"

// servicePrefix starts a service key. It is core.ServiceKeyPrefix, which this
// package can't import.
const servicePrefix = "bhsvc_"

// Summary describes the command in one line, for the usage of the program
// that runs it.
const Summary = "Print a new master secret, with -webhook a secret that signs webhooks, or with -service a service's key."

// help is what "secret generate -h" prints after Summary: the forms, where
// the secret goes, and how to create its file so that other users can't read
// it. It is a format for the name of the program.
const help = `A master secret is 32 random bytes as 64 hex characters. A webhook secret is
whsec_ and 32 random bytes in base64. Behemoth signs with it, and the service
that receives the webhooks checks them with the same secret. A service key is
bhsvc_ and 32 random bytes as 64 hex characters. The service sends it as a
bearer token when it calls Behemoth.

Put the secret in a version's file, such as secrets/2, or after its version in
an environment variable, such as 1:<secret>,2:<secret>. A secret file that
other users can read is refused, so create it under umask 077:

  (umask 077; %s secret generate > secrets/2)

Flags:
`

// Run runs the command "secret" of the program named program, such as
// "behemoth", with the arguments after "secret" (args). The name is for the
// usage and the messages. Run returns the exit code: 0 when it printed the secret or the usage asked
// for, 1 when reading random or writing to stdout failed, and 2 for a usage
// error. Its one command is generate, which reads the secret's bytes from
// random, such as crypto/rand's Reader, and prints the secret on stdout.
// Errors and usage go to stderr, except the usage that "secret help" or
// "secret -h" asks for, which goes to stdout.
func Run(program string, args []string, random io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(program, stderr)
		return exitUsage
	}
	switch args[0] {
	case "help", "-h", "-help", "--help":
		usage(program, stdout)
		return exitOK
	case "generate":
		return generate(program, args[1:], random, stdout, stderr)
	}
	fmt.Fprintf(stderr, "%s secret: unknown command %q\n\n", program, args[0])
	usage(program, stderr)
	return exitUsage
}

// usage writes the usage of the command "secret" of program to w.
func usage(program string, w io.Writer) {
	fmt.Fprintf(w, "Usage: %s secret generate [-webhook | -service]\n\nCommands:\n  %-9s %s\n", program, "generate", Summary)
}

// generate runs "secret generate" of program with the arguments after
// "generate" (args), which may hold -webhook or -service and nothing else, and
// returns the exit code. It reads secretBytes bytes from random and prints
// them on stdout as one line: in lowercase hex, with -webhook as webhookPrefix
// and standard base64, or with -service as servicePrefix and lowercase hex. A
// read or a write that fails returns exitFailure, with an error on stderr that
// holds no part of the secret.
func generate(program string, args []string, random io.Reader, stdout, stderr io.Writer) int {
	name := program + " secret generate"
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	webhook := fs.Bool("webhook", false, "print a secret that signs webhooks")
	service := fs.Bool("service", false, "print the key of a service that calls Behemoth")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: %s [-webhook | -service]\n\n%s\n\n"+help, name, Summary, program)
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
	if *webhook && *service {
		fmt.Fprintf(stderr, "%s: -webhook and -service print different secrets: use one of them\n", name)
		return exitUsage
	}

	secret := make([]byte, secretBytes)
	if _, err := io.ReadFull(random, secret); err != nil {
		fmt.Fprintf(stderr, "%s: reading random bytes: %v\n", name, err)
		return exitFailure
	}
	line := hex.EncodeToString(secret)
	switch {
	case *webhook:
		line = webhookPrefix + base64.StdEncoding.EncodeToString(secret)
	case *service:
		line = servicePrefix + line
	}
	// A write can fail, as when stdout is a file on a full disk. The file
	// then holds no secret, or part of one, and the exit code has to tell
	// the script that redirected stdout.
	if _, err := fmt.Fprintln(stdout, line); err != nil {
		fmt.Fprintf(stderr, "%s: writing the secret: %v\n", name, err)
		return exitFailure
	}
	return exitOK
}
