package main

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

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

// SIGTERM is how a container's platform stops a command. The one here waits
// for a database that accepts its connection and never answers.
func TestSIGTERMStopsACommand(t *testing.T) {
	server, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer server.Close()
	connected := make(chan struct{})
	go func() {
		conn, err := server.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		close(connected)
		_, _ = conn.Read(make([]byte, 1)) // keeps the connection until the program is gone
		time.Sleep(time.Minute)
	}()

	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
version: 1
secrets: {dir: /run/secrets/behemoth}
database: {adapter: postgres, dsn: {env: TEST_DSN}}
router: {base_url: https://auth.example.com}
`), 0o600))
	cmd := exec.CommandContext(t.Context(), os.Args[0], "migrate", "-config", path)
	cmd.Env = append(os.Environ(), runAsProgram+"=1", fmt.Sprintf("TEST_DSN=postgres://app:hunter2@%s/app?sslmode=disable", server.Addr()))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	require.NoError(t, cmd.Start())
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()

	select {
	case <-connected:
	case err := <-ended:
		t.Fatalf("the program ended before it connected: %v\n%s", err, out.String())
	}
	require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
	select {
	case err = <-ended:
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("the program went on after SIGTERM")
	}
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	assert.Equal(t, 1, exit.ExitCode(), "the command ended by itself, and wasn't killed by the signal")
	assert.Contains(t, out.String(), "behemothd migrate: ")
	assert.NotContains(t, out.String(), "hunter2")
}
