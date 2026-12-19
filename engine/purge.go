package engine

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry"
)

const (
	// DefaultKeepSessions is how long a session's row stays after the
	// session has expired when PurgeConfig.KeepSessions is zero.
	DefaultKeepSessions = 30 * 24 * time.Hour
	// DefaultKeepTokens is how long a token's row stays after the token has
	// ended when PurgeConfig.KeepTokens is zero.
	DefaultKeepTokens = 7 * 24 * time.Hour
)

// PurgeConfig makes an instance delete old rows by itself: it runs
// Store.Purge every Interval, from Boot until Instance.Close. The zero value
// runs none, and the application then calls Store.Purge from a schedule of
// its own.
//
// Every replica runs its own purges, which is safe. A configuration file can
// hold it as a section, where a duration is written in hours at most:
//
//	interval: 1h
//	keep_sessions: 720h
//	keep_audit_events: 8760h
type PurgeConfig struct {
	// Interval is the time between two purges. Zero runs none. The first one
	// comes at a random point in the second half of the first interval, so
	// that replicas started together rarely purge at the same moment. A
	// process that runs for less than half an interval never purges.
	Interval time.Duration `config:"interval"`

	// KeepSessions is how long a session's row stays after the session has
	// expired, whether or not it was revoked. Until the row is gone, its
	// token is refused as expired or revoked, and after that as unknown.
	// Zero means DefaultKeepSessions, 30 days.
	KeepSessions time.Duration `config:"keep_sessions"`

	// KeepTokens is how long a token's row stays after the token has
	// expired. For a token with no expiry, it counts from its use or its
	// revocation. Zero means DefaultKeepTokens, 7 days.
	KeepTokens time.Duration `config:"keep_tokens"`

	// KeepAuditEvents is how long an event stays in the audit_log table after
	// it was recorded. Zero keeps every event: a deleted one can't be
	// recovered, so deleting them has to be asked for.
	KeepAuditEvents time.Duration `config:"keep_audit_events"`
}

// Validate reports the first value in c that can't work: a negative duration,
// or a retention without an Interval, which would delete nothing. Boot calls
// it.
func (c PurgeConfig) Validate() error {
	for _, d := range []struct {
		field string
		value time.Duration
	}{
		{"Interval", c.Interval},
		{"KeepSessions", c.KeepSessions},
		{"KeepTokens", c.KeepTokens},
		{"KeepAuditEvents", c.KeepAuditEvents},
	} {
		if d.value < 0 {
			return fmt.Errorf("PurgeConfig.%s is negative: %s", d.field, d.value)
		}
	}
	if c.Interval == 0 && c != (PurgeConfig{}) {
		return errors.New("PurgeConfig sets how long rows are kept and no Interval, so nothing would be purged; set Interval, or leave the retentions out")
	}
	return nil
}

// cutoffs returns what a purge at now removes, with the defaults applied.
func (c PurgeConfig) cutoffs(now time.Time) store.PurgeOptions {
	if c.KeepSessions == 0 {
		c.KeepSessions = DefaultKeepSessions
	}
	if c.KeepTokens == 0 {
		c.KeepTokens = DefaultKeepTokens
	}
	opts := store.PurgeOptions{SessionsBefore: now.Add(-c.KeepSessions), TokensBefore: now.Add(-c.KeepTokens)}
	if c.KeepAuditEvents > 0 {
		opts.AuditEventsBefore = now.Add(-c.KeepAuditEvents)
	}
	return opts
}

// purger is the part of store.Store that runPurges needs.
type purger interface {
	Now() time.Time
	Purge(ctx context.Context, opts store.PurgeOptions) error
}

// runPurges purges st every c.Interval until ctx is done. c.Interval must be
// positive. A purge that fails is logged at Warn, and the next one tries
// again. Two purges never overlap: a tick that comes during one waits for it.
//
// The end of ctx interrupts a purge that is running, and that logs nothing.
// The purge is safe to interrupt, since the next one, in this process or in
// another, deletes the same rows.
func runPurges(ctx context.Context, st purger, c PurgeConfig, log telemetry.Logger) {
	first := time.NewTimer(firstPurgeAfter(c.Interval))
	defer first.Stop()
	select {
	case <-ctx.Done():
		return
	case <-first.C:
	}

	ticker := time.NewTicker(c.Interval)
	defer ticker.Stop()
	for {
		err := st.Purge(ctx, c.cutoffs(st.Now()))
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Warn(ctx, "purge of old rows failed; trying again at the next interval",
				telemetry.ErrorFields(err, behemoth.M{"interval": c.Interval.String()}))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// firstPurgeAfter returns a random time in the second half of interval.
func firstPurgeAfter(interval time.Duration) time.Duration {
	return interval - rand.N(interval-interval/2)
}
