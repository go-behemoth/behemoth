package webhook

import (
	"testing"
	"time"

	"github.com/go-behemoth/behemoth/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The client NewPoster builds waits 15 seconds for an answer.
func TestNewPosterSetsTheDefaultTimeout(t *testing.T) {
	p, err := NewPoster("https://hooks.example.com/mail", crypto.StaticSecretSource{}, nil)
	require.NoError(t, err)
	assert.Equal(t, 15*time.Second, p.client.Timeout)
}
