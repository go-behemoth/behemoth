package emaildomains

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
)

// TestOptionsKeys compares the keys of Options in a configuration file with
// the saved list. A file that sets a key fails at start once the key is
// renamed or removed, so a change to this list breaks the files that use it.
func TestOptionsKeys(t *testing.T) {
	keys, err := config.Keys(Options{})
	require.NoError(t, err)
	assert.Equal(t, []string{"allowed[]"}, keys)
}
