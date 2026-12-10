package phonenumber_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/plugins/phonenumber"
)

// TestOptionsKeys compares the keys of phonenumber.Options in a configuration file with
// the saved list. A file that uses a key fails at start once the key is
// renamed or removed, so a change to this list needs a CHANGELOG entry.
func TestOptionsKeys(t *testing.T) {
	keys, err := config.Keys(phonenumber.Options{})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"code_length",
		"code_ttl",
		"max_attempts",
		"password_reset",
		"send_limit.max",
		"send_limit.window",
		"wait_for_send",
	}, keys)
}
