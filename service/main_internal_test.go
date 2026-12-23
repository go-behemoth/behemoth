package service

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runWith runs the program with args and returns its exit code and output.
func runWith(args []string, environ ...string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = run(context.Background(), args, environ, noCgroup, nil, &out, &errOut, Builtin())
	return code, out.String(), errOut.String()
}

func TestConfigValidate(t *testing.T) {
	path := writeFile(t, fileWith(nil))
	code, stdout, stderr := runWith([]string{"config", "validate", "-config", path}, "BEHEMOTH_CONFIG__PLUGINS__USERNAME=")
	assert.Equal(t, 0, code)
	assert.True(t, strings.HasPrefix(stdout, path+": no problem found. Plugins: emailpassword, username.\nNot checked: "), stdout)
	assert.Empty(t, stderr)

	code, stdout, _ = runWith([]string{"config", "validate", "-config", writeFile(t, fileWith(map[string]string{"plugins": ""}))})
	assert.Equal(t, 0, code)
	assert.Contains(t, stdout, "Plugins: none.")
}

func TestConfigValidateReportsProblems(t *testing.T) {
	path := writeFile(t, fileWith(map[string]string{"router": "", "session": "{fresh_age: -1s}"}))
	code, stdout, stderr := runWith([]string{"config", "validate", "-config", path})
	assert.Equal(t, 1, code)
	assert.Empty(t, stdout)
	assert.Equal(t, 2, strings.Count(stderr, "\n"), stderr)
	assert.Equal(t, 2, strings.Count(stderr, path+": "), stderr)
}

func TestConfigValidateReadsTheDefaultPath(t *testing.T) {
	code, _, stderr := runWith([]string{"config", "validate", "-h"})
	assert.Equal(t, 0, code)
	assert.Contains(t, stderr, `(default "/etc/behemoth/config.yaml")`)
	assert.Contains(t, stderr, "BEHEMOTH_CONFIG__DATABASE__ADAPTER, overrides the key")
}

func TestUsage(t *testing.T) {
	for name, tc := range map[string]struct {
		args   []string
		code   int
		stdout string
		stderr string
	}{
		"help":                {[]string{"help"}, 0, "Usage: behemothd <command>", ""},
		"-h":                  {[]string{"-h"}, 0, "Usage: behemothd <command>", ""},
		"no command":          {nil, 2, "", "Usage: behemothd <command>"},
		"an unknown command":  {[]string{"sevre"}, 2, "", `behemothd: unknown command "sevre"`},
		"config alone":        {[]string{"config"}, 2, "", `behemothd: unknown command "config"`},
		"an unknown config":   {[]string{"config", "check", "x"}, 2, "", `behemothd: unknown command "config check"`},
		"secret alone":        {[]string{"secret"}, 2, "", "Usage: behemothd secret generate [-webhook | -service]"},
		"an unknown secret":   {[]string{"secret", "rotate"}, 2, "", `behemothd secret: unknown command "rotate"`},
		"an unknown flag":     {[]string{"config", "validate", "-file", "x"}, 2, "", "flag provided but not defined: -file"},
		"a file without flag": {[]string{"config", "validate", "x.yaml"}, 2, "", `behemothd config validate: unexpected argument "x.yaml"`},
	} {
		t.Run(name, func(t *testing.T) {
			code, stdout, stderr := runWith(tc.args)
			assert.Equal(t, tc.code, code)
			for _, out := range []struct{ got, want string }{{stdout, tc.stdout}, {stderr, tc.stderr}} {
				if out.want == "" {
					assert.Empty(t, out.got)
				} else {
					assert.True(t, strings.HasPrefix(out.got, out.want), out.got)
				}
			}
		})
	}
}

// secret generate needs no configuration file, and what it prints fits the
// sections that take it: the master secret, the secret of the mail and SMS
// URLs, and the key of a service that calls.
func TestSecretGenerate(t *testing.T) {
	dir := secretFiles(t)
	writeServiceKey(t, dir, "replaced below")
	for flags, file := range map[string]string{"": "master/1", "-webhook": "mail", "-service": "orders/1"} {
		code, stdout, stderr := runWith(append([]string{"secret", "generate"}, strings.Fields(flags)...))
		require.Equal(t, 0, code, stderr)
		assert.Empty(t, stderr)
		require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(stdout), 0o600))
	}
	svc, err := startWith(t, startFile(dir, "https://m.example.com", map[string]string{"services": servicesSection(dir)}), &testDatabase{events: &events{}}, nil)
	require.NoError(t, err)
	require.NoError(t, svc.close(t.Context()))

	_, stdout, _ := runWith([]string{"help"})
	assert.Contains(t, stdout, "\n  secret generate  Print a new master secret")
	_, _, stderr := runWith([]string{"secret", "generate", "-h"})
	assert.Contains(t, stderr, "(umask 077; behemothd secret generate > secrets/2)")
}
