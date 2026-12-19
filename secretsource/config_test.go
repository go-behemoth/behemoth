package secretsource_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/secretsource"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
)

// TestConfigKeys compares the keys of Config in a configuration file with the
// saved list. A file that uses a key fails at start once the key is renamed
// or removed, so a change to this list needs a CHANGELOG entry.
func TestConfigKeys(t *testing.T) {
	keys, err := config.Keys(secretsource.Config{})
	require.NoError(t, err)
	assert.Equal(t, []string{"dir", "env.current", "env.secrets", "interval"}, keys)
}

// Each form of the section gives its source. The directory gets the
// telemetry, and both give versions to a key manager.
func TestConfigNamesTheSource(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "1", secretV1, 0o400)
	writeFile(t, dir, "2", secretV2, 0o400)
	writeFile(t, dir, "current", "2", 0o400)
	t.Setenv("BEHEMOTH_TEST_SECRETS", "1:"+secretV1+",2:"+secretV2)
	t.Setenv("BEHEMOTH_TEST_CURRENT", "2")
	tel, _ := telemetrytest.New()

	for name, tc := range map[string]struct {
		section   map[string]any
		want      crypto.SecretSource
		watchable bool
	}{
		"a directory": {
			map[string]any{"dir": dir, "interval": "10s"},
			secretsource.Dir{Path: dir, Interval: 10 * time.Second, Telemetry: tel}, true,
		},
		"a directory with the default interval": {
			map[string]any{"dir": dir}, secretsource.Dir{Path: dir, Telemetry: tel}, true,
		},
		"two variables": {
			map[string]any{"env": map[string]any{"secrets": "BEHEMOTH_TEST_SECRETS", "current": "BEHEMOTH_TEST_CURRENT"}},
			secretsource.Env{Secrets: "BEHEMOTH_TEST_SECRETS", Current: "BEHEMOTH_TEST_CURRENT"}, false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var cfg secretsource.Config
			require.NoError(t, config.Decode(tc.section, &cfg))
			source, err := cfg.Source(tel)
			require.NoError(t, err)
			assert.Equal(t, tc.want, source)

			suite, err := crypto.New(t.Context(), crypto.Config{Secrets: source}, nil)
			require.NoError(t, err)
			assert.Equal(t, 2, suite.Keys.CurrentVersion())
			assert.ElementsMatch(t, []int{1, 2}, suite.Keys.Versions())
			assert.Equal(t, tc.watchable, suite.Watchable())
		})
	}
}

// Config refuses each section that can't name a source, before anything is
// read, and no error holds a part of a secret written in the wrong place.
func TestConfigRefuses(t *testing.T) {
	absolute := filepath.Join(t.TempDir(), "missing")
	env := secretsource.Env{Secrets: "BEHEMOTH_SECRETS", Current: "BEHEMOTH_SECRET_CURRENT"}
	for name, tc := range map[string]struct {
		cfg  secretsource.Config
		want string
	}{
		"nothing":                     {secretsource.Config{}, "it names no source"},
		"an interval alone":           {secretsource.Config{Interval: time.Second}, "it names no source"},
		"both":                        {secretsource.Config{Dir: absolute, Env: env}, "both Dir and Env are set"},
		"a directory and one name":    {secretsource.Config{Dir: absolute, Env: secretsource.Env{Current: "X"}}, "both Dir and Env are set"},
		"a relative directory":        {secretsource.Config{Dir: "secrets/behemoth"}, "Dir is not an absolute path"},
		"the secret as the directory": {secretsource.Config{Dir: secretV1}, "Dir is not an absolute path"},
		"a negative interval":         {secretsource.Config{Dir: absolute, Interval: -time.Second}, "Interval is negative: -1s"},
		"an interval with env":        {secretsource.Config{Env: env, Interval: time.Second}, "Interval is set and Dir is not"},
		"no secrets variable":         {secretsource.Config{Env: secretsource.Env{Current: "BEHEMOTH_SECRET_CURRENT"}}, "Env.Secrets is empty: name the variable that holds the versions"},
		"no current variable":         {secretsource.Config{Env: secretsource.Env{Secrets: "BEHEMOTH_SECRETS"}}, "Env.Current is empty: name the variable that holds the current version's number"},
		"the secrets themselves":      {secretsource.Config{Env: secretsource.Env{Secrets: "v1:" + secretV1, Current: "BEHEMOTH_SECRET_CURRENT"}}, "Env.Secrets is not a variable's name: it has a character other than"},
		"the version itself":          {secretsource.Config{Env: secretsource.Env{Secrets: "BEHEMOTH_SECRETS", Current: "2"}}, "Env.Current is not a variable's name: it starts with a digit"},
		"one variable for both":       {secretsource.Config{Env: secretsource.Env{Secrets: "BEHEMOTH_SECRETS", Current: "BEHEMOTH_SECRETS"}}, "name the same variable"},
	} {
		t.Run(name, func(t *testing.T) {
			assertConfigError(t, tc.cfg.Validate(), []string{"secretsource.Config", tc.want}, secretV1)
			source, err := tc.cfg.Source(nil)
			assert.Nil(t, source)
			assertConfigError(t, err, []string{tc.want}, secretV1)
		})
	}
}

// Validate and Source read nothing, so a directory that doesn't exist fails
// the first load.
func TestConfigReadsNothing(t *testing.T) {
	cfg := secretsource.Config{Dir: filepath.Join(t.TempDir(), "missing")}
	source, err := cfg.Source(nil)
	require.NoError(t, err)
	_, _, err = source.Load(t.Context())
	assertConfigError(t, err, []string{"missing"})
}
