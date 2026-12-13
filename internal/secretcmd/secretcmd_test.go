package secretcmd_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/internal/secretcmd"
	"github.com/go-behemoth/behemoth/secretsource"
)

// anySecret finds a secret inside other output, such as a usage text.
var anySecret = regexp.MustCompile(`[0-9a-f]{64}`)

// generate runs "behemoth secret generate" with the random source random,
// and returns its exit code and output.
func generate(random io.Reader) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = secretcmd.Run([]string{"generate"}, random, &out, &errOut)
	return code, out.String(), errOut.String()
}

// sequence returns n bytes that count up from 0xa0, so that a secret made
// of them shows which bytes it took and in what order. Their hex has
// letters, which also shows the letters' case.
func sequence(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(0xa0 + i)
	}
	return b
}

// The secret is the first 32 bytes that the random source gives, in
// lowercase hex, as one line. Nothing goes to stderr.
func TestGenerateEncodesItsRandomBytes(t *testing.T) {
	code, stdout, stderr := generate(bytes.NewReader(sequence(40)))
	const want = "a0a1a2a3a4a5a6a7a8a9aaabacadaeafb0b1b2b3b4b5b6b7b8b9babbbcbdbebf\n"
	if code != 0 || stdout != want || stderr != "" {
		t.Errorf("exit code = %d, stdout = %q, stderr = %q; want 0 and %q", code, stdout, stderr, want)
	}
}

// A random source that fails or gives fewer than 32 bytes, and a stdout that
// refuses the write, fail the command with exit code 1. Its error holds no
// part of the secret, and a failed read prints nothing on stdout.
func TestGenerateReportsAFailure(t *testing.T) {
	random := sequence(32)
	for name, tc := range map[string]struct {
		random   io.Reader
		stdout   io.Writer
		inStderr string
	}{
		"a failed read":  {iotest.ErrReader(errors.New("getrandom: no entropy")), &bytes.Buffer{}, "behemoth secret generate: reading random bytes: getrandom: no entropy"},
		"a short read":   {bytes.NewReader(random[:31]), &bytes.Buffer{}, "behemoth secret generate: reading random bytes: unexpected EOF"},
		"a failed write": {bytes.NewReader(random), failingWriter{}, "behemoth secret generate: writing the secret: no space left on device"},
	} {
		var errOut bytes.Buffer
		code := secretcmd.Run([]string{"generate"}, tc.random, tc.stdout, &errOut)
		if code != 1 || !strings.Contains(errOut.String(), tc.inStderr) {
			t.Errorf("%s: exit code = %d, stderr = %q; want 1 and %q", name, code, errOut.String(), tc.inStderr)
		}
		// The secret starts a0a1a2 in every case that read any of it.
		if strings.Contains(errOut.String(), "a0a1a2") {
			t.Errorf("%s: stderr holds a part of the secret: %q", name, errOut.String())
		}
		if buf, ok := tc.stdout.(*bytes.Buffer); ok && buf.Len() != 0 {
			t.Errorf("%s: stdout = %q, want nothing printed", name, buf.String())
		}
	}
}

// failingWriter is a stdout whose every write fails, as a file does on a
// full disk.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("no space left on device")
}

// What generate prints is a master secret that the key manager takes,
// through each source it is meant for:
//
//   - secretsource.Dir and secretsource.File: the output as a shell writes it
//     to a file under umask 077, newline included
//   - secretsource.Env: the output after its version in the variable,
//     without the newline, as "$(behemoth secret generate)" gives it
func TestGenerateFeedsTheSources(t *testing.T) {
	_, first, _ := generate(rand.Reader)
	_, second, _ := generate(rand.Reader)

	dir := t.TempDir()
	writePrivate(t, filepath.Join(dir, "1"), first)
	writePrivate(t, filepath.Join(dir, "2"), second)
	writePrivate(t, filepath.Join(dir, "current"), "2\n")

	vars := map[string]string{
		"BEHEMOTH_SECRETS":        "1:" + strings.TrimSuffix(first, "\n") + ",2:" + strings.TrimSuffix(second, "\n"),
		"BEHEMOTH_SECRET_CURRENT": "2",
	}
	lookup := func(name string) (string, bool) {
		value, ok := vars[name]
		return value, ok
	}

	for name, tc := range map[string]struct {
		source  crypto.SecretSource
		current int
	}{
		"Dir":  {secretsource.Dir{Path: dir}, 2},
		"File": {secretsource.File{Path: filepath.Join(dir, "1")}, 1},
		"Env":  {secretsource.Env{Secrets: "BEHEMOTH_SECRETS", Current: "BEHEMOTH_SECRET_CURRENT", Lookup: lookup}, 2},
	} {
		km, err := crypto.NewDefaultKeyManager(context.Background(), crypto.KeyManagerConfig{}, tc.source, nil)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got := km.CurrentVersion(); got != tc.current {
			t.Errorf("%s: current version = %d, want %d", name, got, tc.current)
		}
	}
}

// writePrivate writes content to the file at path with mode 0600, the mode
// that a shell's redirect gives a new file under umask 077.
func writePrivate(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// No command, a command other than generate, an argument and a flag are
// usage errors, with exit code 2. help or -h prints the usage, with exit
// code 0. None of them prints a secret.
func TestUsage(t *testing.T) {
	for name, tc := range map[string]struct {
		args     []string // after "secret"
		code     int
		inStdout string // "": stdout stays empty
		inStderr string // "": stderr stays empty
	}{
		"no command":      {nil, 2, "", "Usage: behemoth secret generate"},
		"help":            {[]string{"help"}, 0, "Usage: behemoth secret generate", ""},
		"-h":              {[]string{"-h"}, 0, "generate  Print a new master secret", ""},
		"unknown command": {[]string{"rotate"}, 2, "", `behemoth secret: unknown command "rotate"`},
		"command help":    {[]string{"generate", "-h"}, 0, "", "(umask 077; behemoth secret generate > secrets/2)"},
		"stray argument":  {[]string{"generate", "now"}, 2, "", `behemoth secret generate: unexpected argument "now"`},
		"unknown flag":    {[]string{"generate", "-bytes", "64"}, 2, "", "flag provided but not defined: -bytes"},
	} {
		var out, errOut bytes.Buffer
		code := secretcmd.Run(tc.args, rand.Reader, &out, &errOut)
		stdout, stderr := out.String(), errOut.String()
		if code != tc.code {
			t.Errorf("%s: exit code = %d, want %d", name, code, tc.code)
		}
		if !strings.Contains(stdout, tc.inStdout) || tc.inStdout == "" && stdout != "" {
			t.Errorf("%s: stdout = %q, want %q", name, stdout, tc.inStdout)
		}
		if !strings.Contains(stderr, tc.inStderr) || tc.inStderr == "" && stderr != "" {
			t.Errorf("%s: stderr = %q, want %q", name, stderr, tc.inStderr)
		}
		if anySecret.MatchString(stdout + stderr) {
			t.Errorf("%s: printed a secret: stdout = %q, stderr = %q", name, stdout, stderr)
		}
	}
}
