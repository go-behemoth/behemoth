package twofactor_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/plugins/twofactor"
)

// TestOptionsKeys compares the keys of twofactor.Options in a configuration file with
// the saved list. A file that uses a key fails at start once the key is
// renamed or removed, so a change to this list needs a CHANGELOG entry.
func TestOptionsKeys(t *testing.T) {
	keys, err := config.Keys(twofactor.Options{})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"code_length",
		"code_ttl",
		"issuer",
		"max_attempts",
		"max_failures",
		"methods[]",
		"recovery_codes",
		"send_limit.max",
		"send_limit.window",
		"verify_limit.max",
		"verify_limit.window",
		"wait_for_send",
	}, keys)
}
