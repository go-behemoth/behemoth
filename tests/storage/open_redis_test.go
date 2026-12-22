package models

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"

	"github.com/go-behemoth/behemoth/secretsource"
	"github.com/go-behemoth/behemoth/storage/adapters/redis"
	"github.com/go-behemoth/behemoth/storage/keyvalue"
	"github.com/go-behemoth/behemoth/tests/testutils"
)

// openRedis opens the Redis at url through keyvalue.Open, within 10 seconds.
func openRedis(t *testing.T, url string) (*keyvalue.Opened, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	return keyvalue.Open(ctx, []keyvalue.Opener{redis.Opener()}, keyvalue.Config{
		Adapter: "redis",
		URL: secretsource.Variable{
			Name:   "REDIS_URL",
			Lookup: func(string) (string, bool) { return url, true },
		},
	})
}

// TestRedisOpener opens a Redis that has a password through keyvalue.Open.
func TestRedisOpener(t *testing.T) {
	ctx := context.Background()
	_, url, stop := testutils.StartRedis(t, ctx, testcontainers.WithCmdArgs("--requirepass", "s/cret"))
	t.Cleanup(stop)
	withPassword := func(password string) string {
		return strings.Replace(url, "redis://", "redis://:"+password+"@", 1)
	}

	t.Run("opens a storage that answers, and closes it", func(t *testing.T) {
		opened, err := openRedis(t, withPassword("s%2Fcret"))
		require.NoError(t, err)
		require.NoError(t, opened.Storage.Set(ctx, "key", "value", 60))
		got, err := opened.Storage.Get(ctx, "key")
		require.NoError(t, err)
		assert.Equal(t, "value", got)

		require.NoError(t, opened.Close())
		_, err = opened.Storage.Get(ctx, "key")
		assert.ErrorContains(t, err, "client is closed")
	})

	t.Run("each database number has its own keys", func(t *testing.T) {
		zero, err := openRedis(t, withPassword("s%2Fcret")+"/0")
		require.NoError(t, err)
		defer func() { _ = zero.Close() }()
		one, err := openRedis(t, withPassword("s%2Fcret")+"/1")
		require.NoError(t, err)
		defer func() { _ = one.Close() }()

		require.NoError(t, zero.Storage.Set(ctx, "shared", "of zero", 60))
		_, err = one.Storage.Get(ctx, "shared")
		assert.Error(t, err)
	})

	for name, tc := range map[string]struct{ url, want string }{
		"a wrong password": {withPassword("wrong-hunter2"), "WRONGPASS"},
		"no password":      {url, "NOAUTH"},
	} {
		t.Run(name, func(t *testing.T) {
			opened, err := openRedis(t, tc.url)
			require.Error(t, err)
			assert.Nil(t, opened)
			assert.ErrorContains(t, err, "open the redis storage: ping Redis: ")
			assert.ErrorContains(t, err, tc.want)
			assert.NotContains(t, err.Error(), "hunter2")
		})
	}
}

// tlsURLVariable holds the URL that TestRedisOpenerTrustsTheSystemAuthorities
// opens. TestRedisOpenerOverTLS sets it in the process it starts.
const tlsURLVariable = "BEHEMOTH_TEST_REDIS_TLS_URL"

// TestRedisOpenerOverTLS opens a Redis that takes only TLS, with a
// certificate from an authority of its own. This process doesn't trust the
// authority, so the opener refuses the server. A second process that names
// the authority in SSL_CERT_FILE connects: Go reads that variable once per
// process.
func TestRedisOpenerOverTLS(t *testing.T) {
	ctx := context.Background()
	c, url, stop := testutils.StartRedis(t, ctx, tcredis.WithTLS(),
		testcontainers.WithCmdArgs("--tls-auth-clients", "no"))
	t.Cleanup(stop)
	require.True(t, strings.HasPrefix(url, "rediss://"), url)

	_, err := openRedis(t, url)
	require.ErrorContains(t, err, "certificate signed by unknown authority")

	r, err := c.CopyFileFromContainer(ctx, "/tls/ca.crt")
	require.NoError(t, err)
	ca, err := io.ReadAll(r)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "ca.crt")
	require.NoError(t, os.WriteFile(path, ca, 0o600))

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRedisOpenerTrustsTheSystemAuthorities$", "-test.v")
	cmd.Env = append(os.Environ(), "SSL_CERT_FILE="+path, tlsURLVariable+"="+url)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.Contains(t, string(out), "--- PASS: TestRedisOpenerTrustsTheSystemAuthorities")
}

// TestRedisOpenerTrustsTheSystemAuthorities is the second process of
// TestRedisOpenerOverTLS.
func TestRedisOpenerTrustsTheSystemAuthorities(t *testing.T) {
	url := os.Getenv(tlsURLVariable)
	if url == "" {
		t.Skip("TestRedisOpenerOverTLS runs it")
	}
	opened, err := openRedis(t, url)
	require.NoError(t, err)
	require.NoError(t, opened.Storage.Set(t.Context(), "key", "value", 60))
	require.NoError(t, opened.Close())
}
