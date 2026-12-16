package engine_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hasher is a plugin that keeps hashes made with a version's key. Its
// CountHashed appends "<name>:count:<version>" to calls and returns counts
// and err, and its DropHashed calls onDrop, if set, appends
// "<name>:drop:<version>", and returns dropErr.
type hasher struct {
	name    string
	after   string // a plugin it depends on, if any
	counts  []store.VersionCount
	err     error
	dropErr error
	onDrop  func()
	calls   *[]string
}

func (p *hasher) Meta() core.PluginMeta {
	meta := core.PluginMeta{Name: p.name}
	if p.after != "" {
		meta.Dependencies = []core.PluginDependency{{Name: p.after}}
	}
	return meta
}
func (*hasher) Version() string                       { return "1.0.0" }
func (*hasher) Declare(*core.PluginInitContext) error { return nil }
func (*hasher) Register(core.HookRegistry) error      { return nil }
func (*hasher) Init(*core.AuthContext) error          { return nil }
func (p *hasher) CountHashed(_ context.Context, version int) ([]store.VersionCount, error) {
	*p.calls = append(*p.calls, fmt.Sprintf("%s:count:%d", p.name, version))
	return p.counts, p.err
}
func (p *hasher) DropHashed(_ context.Context, version int) error {
	if p.onDrop != nil {
		p.onDrop()
	}
	*p.calls = append(*p.calls, fmt.Sprintf("%s:drop:%d", p.name, version))
	return p.dropErr
}

// VersionUsage counts each owner in boot order: the store's sealed values
// and rows, then each plugin's sealed values through a dry run of its
// reseal, and its hashes through CountHashed. An owner with nothing gets a
// count of 0, and a plugin that keeps neither kind isn't listed. It changes
// nothing, and logs and records nothing.
func TestVersionUsageCountsEachOwnerInBootOrder(t *testing.T) {
	var calls []string
	codes := store.VersionCount{Table: "h_codes", Column: "code_hash", Count: 5}
	pins := store.VersionCount{Table: "h_pins", Column: "pin_hash", Count: 1}
	a := &resealer{name: "a", calls: &calls, report: store.ResealReport{Left: 4}}
	h := &hasher{name: "h", after: "a", calls: &calls, counts: []store.VersionCount{codes, pins}}
	inst, rec, _ := bootResealing(t, h, plainPlugin{}, a)

	usage, err := inst.VersionUsage(t.Context(), 1)
	require.NoError(t, err)
	assert.Equal(t, []string{"a:1:true", "h:count:1"}, calls, "a before h, which depends on it; a dry run")
	assert.Equal(t, engine.VersionUsage{
		Version: 1, Current: 2, Held: true,
		Sealed: []engine.OwnerCount{{Owner: "", Count: 0}, {Owner: "a", Count: 4}},
		Hashed: []engine.HashedCount{{Owner: "h", VersionCount: codes}, {Owner: "h", VersionCount: pins}},
		Rows: []store.KeyVersionRows{
			{Table: models.SessionTable}, {Table: models.TokenTable}, {Table: models.VerificationCodeTable},
		},
	}, usage)
	assert.Empty(t, rec.Audit.Events())
	assert.Empty(t, aboutResealing(rec, slog.LevelInfo))
}

// VersionUsage counts the current version, and a version the key manager
// doesn't hold, which Held reports. It refuses a version under 1 with a
// readable message, before any owner runs.
func TestVersionUsageTakesAnyVersionFrom1(t *testing.T) {
	var calls []string
	inst, _, _ := bootResealing(t, &resealer{name: "a", calls: &calls})

	for version, held := range map[int]bool{2: true, 3: true, 4: false} {
		usage, err := inst.VersionUsage(t.Context(), version)
		require.NoError(t, err, "version %d", version)
		assert.Equal(t, version, usage.Version)
		assert.Equal(t, 2, usage.Current)
		assert.Equal(t, held, usage.Held, "version %d", version)
	}

	calls = nil
	usage, err := inst.VersionUsage(t.Context(), 0)
	assert.True(t, errs.IsValidationError(err), "%v", err)
	assert.ErrorContains(t, err, "version 0 is under 1")
	assert.Equal(t, engine.VersionUsage{}, usage)
	assert.Empty(t, calls)
}

// An owner's error stops the count: the owners after it don't run, and
// VersionUsage returns no counts and an error that names the owner and
// wraps its error, whether the owner is a hashing or a sealing plugin.
func TestVersionUsageStopsAtAPluginsError(t *testing.T) {
	busy := errors.New("database busy")
	for _, failing := range []string{"hasher", "resealer"} {
		t.Run(failing, func(t *testing.T) {
			var calls []string
			h := &hasher{name: "h", calls: &calls}
			r := &resealer{name: "r", after: "h", calls: &calls}
			last := &resealer{name: "z", after: "r", calls: &calls}
			want := []string{"h:count:1"}
			if failing == "hasher" {
				h.err = busy
			} else {
				r.err = busy
				want = append(want, "r:1:true")
			}
			inst, _, _ := bootResealing(t, h, r, last)

			usage, err := inst.VersionUsage(t.Context(), 1)
			assert.ErrorIs(t, err, busy)
			assert.ErrorContains(t, err, fmt.Sprintf("plugin %q", want[len(want)-1][:1]))
			assert.Equal(t, engine.VersionUsage{}, usage)
			assert.Equal(t, want, calls, "the plugins after it don't run")
		})
	}
}

// The store counts first, its rows and then its sealed values: when either
// count fails, no plugin runs, and the error names the store.
func TestVersionUsageStopsAtTheStoresError(t *testing.T) {
	for _, table := range []string{models.SessionTable, models.AccountTable} {
		t.Run(table, func(t *testing.T) {
			var calls []string
			inst, _, db := bootResealing(t, &resealer{name: "a", calls: &calls})
			_, err := db.Exec("DROP TABLE " + table)
			require.NoError(t, err)

			_, err = inst.VersionUsage(t.Context(), 1)
			require.Error(t, err)
			assert.ErrorContains(t, err, "the store")
			assert.Empty(t, calls)
		})
	}
}
