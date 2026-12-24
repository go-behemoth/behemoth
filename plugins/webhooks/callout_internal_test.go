package webhooks

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// A wait that would end after the context returns at once, so a refused
// operation isn't held for the rest of the timeout.
func TestSleepReturnsAtOnceWithoutTheTime(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	start := time.Now()
	assert.False(t, sleep(ctx, time.Hour))
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.True(t, sleep(ctx, time.Millisecond))
}
