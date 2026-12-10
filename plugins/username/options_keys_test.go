package username_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/plugins/username"
)

// TestOptionsKeys compares the keys of username.Options in a configuration file with
// the saved list. A file that uses a key fails at start once the key is
// renamed or removed, so a change to this list needs a CHANGELOG entry.
func TestOptionsKeys(t *testing.T) {
	keys, err := config.Keys(username.Options{})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"availability_route",
		"max_length",
		"min_length",
		"require_at_sign_up",
		"reserved[]",
	}, keys)
}
