package emailpassword_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
)

// TestOptionsKeys compares the keys of emailpassword.Options in a configuration file with
// the saved list. A file that uses a key fails at start once the key is
// renamed or removed, so a change to this list needs a CHANGELOG entry.
func TestOptionsKeys(t *testing.T) {
	keys, err := config.Keys(emailpassword.Options{})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"max_password_length",
		"min_password_length",
		"reset.allow_insecure_url",
		"reset.leave_email_unverified",
		"reset.link_url",
		"reset.request_limit.max",
		"reset.request_limit.window",
		"reset.ttl",
		"reset.wait_for_send",
	}, keys)
}
