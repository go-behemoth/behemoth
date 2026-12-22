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
const runAsProgram = "CUSTOM_SERVICE_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runAsProgram) != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

// configValidate runs the program's config validate on the file at path,
// and returns its output and its exit code.
func configValidate(t *testing.T, path string) (string, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "config", "validate", "-config", path)
	cmd.Env = append(os.Environ(), runAsProgram+"=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		return string(out), 0
	}
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "%s", out)
	return string(out), exit.ExitCode()
}

// The program builds the plugins of the example's file, emaildomains among
// them.
func TestTheExampleFile(t *testing.T) {
	out, code := configValidate(t, "config.yaml")
	assert.Equal(t, 0, code, out)
	assert.Contains(t, out, "config.yaml: no problem found. Plugins: emaildomains, emailpassword.")
}

// A wrong section of emaildomains is reported without a database.
func TestAWrongSectionOfThePlugin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
version: 1
secrets: {dir: /run/secrets/behemoth}
database: {adapter: postgres, dsn: {file: /run/secrets/database-dsn}}
router: {base_url: https://auth.example.com}
plugins:
  emailpassword:
  emaildomains:
    allowed: [ada@example.com]
`), 0o600))

	out, code := configValidate(t, path)
	assert.Equal(t, 1, code, out)
	assert.Contains(t, out, `allowed[0] is "ada@example.com", which isn't a domain`)
}
