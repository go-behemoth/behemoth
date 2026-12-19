package crypto_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/crypto"
)

// TestConfigKeys compares the keys that each settings struct takes from a
// configuration file with the saved list. A file that uses a key fails at
// start once the key is renamed or removed, so a change to a list needs a
// CHANGELOG entry.
func TestConfigKeys(t *testing.T) {
	for _, tc := range []struct {
		settings any
		want     []string
	}{
		{crypto.JWTConfig{}, []string{
			"audiences.*[]",
			"issuer",
			"jwks_path",
			"ttl.*",
		}},
		{crypto.Params{}, []string{
			"iterations",
			"key_length",
			"memory_kib",
			"parallelism",
			"salt_length",
		}},
		{crypto.PasswordLimit{}, []string{
			"max_concurrent",
			"max_wait",
		}},
	} {
		keys, err := config.Keys(tc.settings)
		require.NoError(t, err, "%T", tc.settings)
		assert.Equal(t, tc.want, keys, "%T", tc.settings)
	}
}
