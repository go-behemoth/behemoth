package webhooks_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/plugins/webhooks"
)

// TestOptionsKeys compares the keys of webhooks.Options in a configuration
// file with the saved list. A file that uses a key fails at start once the
// key is renamed or removed, so a change to this list needs a CHANGELOG
// entry.
func TestOptionsKeys(t *testing.T) {
	keys, err := config.Keys(webhooks.Options{})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"callouts[].on_failure",
		"callouts[].point",
		"callouts[].secret",
		"callouts[].timeout",
		"callouts[].url",
		"events.*.points[]",
		"events.*.secret",
		"events.*.url",
		"redact_keys[]",
	}, keys)
}
