package messaging

import (
	"testing"
	"time"
)

// The client of a poster without an HTTPClient waits for Timeout, or for 15
// seconds when it is zero.
func TestDefaultClientTimeout(t *testing.T) {
	for timeout, want := range map[time.Duration]time.Duration{0: 15 * time.Second, 3 * time.Second: 3 * time.Second} {
		if got := defaultClient(PostOptions{Timeout: timeout}, nil).Timeout; got != want {
			t.Errorf("Timeout %s gives a client with %s, want %s", timeout, got, want)
		}
	}
}
