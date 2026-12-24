package magiclink_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/plugins/magiclink"
)

// TestOptionsKeys compares the keys of magiclink.Options in a configuration file with
// the saved list. A file that uses a key fails at start once the key is
// renamed or removed, so a change to this list needs a CHANGELOG entry.
func TestOptionsKeys(t *testing.T) {
	keys, err := config.Keys(magiclink.Options{})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"allow_insecure_url",
		"leave_email_unverified",
		"link_url",
		"request_limit.max",
		"request_limit.window",
		"ttl",
		"wait_for_send",
	}, keys)
}
