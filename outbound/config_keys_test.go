package outbound_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/outbound"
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
		{outbound.Options{}, []string{
			"follow_redirects",
			"timeout",
			"user_agent",
		}},
	} {
		keys, err := config.Keys(tc.settings)
		require.NoError(t, err, "%T", tc.settings)
		assert.Equal(t, tc.want, keys, "%T", tc.settings)
	}
}
