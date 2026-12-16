package engine_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/identity"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/go-behemoth/behemoth/tests/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// resealer is a plugin that owns sealed values. Its Reseal appends
// "<name>:<version>:<dry run>" to calls and returns report and err.
type resealer struct {
	name   string
	after  string // a plugin it depends on, if any
	report store.ResealReport
	err    error
	calls  *[]string
}

func (p *resealer) Meta() core.PluginMeta {
	meta := core.PluginMeta{Name: p.name}
	if p.after != "" {
		meta.Dependencies = []core.PluginDependency{{Name: p.after}}
	}
	return meta
}
func (*resealer) Version() string                       { return "1.0.0" }
func (*resealer) Declare(*core.PluginInitContext) error { return nil }
func (*resealer) Register(core.HookRegistry) error      { return nil }
func (*resealer) Init(*core.AuthContext) error          { return nil }
func (p *resealer) SealPurposes() []string              { return []string{p.name + ".value"} }
func (p *resealer) Reseal(_ context.Context, version int, opts store.ResealOptions) (store.ResealReport, error) {
	*p.calls = append(*p.calls, fmt.Sprintf("%s:%d:%v", p.name, version, opts.DryRun))
	return p.report, p.err
}

// plainPlugin seals nothing, so Reseal passes it by.
type plainPlugin struct{}

func (plainPlugin) Meta() core.PluginMeta                 { return core.PluginMeta{Name: "plain"} }
func (plainPlugin) Version() string                       { return "1.0.0" }
func (plainPlugin) Declare(*core.PluginInitContext) error { return nil }
func (plainPlugin) Register(core.HookRegistry) error      { return nil }
func (plainPlugin) Init(*core.AuthContext) error          { return nil }

// bootResealing boots plugins over SQLite with versions 1 to 3 of the
// master secret, 2 being the current one.
func bootResealing(t *testing.T, plugins ...core.Plugin) (*engine.Instance, *telemetrytest.Recorder, *sql.DB) {
	t.Helper()
	tel, rec := telemetrytest.New()
	inst, db := bootResealingWith(t, tel, plugins...)
	return inst, rec, db
}

// bootResealingWith is bootResealing with the telemetry tel.
func bootResealingWith(t *testing.T, tel *telemetry.Telemetry, plugins ...core.Plugin) (*engine.Instance, *sql.DB) {
	t.Helper()
	prepared, err := engine.Prepare(plugins, engine.PrepareConfig{})
	require.NoError(t, err)
	db := versionsDB(t, prepared)
	inst, err := testutils.Boot(t, t.Context(), prepared, sqliteAdapter.NewSQLiteAdapter(db, prepared.Resolver), engine.BootConfig{
		Crypto:    crypto.Config{Secrets: crypto.StaticSecretSource{Secrets: secrets(1, 2, 3), Current: 2}},
		Telemetry: tel,
	})
	require.NoError(t, err)
	return inst, db
}

// aboutResealing returns the lines at level that are about a reseal.
func aboutResealing(rec *telemetrytest.Recorder, level slog.Level) []telemetrytest.LogEntry {
	var out []telemetrytest.LogEntry
	for _, line := range rec.Logger.At(level) {
		if strings.Contains(line.Message, "reseal") || strings.Contains(line.Message, "didn't open") {
			out = append(out, line)
		}
	}
	return out
}

// Reseal refuses a version under 1, the current version, a version the key
// manager doesn't hold, and a negative batch size, before any owner runs,
// and records nothing.
func TestResealRefusesBeforeItStarts(t *testing.T) {
	var calls []string
	inst, rec, _ := bootResealing(t, &resealer{name: "a", calls: &calls})
	for _, tc := range []struct {
		version int
		opts    store.ResealOptions
		want    string
	}{
		{0, store.ResealOptions{}, "under 1"},
		{2, store.ResealOptions{}, "current version"},
		{4, store.ResealOptions{}, "doesn't hold version 4"},
		{1, store.ResealOptions{BatchSize: -1}, "negative"},
	} {
		report, err := inst.Reseal(t.Context(), tc.version, tc.opts)
		assert.True(t, errs.IsValidationError(err), "version %d: %v", tc.version, err)
		assert.ErrorContains(t, err, tc.want)
		assert.Equal(t, store.ResealReport{}, report)
	}
	assert.Empty(t, calls, "no owner ran")
	assert.Empty(t, rec.Audit.OfType(telemetry.AuditSecretResealed))
	assert.Empty(t, aboutResealing(rec, slog.LevelInfo))
	assert.Empty(t, aboutResealing(rec, slog.LevelError))
}

// Reseal runs the store's reseal, then each sealing plugin's in boot order,
// and returns the sum. A version newer than the current one is moved too,
// as after a rollback. One Info line and one audit event carry the counts,
// the event with the caller in the context as its actor, and a Warn line
// names the values that didn't open.
func TestResealGoesThroughTheOwnersInBootOrder(t *testing.T) {
	var calls []string
	failed := store.ResealFailure{Table: "b_values", Key: "k-1", Column: "secret", Err: errors.New("message authentication failed")}
	a := &resealer{name: "a", calls: &calls, report: store.ResealReport{Resealed: 2, Changed: 1}}
	b := &resealer{name: "b", after: "a", calls: &calls, report: store.ResealReport{Resealed: 3, Failed: []store.ResealFailure{failed}, Left: 1}}
	inst, rec, _ := bootResealing(t, b, plainPlugin{}, a)

	ctx := identity.WithCaller(t.Context(), identity.System("ops-cli"))
	report, err := inst.Reseal(ctx, 3, store.ResealOptions{BatchSize: 10})
	require.NoError(t, err)
	assert.Equal(t, []string{"a:3:false", "b:3:false"}, calls, "a before b, which depends on it")
	assert.Equal(t, store.ResealReport{Resealed: 5, Changed: 1, Failed: []store.ResealFailure{failed}, Left: 1}, report)

	info := aboutResealing(rec, slog.LevelInfo)
	require.Len(t, info, 1)
	for key, want := range map[string]any{"version": 3, "current": 2, "dryRun": false, "resealed": 5, "changed": 1, "failed": 1, "left": 1} {
		assert.EqualValues(t, want, info[0].Fields[key], key)
	}
	warn := aboutResealing(rec, slog.LevelWarn)
	require.Len(t, warn, 1)
	assert.Equal(t, []string{"b_values/k-1/secret"}, warn[0].Fields["values"])

	events := rec.Audit.OfType(telemetry.AuditSecretResealed)
	require.Len(t, events, 1)
	assert.Equal(t, telemetry.OutcomeSuccess, events[0].Outcome)
	assert.Equal(t, telemetry.ActorSystem, events[0].ActorType)
	assert.Equal(t, "ops-cli", events[0].ActorID)
	for key, want := range map[string]any{"version": 3, "current_version": 2, "resealed": 5, "changed": 1, "failed": 1, "left": 1} {
		assert.EqualValues(t, want, events[0].Metadata[key], key)
	}
	assert.NotContains(t, events[0].Metadata, "stopped_at")
}

// An owner's error stops the run: the owners after it don't run, and Reseal
// returns the report so far with an error that names the owner and wraps
// its error. An Error line and an audit event with the outcome failure
// record where it stopped.
func TestResealStopsAtAnOwnersError(t *testing.T) {
	var calls []string
	diskFull := errors.New("disk full")
	a := &resealer{name: "a", calls: &calls, report: store.ResealReport{Resealed: 1}, err: diskFull}
	b := &resealer{name: "b", after: "a", calls: &calls}
	inst, rec, _ := bootResealing(t, a, b)

	report, err := inst.Reseal(t.Context(), 1, store.ResealOptions{})
	assert.ErrorIs(t, err, diskFull)
	assert.ErrorContains(t, err, `plugin "a"`)
	assert.Equal(t, store.ResealReport{Resealed: 1}, report)
	assert.Equal(t, []string{"a:1:false"}, calls, "b doesn't run")

	lines := aboutResealing(rec, slog.LevelError)
	require.Len(t, lines, 1)
	assert.Equal(t, `plugin "a"`, lines[0].Fields["stoppedAt"])
	assert.Empty(t, aboutResealing(rec, slog.LevelInfo))
	events := rec.Audit.OfType(telemetry.AuditSecretResealed)
	require.Len(t, events, 1)
	assert.Equal(t, telemetry.OutcomeFailure, events[0].Outcome)
	assert.Equal(t, `plugin "a"`, events[0].Metadata["stopped_at"])
	assert.Equal(t, "disk full", events[0].Metadata["cause"])
	assert.EqualValues(t, 1, events[0].Metadata["resealed"])
}

// The store runs first: when its reseal fails, no plugin runs, and the
// error names the store.
func TestResealStopsAtTheStoresError(t *testing.T) {
	var calls []string
	inst, _, db := bootResealing(t, &resealer{name: "a", calls: &calls})
	_, err := db.Exec("DROP TABLE accounts")
	require.NoError(t, err)

	_, err = inst.Reseal(t.Context(), 1, store.ResealOptions{})
	require.Error(t, err)
	assert.ErrorContains(t, err, "the store")
	assert.Empty(t, calls)
}

// A dry run passes DryRun to each owner, logs its counts with dryRun set,
// and records no audit event.
func TestResealDryRunRecordsNoEvent(t *testing.T) {
	var calls []string
	inst, rec, _ := bootResealing(t, &resealer{name: "a", calls: &calls, report: store.ResealReport{Left: 4}})

	report, err := inst.Reseal(t.Context(), 1, store.ResealOptions{DryRun: true})
	require.NoError(t, err)
	assert.Equal(t, store.ResealReport{Left: 4}, report)
	assert.Equal(t, []string{"a:1:true"}, calls)
	info := aboutResealing(rec, slog.LevelInfo)
	require.Len(t, info, 1)
	assert.Equal(t, true, info[0].Fields["dryRun"])
	assert.EqualValues(t, 4, info[0].Fields["left"])
	assert.Empty(t, rec.Audit.OfType(telemetry.AuditSecretResealed))
}

// The Warn line names the first 100 values that didn't open, and counts
// them all.
func TestResealNamesAtMost100FailedValues(t *testing.T) {
	var calls []string
	failures := make([]store.ResealFailure, 150)
	for i := range failures {
		failures[i] = store.ResealFailure{Table: "a_values", Key: fmt.Sprint(i), Column: "secret"}
	}
	inst, rec, _ := bootResealing(t, &resealer{name: "a", calls: &calls, report: store.ResealReport{Failed: failures, Left: 150}})

	report, err := inst.Reseal(t.Context(), 1, store.ResealOptions{})
	require.NoError(t, err)
	assert.Len(t, report.Failed, 150, "the report keeps them all")
	warn := aboutResealing(rec, slog.LevelWarn)
	require.Len(t, warn, 1)
	named, _ := warn[0].Fields["values"].([]string)
	assert.Len(t, named, 100)
	assert.Equal(t, "a_values/99/secret", named[99])
	assert.EqualValues(t, 150, warn[0].Fields["failed"])
}

// liveContextAudit records an event only while its context is live, as a
// recorder that writes to a database does.
type liveContextAudit struct{ *telemetrytest.AuditRecorder }

func (a liveContextAudit) Record(ctx context.Context, event telemetry.AuditEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return a.AuditRecorder.Record(ctx, event)
}

// A run whose context ended is recorded all the same: the store's reseal
// fails on the ended context, and the event, written with a context of its
// own, has the outcome failure.
func TestResealRecordsARunItsContextCut(t *testing.T) {
	tel, rec := telemetrytest.New()
	tel.Audit = liveContextAudit{rec.Audit}
	inst, _ := bootResealingWith(t, tel)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := inst.Reseal(ctx, 1, store.ResealOptions{})
	assert.ErrorIs(t, err, context.Canceled)
	events := rec.Audit.OfType(telemetry.AuditSecretResealed)
	require.Len(t, events, 1)
	assert.Equal(t, telemetry.OutcomeFailure, events[0].Outcome)
	assert.Equal(t, "the store", events[0].Metadata["stopped_at"])
}
