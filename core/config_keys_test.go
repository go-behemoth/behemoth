package core_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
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
		{core.SessionConfig{}, []string{
			"cache_failure_mode",
			"cache_timeout",
			"capture_ip_and_agent",
			"evict_oldest_on_limit",
			"expires_in",
			"fresh_age",
			"max_concurrent",
			"pending_expires_in",
			"unversioned_cache_ttl",
			"update_age",
			"versioned_cache_ttl",
		}},
		{core.TokenConfig{}, []string{
			"ttl_overrides.*",
		}},
		{core.RateLimitConfig{}, []string{
			"failure_mode",
			"rules.*.disabled",
			"rules.*.failure_mode",
			"rules.*.limit.max",
			"rules.*.limit.window",
			"rules.*.timeout",
			"timeout",
		}},
		{core.AuditConfig{}, []string{
			"omit_ip_and_agent",
		}},
	} {
		keys, err := config.Keys(tc.settings)
		require.NoError(t, err, "%T", tc.settings)
		assert.Equal(t, tc.want, keys, "%T", tc.settings)
	}
}
