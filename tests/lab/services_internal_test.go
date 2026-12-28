package lab

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deliver puts an event into the receiver, as a request of the webhooks plugin
// does.
func deliver(l *Lab, event Event) {
	l.outside.receiver.mu.Lock()
	defer l.outside.receiver.mu.Unlock()
	l.outside.receiver.add(event)
}

// Each fault does what its method says, through a server and in memory, and ends
// with Restore.
func TestServiceFaults(t *testing.T) {
	outside, err := newOutside()
	require.NoError(t, err)
	server := httptest.NewServer(outside)
	defer server.Close()
	for name, transport := range map[string]http.RoundTripper{
		"through a server": reroute{strings.TrimPrefix(server.URL, "http://")},
		"in memory":        inMemory{outside},
	} {
		t.Run(name, func(t *testing.T) {
			// l := &Lab{TB: t, t: t, running: newRunning()}
			l := newLab(t)
			l.outside = outside
			client := &http.Client{Transport: transport}
			ask := func(path string, limit time.Duration) (status int, err error) {
				ctx, cancel := context.WithTimeout(t.Context(), limit)
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, issuerOf(Acme)+path, strings.NewReader("a=b"))
				require.NoError(t, err)
				res, err := client.Do(req)
				if err != nil {
					return 0, err
				}
				defer res.Body.Close()
				_, err = io.Copy(io.Discard, res.Body)
				return res.StatusCode, err
			}
			answers := func(path string) {
				t.Helper()
				status, err := ask(path, time.Minute)
				require.NoError(t, err)
				assert.Equal(t, http.StatusOK, status)
			}
			acme, before := l.Provider(Acme), l.Asked(Acme, "/jwks")

			acme.Slow(50 * time.Millisecond)
			assert.False(t, l.faulted(), "a slow service is no fault")
			assert.Empty(t, outside.restore())
			start := time.Now()
			answers("/jwks")
			assert.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond, "also after Restore")
			acme.Slow(0)
			before++

			acme.Refuse()
			_, err := ask("/jwks", time.Minute)
			assert.ErrorContains(t, err, "EOF")
			assert.Equal(t, before, l.Asked(Acme, "/jwks"), "the provider doesn't see the request")

			acme.Fail(http.StatusTeapot) // replaces the fault before
			status, err := ask("/jwks", time.Minute)
			require.NoError(t, err)
			assert.Equal(t, http.StatusTeapot, status)
			assert.Equal(t, before, l.Asked(Acme, "/jwks"))

			acme.LoseAnswers()
			_, err = ask("/jwks", time.Minute)
			assert.ErrorContains(t, err, "EOF")
			assert.Equal(t, before+1, l.Asked(Acme, "/jwks"), "the provider did what it was asked")

			acme.Delay(50 * time.Millisecond)
			start = time.Now()
			answers("/jwks")
			assert.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond)

			acme.Hang()
			_, err = ask("/jwks", 50*time.Millisecond)
			assert.ErrorIs(t, err, context.DeadlineExceeded)
			assert.Equal(t, before+2, l.Asked(Acme, "/jwks"), "a caller that gave up is not served later")
			done := make(chan struct{})
			go func() { defer close(done); answers("/jwks") }()
			acme.Await(2)
			assert.Empty(t, outside.restore())
			<-done
			assert.Equal(t, before+3, l.Asked(Acme, "/jwks"), "a caller that still waited is served")

			acme.Refuse()
			acme.At("/jwks").Delay(time.Millisecond)
			answers("/jwks") // the fault of the path goes before that of the host
			assert.Equal(t, []string{"acme ends each connection"}, outside.restore())
			answers("/jwks")
			assert.Empty(t, outside.refusals())
		})
	}
}

// In a Bubble, a fault costs no time, and an Await that nothing meets ends the
// test.
func TestServiceFaultsInABubble(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		outside, err := newOutside()
		require.NoError(t, err)
		// l := &Lab{TB: t, t: t, running: newRunning()}
		l := newLab(t)
		l.outside = outside
		client := &http.Client{Transport: inMemory{outside}, Timeout: time.Hour}
		l.Provider(Acme).Hang()
		start := time.Now()
		_, err = client.Get(issuerOf(Acme) + "/jwks")
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, time.Hour, time.Since(start))
		assert.Contains(t, ends(t, l, func() { l.Provider(Acme).Await(2) }), "1 of 2 requests met its fault")
		assert.Contains(t, ends(t, l, func() { l.MailReceiver().Await(1) }), "it has no fault to wait for")
		outside.restore()
	})
}
