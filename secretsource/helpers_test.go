package secretsource_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth/errs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Two master secrets of 32 bytes, in hex, as a key manager takes them.
var (
	secretV1 = strings.Repeat("a1", 32)
	secretV2 = strings.Repeat("b2", 32)
)

// pasted is a value that no error may hold any part of. The tests put it
// where a secret could end up by mistake, such as in current.
const pasted = "Zq8xWv3KpL0mN7rT"

// writeFile writes content to the file name in dir, with mode set exactly:
// the process's umask does not change it.
func writeFile(t *testing.T, dir, name, content string, mode fs.FileMode) {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(content), mode))
	require.NoError(t, os.Chmod(path, mode))
}

// assertConfigError checks that err is a configuration error whose message
// holds each of want and no part of the secrets.
func assertConfigError(t *testing.T, err error, want []string, secrets ...string) {
	t.Helper()
	require.Error(t, err)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "a configuration error: %v", err)
	for _, w := range want {
		assert.Contains(t, err.Error(), w)
	}
	for _, s := range secrets {
		assertNoPartOf(t, err.Error(), s)
	}
}

// assertNoPartOf checks that msg holds no six characters in a row of
// secret.
func assertNoPartOf(t *testing.T, msg, secret string) {
	t.Helper()
	const part = 6
	for i := 0; i+part <= len(secret); i++ {
		if strings.Contains(msg, secret[i:i+part]) {
			t.Errorf("%q holds %q, a part of a secret", msg, secret[i:i+part])
			return
		}
	}
}

// skipOnWindows skips a test of mode bits or links, which Windows lacks or
// restricts.
func skipOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no mode bits for other users, and links need a privilege")
	}
}
