package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runAsProgram makes the test binary run main instead of the tests.
const runAsProgram = "BEHEMOTHD_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runAsProgram) != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

// The program has the first-party plugins and databases, and it reads its
// arguments and its environment from the process.
func TestProgram(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
version: 1
secrets: {dir: /run/secrets/behemoth}
database: {adapter: mysql, dsn: {file: /run/secrets/database-dsn}}
router: {base_url: https://auth.example.com}
plugins:
  emailpassword:
`), 0o600))
	command := func(environ ...string) *exec.Cmd {
		cmd := exec.Command(os.Args[0], "config", "validate", "-config", path)
		cmd.Env = append(append(os.Environ(), runAsProgram+"=1"), environ...)
		return cmd
	}

	out, err := command().CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.Contains(t, string(out), path+": no problem found. Plugins: emailpassword.")

	out, err = command("BEHEMOTH_CONFIG__DATABASE__ADAPTER=oracle").CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	assert.Equal(t, 1, exit.ExitCode())
	assert.Contains(t, string(out), `BEHEMOTH_CONFIG__DATABASE__ADAPTER: database.adapter: no database is named "oracle" (known: mysql, postgres)`)
}
