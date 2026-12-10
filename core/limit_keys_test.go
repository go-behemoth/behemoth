package core_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
)

// TestLimitKeys compares the keys of core.Limit in a configuration file with
// the saved list. A file that uses a key fails at start once the key is
// renamed or removed, so a change to this list needs a CHANGELOG entry.
func TestLimitKeys(t *testing.T) {
	keys, err := config.Keys(core.Limit{})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"max",
		"window",
	}, keys)
}
