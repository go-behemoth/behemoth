package secretsource_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-behemoth/behemoth/secretsource"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A File returns its content as version 1, the current one, without one
// trailing newline. It reads a file that its group can read.
func TestFileReadsOneSecret(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "client_secret", pasted+"\n", 0o440)

	secrets, current, err := secretsource.File{Path: filepath.Join(dir, "client_secret")}.Load(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, current)
	assert.Equal(t, map[int]string{1: pasted}, secrets)
}

// A File refuses an empty path, a file it can't read, an empty file, a
// directory, and a file that other users can read. Each error is a
// configuration error that names the file, and holds no part of the secret.
func TestFileRefuses(t *testing.T) {
	skipOnWindows(t)
	cases := []struct {
		name  string
		setup func(t *testing.T, dir string) string
		want  []string
	}{
		{"an empty path", func(*testing.T, string) string { return "" }, []string{"Path is empty"}},
		{"a file that doesn't exist", func(_ *testing.T, dir string) string {
			return filepath.Join(dir, "missing")
		}, []string{"missing: no such file"}},
		{"an empty file", func(t *testing.T, dir string) string {
			writeFile(t, dir, "secret", "", 0o400)
			return filepath.Join(dir, "secret")
		}, []string{"secret is empty"}},
		{"a directory", func(t *testing.T, dir string) string {
			require.NoError(t, os.Mkdir(filepath.Join(dir, "secret"), 0o700))
			return filepath.Join(dir, "secret")
		}, []string{"secret is a directory"}},
		{"a file others can read", func(t *testing.T, dir string) string {
			writeFile(t, dir, "secret", pasted, 0o604)
			return filepath.Join(dir, "secret")
		}, []string{"has mode 0604, which lets other users read it"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := c.setup(t, t.TempDir())
			_, _, err := secretsource.File{Path: path}.Load(t.Context())
			assertConfigError(t, err, c.want, pasted)
		})
	}
}
