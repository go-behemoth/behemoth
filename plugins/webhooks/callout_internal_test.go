package webhooks

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/errs"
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

// callOut makes a callout with the default options through transport.
func callOut(t *testing.T, transport http.RoundTripper) error {
	t.Helper()
	p := New(Options{Callouts: []Callout{{Point: hooks.HookSignUpBefore, URL: "https://hooks.example.com", Secret: secretSource(fixedSecret)}}})
	require.NoError(t, p.Init(&core.AuthContext{HTTPClient: &http.Client{Transport: transport}}))
	_, err := handler(p.points[0].callouts)(&core.HookContext{Ctx: t.Context(), Point: hooks.HookSignUpBefore}, behemoth.M{})
	return err
}

// The second attempt comes after 100 ms and the third after 200 ms more, each
// up to half as long again. The wait isn't the same every time.
func TestCalloutWaitsBetweenAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		waits := map[time.Duration]bool{}
		for range 20 {
			r := &targets{start: time.Now(), answer: always(http.StatusServiceUnavailable)}
			assert.True(t, errs.IsCode(callOut(t, r), ErrorCodeHookUnavailable))
			got := r.attempts()
			require.Len(t, got, 3)
			first, second := got[1].after-got[0].after, got[2].after-got[1].after
			assert.True(t, first >= 100*time.Millisecond && first <= 150*time.Millisecond, "%s", first)
			assert.True(t, second >= 200*time.Millisecond && second <= 300*time.Millisecond, "%s", second)
			waits[first] = true
		}
		assert.Greater(t, len(waits), 1)
	})
}

// A callout without a Timeout gives up after 5 seconds. Its error has the
// cause, for an application that looks for it.
func TestCalloutHasATimeoutByDefault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		err := callOut(t, &targets{start: start, answer: func(ctx context.Context, _ string, _ int) (int, error) { return hang(ctx) }})
		assert.True(t, errs.IsCode(err, ErrorCodeHookUnavailable))
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, 5*time.Second, time.Since(start))
	})
}
