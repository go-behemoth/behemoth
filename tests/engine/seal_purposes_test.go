package engine_test

import (
	"context"
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sealingPlugin is a plugin named name that lists purposes as the purposes
// it seals, and has nothing to move.
type sealingPlugin struct {
	name     string
	purposes []string
}

func (p *sealingPlugin) Meta() core.PluginMeta               { return core.PluginMeta{Name: p.name} }
func (*sealingPlugin) Version() string                       { return "1.0.0" }
func (*sealingPlugin) Declare(*core.PluginInitContext) error { return nil }
func (*sealingPlugin) Register(core.HookRegistry) error      { return nil }
func (*sealingPlugin) Init(*core.AuthContext) error          { return nil }
func (p *sealingPlugin) SealPurposes() []string              { return p.purposes }
func (*sealingPlugin) Reseal(context.Context, int, store.ResealOptions) (store.ResealReport, error) {
	return store.ResealReport{}, nil
}

// Boot refuses a purpose that doesn't start with its owner's name and a
// dot, and one that two owners list, the store among them. A plugin that
// lists a purpose twice lists it once.
func TestBootChecksTheSealPurposes(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		plugins []core.Plugin
		want    string // in the error; "" for none
	}{
		"another plugin's name": {
			plugins: []core.Plugin{&sealingPlugin{name: "vault", purposes: []string{"safe.secret"}}},
			want:    `plugin "vault" lists the seal purpose "safe.secret"`,
		},
		"no name after the dot": {
			plugins: []core.Plugin{&sealingPlugin{name: "vault", purposes: []string{"vault."}}},
			want:    `"vault."`,
		},
		"the name without a dot": {
			plugins: []core.Plugin{&sealingPlugin{name: "vault", purposes: []string{"vaultsecret"}}},
			want:    `"vaultsecret"`,
		},
		"the store's purpose": {
			plugins: []core.Plugin{&sealingPlugin{name: "accounts", purposes: []string{"accounts.access_token"}}},
			want:    `the store and plugin "accounts" both list the seal purpose "accounts.access_token"`,
		},
		"two plugins": {
			plugins: []core.Plugin{
				&sealingPlugin{name: "vault", purposes: []string{"vault.box.key"}},
				&sealingPlugin{name: "vault.box", purposes: []string{"vault.box.key"}},
			},
			want: `plugin "vault" and plugin "vault.box" both list the seal purpose "vault.box.key"`,
		},
		"one purpose twice": {
			plugins: []core.Plugin{&sealingPlugin{name: "vault", purposes: []string{"vault.secret", "vault.secret"}}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := boot(t, ctx, engine.BootConfig{}, tc.plugins...)
			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// The store Boot builds seals the purposes the plugins list and its own,
// and refuses any other, so a value that no owner can move is never written.
func TestTheBootedStoreSealsOnlyListedPurposes(t *testing.T) {
	inst, err := boot(t, context.Background(), engine.BootConfig{}, &sealingPlugin{name: "vault", purposes: []string{"vault.secret"}})
	require.NoError(t, err)
	st := inst.Auth.Store

	for _, purpose := range append(store.OwnSealPurposes(), "vault.secret") {
		_, err := st.Seal("value", store.SealBinding{Purpose: purpose, Owner: "o"})
		assert.NoError(t, err, purpose)
	}
	_, err = st.Seal("value", store.SealBinding{Purpose: "app.secret", Owner: "o"})
	require.Error(t, err)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
	assert.True(t, strings.Contains(err.Error(), `"app.secret"`), "%v", err)
}
