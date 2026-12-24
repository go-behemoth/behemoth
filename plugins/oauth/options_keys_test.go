package oauth_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/plugins/oauth"
)

// TestOptionsKeys compares the keys of oauth.Options in a configuration file with
// the saved list. A file that uses a key fails at start once the key is
// renamed or removed, so a change to this list needs a CHANGELOG entry.
func TestOptionsKeys(t *testing.T) {
	keys, err := config.Keys(oauth.Options{})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"allow_insecure_url",
		"callback_url",
		"link_by_verified_email[]",
		"providers[].client_id",
		"providers[].client_secret",
		"providers[].id",
		"providers[].issuer",
		"providers[].kind",
		"providers[].scopes[]",
		"state_ttl",
		"store_tokens[]",
	}, keys)
}
