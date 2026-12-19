package engine

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakePurger records when it was asked to purge, and up to what. run, when
// set, is the purge.
type fakePurger struct {
	at   []time.Time
	opts []store.PurgeOptions
	run  func(ctx context.Context, n int) error // n counts from 1
}

func (p *fakePurger) Now() time.Time { return time.Now() }

func (p *fakePurger) Purge(ctx context.Context, opts store.PurgeOptions) error {
	p.at, p.opts = append(p.at, time.Now()), append(p.opts, opts)
	if p.run != nil {
		return p.run(ctx, len(p.at))
	}
	return nil
}

// The first purge comes in the second half of the first interval, at a time
// that differs between runs, and the next ones an interval apart.
func TestPurgesRunAnIntervalApart(t *testing.T) {
	firsts := map[time.Duration]bool{}
	for range 50 {
		synctest.Test(t, func(t *testing.T) {
			p, start := &fakePurger{}, time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Hour)
			defer cancel()
			_, rec := telemetrytest.New()
			runPurges(ctx, p, PurgeConfig{Interval: time.Hour}, rec.Logger)

			require.GreaterOrEqual(t, len(p.at), 4)
			first := p.at[0].Sub(start)
			assert.Greater(t, first, 30*time.Minute)
			assert.LessOrEqual(t, first, time.Hour)
			firsts[first] = true
			for i := 1; i < len(p.at); i++ {
				assert.Equal(t, time.Hour, p.at[i].Sub(p.at[i-1]))
			}
			assert.Empty(t, rec.Logger.Entries(), "a purge that works logs nothing")
		})
	}
	assert.Greater(t, len(firsts), 1, "the first purge is spread")
}

// The shortest interval there is has a first purge too.
func TestFirstPurgeOfAShortInterval(t *testing.T) {
	for _, interval := range []time.Duration{1, 2, 3} {
		for range 20 {
			got := firstPurgeAfter(interval)
			assert.Greater(t, got, time.Duration(0))
			assert.LessOrEqual(t, got, interval)
		}
	}
}

// The end of the context before the first purge, or between two, stops the
// purges at once.
func TestPurgesStopWithTheContext(t *testing.T) {
	for name, tc := range map[string]struct {
		after  time.Duration
		purges int
	}{
		"before the first":    {time.Minute, 0},
		"after the first one": {61 * time.Minute, 1},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, start := &fakePurger{}, time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), tc.after)
				defer cancel()
				_, rec := telemetrytest.New()
				runPurges(ctx, p, PurgeConfig{Interval: time.Hour}, rec.Logger)
				assert.Equal(t, tc.after, time.Since(start))
				assert.GreaterOrEqual(t, len(p.at), tc.purges)
				assert.LessOrEqual(t, len(p.at), tc.purges+1)
				assert.Empty(t, rec.Logger.Entries())
			})
		})
	}
}

// A purge that fails is logged at Warn, and the next one runs. One that the
// end of the context interrupts logs nothing.
func TestAFailedPurgeIsLoggedAndTriedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := &fakePurger{run: func(ctx context.Context, n int) error {
			switch n {
			case 1:
				return errors.New("store: purge sessions: connection refused")
			case 3:
				cancel()
				return ctx.Err()
			}
			return nil
		}}
		_, rec := telemetrytest.New()
		runPurges(ctx, p, PurgeConfig{Interval: time.Hour}, rec.Logger)

		assert.Len(t, p.at, 3)
		lines := rec.Logger.Entries()
		require.Len(t, lines, 1)
		assert.Equal(t, slog.LevelWarn, lines[0].Level)
		assert.Equal(t, "purge of old rows failed; trying again at the next interval", lines[0].Message)
		assert.Equal(t, "store: purge sessions: connection refused", lines[0].Fields["error"])
		assert.Equal(t, "1h0m0s", lines[0].Fields["interval"])
	})
}

// Each purge counts its retentions back from its own start. The default
// keeps sessions for 30 days, tokens for 7, and every audit event.
func TestPurgeCutoffs(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	assert.Equal(t, store.PurgeOptions{SessionsBefore: now.AddDate(0, 0, -30), TokensBefore: now.AddDate(0, 0, -7)},
		PurgeConfig{Interval: time.Hour}.cutoffs(now))
	assert.Equal(t, store.PurgeOptions{SessionsBefore: now.Add(-time.Hour), TokensBefore: now.Add(-time.Minute), AuditEventsBefore: now.Add(-time.Second)},
		PurgeConfig{Interval: time.Hour, KeepSessions: time.Hour, KeepTokens: time.Minute, KeepAuditEvents: time.Second}.cutoffs(now))

	synctest.Test(t, func(t *testing.T) {
		p := &fakePurger{}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Hour)
		defer cancel()
		_, rec := telemetrytest.New()
		runPurges(ctx, p, PurgeConfig{Interval: time.Hour, KeepSessions: time.Hour}, rec.Logger)
		require.GreaterOrEqual(t, len(p.at), 2)
		for i := range p.at {
			assert.Equal(t, p.at[i].Add(-time.Hour), p.opts[i].SessionsBefore)
		}
	})
}

// Validate names the field that can't work, and accepts the zero value.
func TestPurgeConfigValidate(t *testing.T) {
	assert.NoError(t, PurgeConfig{}.Validate())
	assert.NoError(t, PurgeConfig{Interval: time.Hour}.Validate())
	assert.NoError(t, PurgeConfig{Interval: time.Hour, KeepSessions: 1, KeepTokens: 1, KeepAuditEvents: 1}.Validate())

	assert.ErrorContains(t, PurgeConfig{Interval: -time.Hour}.Validate(), "PurgeConfig.Interval is negative: -1h0m0s")
	assert.ErrorContains(t, PurgeConfig{Interval: 1, KeepSessions: -1}.Validate(), "PurgeConfig.KeepSessions is negative")
	assert.ErrorContains(t, PurgeConfig{Interval: 1, KeepTokens: -1}.Validate(), "PurgeConfig.KeepTokens is negative")
	assert.ErrorContains(t, PurgeConfig{Interval: 1, KeepAuditEvents: -1}.Validate(), "PurgeConfig.KeepAuditEvents is negative")
	for _, c := range []PurgeConfig{{KeepSessions: 1}, {KeepTokens: 1}, {KeepAuditEvents: 1}} {
		assert.ErrorContains(t, c.Validate(), "no Interval")
	}
}
