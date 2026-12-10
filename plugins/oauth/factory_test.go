package oauth_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/plugins/oauth"
)

const callback = "https://app.example.com/auth/oauth/callback"

// corp is a provider of the file: an OpenID Connect public client, which
// needs no client secret.
var corp = map[string]any{"kind": "oidc", "id": "corp", "client_id": "client", "issuer": "https://login.example.com"}

// input returns the FactoryInput that engine.BuildPlugins gives the plugin
// for section.
func input(section any) core.FactoryInput {
	return core.FactoryInput{
		Decode: func(options any) error {
			return config.Decode(section, options, config.Prefix(oauth.PluginName))
		},
		Plugin: func(string) core.Plugin { return nil },
	}
}

// TestFactory builds the plugin from sections of a configuration file.
func TestFactory(t *testing.T) {
	factory := oauth.Factory()
	assert.Equal(t, oauth.PluginName, factory.Name)
	assert.Empty(t, factory.Needs)

	p, err := factory.Build(input(map[string]any{"callback_url": callback, "providers": []any{corp}}))
	require.NoError(t, err)
	assert.IsType(t, &oauth.Plugin{}, p)
	assert.Equal(t, factory.Name, p.Meta().Name)

	_, err = factory.Build(input(map[string]any{"callback_url": callback, "providers": []any{map[string]any{"kind": "github", "client_id": "client", "client_secret": "s"}}}))
	assert.ErrorContains(t, err, `oauth.providers[0].client_secret: `, "a wrong value fails with its key")

	_, err = factory.Build(input(map[string]any{"callback_url": callback}))
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "Validate: %v", err)
	assert.ErrorContains(t, err, `Options.Providers and Options.CustomProviders are empty`)
}

// TestFactoryAdjust checks that the adjust functions run in order, after
// the section is decoded and before Validate.
func TestFactoryAdjust(t *testing.T) {
	fix := func(o *oauth.Options) { o.StateTTL = time.Minute }
	spoil := func(o *oauth.Options) { o.StateTTL = -time.Second }

	_, err := oauth.Factory(fix).Build(input(map[string]any{"callback_url": callback, "providers": []any{corp}, "state_ttl": "-1s"}))
	assert.NoError(t, err, "adjust overrides the file")

	_, err = oauth.Factory(spoil, nil, fix).Build(input(map[string]any{"callback_url": callback, "providers": []any{corp}}))
	assert.NoError(t, err, "the last adjust wins, and a nil one is skipped")

	_, err = oauth.Factory(fix, spoil).Build(input(map[string]any{"callback_url": callback, "providers": []any{corp}}))
	assert.ErrorContains(t, err, `Options.StateTTL is negative: -1s`, "Validate checks what adjust set")
}

// TestFactoryCustomProviders sets a provider that only code can make
// through adjust.
func TestFactoryCustomProviders(t *testing.T) {
	addAcme := func(o *oauth.Options) { o.CustomProviders = []oauth.Provider{namedProvider("acme")} }
	_, err := oauth.Factory(addAcme).Build(input(map[string]any{"callback_url": callback}))
	assert.NoError(t, err)
}
