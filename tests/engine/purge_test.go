package engine_test

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests of BootConfig.Purge: what the purges of an instance remove, and how
// they start and stop. engine/purge_test.go checks their timing.

// purgeOften is an interval short enough for a test to wait for a purge.
const purgeOften = 20 * time.Millisecond

// addSession stores a session that expired age ago, and returns its id.
func addSession(t *testing.T, st *store.Store, name string, age time.Duration) string {
	t.Helper()
	u := &models.User{Email: name + "@example.com"}
	require.NoError(t, st.CreateUser(context.Background(), u))
	now := st.Now()
	s := &models.Session{UserID: u.ID, LookupHash: name, TokenHash: "h", KeyVersion: 1, State: models.SessionActive,
		ExpiresAt: now.Add(-age), LastActiveAt: now, FreshAt: now}
	require.NoError(t, st.CreateSession(context.Background(), s))
	return s.ID
}

func sessionGone(st *store.Store, id string) bool {
	_, err := st.FindSessionByID(context.Background(), id)
	return errs.IsNotFound(err)
}

// heldDeletes is a Database whose DeleteMany, the statement of a purge, waits
// until its context ends, and then until the test releases it when hold is
// set. started is closed when the first one begins.
type heldDeletes struct {
	behemoth.Database
	hold    *hold
	once    sync.Once
	started chan struct{}
}

func (d *heldDeletes) DeleteMany(ctx context.Context, _ behemoth.Model, _ clause.Expression) error {
	d.once.Do(func() { close(d.started) })
	select {
	case <-ctx.Done():
	case <-time.After(waitLimit): // only a failing test gets here
	}
	if d.hold != nil {
		<-d.hold.released
	}
	return ctx.Err()
}

// The purges of an instance remove the rows past their retention and keep
// the rest. Audit events stay unless KeepAuditEvents is set.
func TestInstancePurgesOldRows(t *testing.T) {
	const day = 24 * time.Hour
	audit := func(t *testing.T, st *store.Store, id string, age time.Duration) {
		require.NoError(t, st.RecordAuditEvent(context.Background(), telemetry.AuditEvent{Type: "test.purge", Outcome: telemetry.OutcomeSuccess,
			ActorType: telemetry.ActorSystem, RequestID: id, Timestamp: st.Now().Add(-age)}))
	}
	audited := func(t *testing.T, st *store.Store, id string) bool {
		page, err := st.QueryAuditEvents(context.Background(), telemetry.AuditFilter{RequestID: id})
		require.NoError(t, err)
		return len(page.Events) == 1
	}

	t.Run("with the defaults", func(t *testing.T) {
		inst := bootForReady(t, nil, nil, engine.BootConfig{Purge: engine.PurgeConfig{Interval: purgeOften}})
		st := inst.Auth.Store
		audit(t, st, "old", 1000*day)
		recent := addSession(t, st, "recent", 29*day)
		live := addSession(t, st, "live", -time.Hour)
		old := addSession(t, st, "old", 31*day) // last: once it is gone, a purge has seen the others

		require.Eventually(t, func() bool { return sessionGone(st, old) }, waitLimit, purgeOften)
		assert.False(t, sessionGone(st, recent))
		assert.False(t, sessionGone(st, live))
		assert.True(t, audited(t, st, "old"), "an audit event is kept unless its retention is set")
	})

	t.Run("with every retention set", func(t *testing.T) {
		inst := bootForReady(t, nil, nil, engine.BootConfig{Purge: engine.PurgeConfig{
			Interval: purgeOften, KeepSessions: time.Hour, KeepTokens: time.Hour, KeepAuditEvents: time.Hour}})
		st := inst.Auth.Store
		token := func(name string, age time.Duration) string {
			tok := &models.Token{Kind: "test", Subject: name, LookupHash: name, TokenHash: "h", KeyVersion: 1, ExpiresAt: st.Now().Add(-age)}
			require.NoError(t, st.CreateToken(context.Background(), tok))
			return tok.ID
		}
		tokenGone := func(id string) bool {
			_, err := st.FindTokenByID(context.Background(), id)
			return errs.IsNotFound(err)
		}
		recentSession, recentToken := addSession(t, st, "recent", time.Minute), token("recent", time.Minute)
		audit(t, st, "recent", time.Minute)
		oldSession, oldToken := addSession(t, st, "old", 2*time.Hour), token("old", 2*time.Hour)
		audit(t, st, "old", 2*time.Hour)

		require.Eventually(t, func() bool {
			return sessionGone(st, oldSession) && tokenGone(oldToken) && !audited(t, st, "old")
		}, waitLimit, purgeOften)
		assert.False(t, sessionGone(st, recentSession))
		assert.False(t, tokenGone(recentToken))
		assert.True(t, audited(t, st, "recent"))
	})
}

// Without an interval, an instance purges nothing, and its Close has no purge
// to wait for.
func TestNoPurgesWithoutAnInterval(t *testing.T) {
	var db *heldDeletes
	inst := bootForReady(t, nil, func(inner behemoth.Database) behemoth.Database {
		db = &heldDeletes{Database: inner, started: make(chan struct{})}
		return db
	}, engine.BootConfig{})
	time.Sleep(5 * purgeOften)
	assert.False(t, isClosed(db.started))
	assert.NoError(t, inst.Close(withinLimit(t)))
}

// Close interrupts a purge that is running, waits for it, and logs no
// failure for it. A Close whose deadline passes first names the purge, and
// a later one waits for it.
func TestCloseStopsThePurges(t *testing.T) {
	expired, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	bootHeld := func(t *testing.T, h *hold) (readyInstance, *heldDeletes, *telemetrytest.Recorder) {
		tel, rec := telemetrytest.New()
		var db *heldDeletes
		inst := bootForReady(t, nil, func(inner behemoth.Database) behemoth.Database {
			db = &heldDeletes{Database: inner, hold: h, started: make(chan struct{})}
			return db
		}, engine.BootConfig{Telemetry: tel, Purge: engine.PurgeConfig{Interval: purgeOften}})
		waitClosed(t, db.started, "no purge ran")
		return inst, db, rec
	}

	t.Run("a purge that stops with its context", func(t *testing.T) {
		inst, _, rec := bootHeld(t, nil)
		start := time.Now()
		require.NoError(t, inst.Close(withinLimit(t)))
		assert.Less(t, time.Since(start), waitLimit/2, "Close interrupted the purge")
		for _, line := range rec.Logger.At(slog.LevelWarn) {
			assert.NotContains(t, line.Message, "purge of old rows failed")
		}
		named := partsNamed(func() error { return inst.Close(expired) })
		assert.Empty(t, named, "the purges have stopped, so a later Close names nothing")
	})

	t.Run("a purge that takes longer", func(t *testing.T) {
		h := newHold()
		inst, _, _ := bootHeld(t, h)
		t.Cleanup(h.release)
		err := inst.Close(expired)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.ErrorContains(t, err, "purge: ")
		assert.NotContains(t, err.Error(), "queue")
		h.release()
		assert.NoError(t, inst.Close(withinLimit(t)), "a second Close waits for the purge to stop")
	})
}

// The purges go on when Boot's context is cancelled, until Close.
func TestPurgesOutliveBootsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	inst, err := boot(t, ctx, engine.BootConfig{Purge: engine.PurgeConfig{Interval: purgeOften}})
	cancel()
	require.NoError(t, err)
	st := inst.Auth.Store
	old := addSession(t, st, "old", 1000*time.Hour)
	require.Eventually(t, func() bool { return sessionGone(st, old) }, waitLimit, purgeOften)

	require.NoError(t, inst.Close(withinLimit(t)))
	after := addSession(t, st, "after", 1000*time.Hour)
	time.Sleep(5 * purgeOften)
	assert.False(t, sessionGone(st, after), "nothing is purged after Close")
}

// Boot refuses a wrong value with a configuration error, and says in its
// summary how often it purges.
func TestBootChecksAndReportsThePurges(t *testing.T) {
	_, err := boot(t, t.Context(), engine.BootConfig{Purge: engine.PurgeConfig{KeepTokens: time.Hour}})
	require.Error(t, err)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
	assert.ErrorContains(t, err, "PurgeConfig sets how long rows are kept and no Interval")

	for interval, want := range map[time.Duration]string{0: "0s", time.Hour: "1h0m0s"} {
		tel, rec := telemetrytest.New()
		_, err := boot(t, t.Context(), engine.BootConfig{Telemetry: tel, Purge: engine.PurgeConfig{Interval: interval}})
		require.NoError(t, err)
		infos := rec.Logger.At(slog.LevelInfo)
		i := slices.IndexFunc(infos, func(e telemetrytest.LogEntry) bool { return e.Message == "behemoth booted" })
		require.GreaterOrEqual(t, i, 0)
		assert.Equal(t, want, infos[i].Fields["purge_interval"])
	}
}

// A Boot that fails leaves no purges running: it would have started them
// last.
func TestFailedBootStartsNoPurges(t *testing.T) {
	plugin := &storeKeeper{}
	_, err := boot(t, t.Context(), engine.BootConfig{
		Purge:                      engine.PurgeConfig{Interval: purgeOften},
		AllowMissingSecretVersions: []int{-1}, // checked after every plugin has started
	}, plugin)
	require.Error(t, err)
	old := addSession(t, plugin.store, "old", 1000*time.Hour)
	time.Sleep(5 * purgeOften)
	assert.False(t, sessionGone(plugin.store, old))
}

// With CheckOnly, Boot checks the purge settings and starts no purges.
func TestCheckOnlyStartsNoPurges(t *testing.T) {
	_, err := boot(t, t.Context(), engine.BootConfig{CheckOnly: true, Purge: engine.PurgeConfig{KeepTokens: time.Hour}})
	require.ErrorContains(t, err, "PurgeConfig sets how long rows are kept and no Interval")

	plugin := &storeKeeper{}
	_, err = boot(t, t.Context(), engine.BootConfig{CheckOnly: true, Purge: engine.PurgeConfig{Interval: purgeOften}}, plugin)
	require.NoError(t, err)
	old := addSession(t, plugin.store, "old", 1000*time.Hour)
	time.Sleep(5 * purgeOften)
	assert.False(t, sessionGone(plugin.store, old))
}

// storeKeeper keeps the store it was started with, for a test whose Boot
// fails.
type storeKeeper struct{ store *store.Store }

func (*storeKeeper) Meta() core.PluginMeta                 { return core.PluginMeta{Name: "store-keeper"} }
func (*storeKeeper) Version() string                       { return "1.0.0" }
func (*storeKeeper) Declare(*core.PluginInitContext) error { return nil }
func (*storeKeeper) Register(core.HookRegistry) error      { return nil }
func (p *storeKeeper) Init(ac *core.AuthContext) error     { p.store = ac.Store; return nil }

// A section of a configuration file fills PurgeConfig. Its keys are a
// contract: renaming one breaks every file that sets it.
func TestPurgeConfigFromAFile(t *testing.T) {
	var got engine.PurgeConfig
	require.NoError(t, config.Decode(map[string]any{
		"interval": "1h", "keep_sessions": "720h", "keep_tokens": "168h", "keep_audit_events": "8760h",
	}, &got))
	assert.Equal(t, engine.PurgeConfig{Interval: time.Hour, KeepSessions: 720 * time.Hour, KeepTokens: 168 * time.Hour, KeepAuditEvents: 8760 * time.Hour}, got)
}
