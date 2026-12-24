package emailverification_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/plugins/emailverification"
)

// TestOptionsKeys compares the keys of emailverification.Options in a configuration file with
// the saved list. A file that uses a key fails at start once the key is
// renamed or removed, so a change to this list needs a CHANGELOG entry.
func TestOptionsKeys(t *testing.T) {
	keys, err := config.Keys(emailverification.Options{})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"allow_insecure_url",
		"change_limit.max",
		"change_limit.window",
		"change_link_url",
		"change_ttl",
		"link_url",
		"require_verified",
		"revert_link_url",
		"revert_ttl",
		"send_limit.max",
		"send_limit.window",
		"ttl",
	}, keys)
}
