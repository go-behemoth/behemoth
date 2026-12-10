package twofactor_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/plugins/twofactor"
)

// input returns the FactoryInput that engine.BuildPlugins gives the plugin
// for section.
func input(section any) core.FactoryInput {
	return core.FactoryInput{
		Decode: func(options any) error {
			return config.Decode(section, options, config.Prefix(twofactor.PluginName))
		},
		Plugin: func(string) core.Plugin { return nil },
	}
}

// TestFactory builds the plugin from sections of a configuration file.
func TestFactory(t *testing.T) {
	factory := twofactor.Factory()
	assert.Equal(t, twofactor.PluginName, factory.Name)
	assert.Empty(t, factory.Needs)

	p, err := factory.Build(input(map[string]any{"issuer": "Example", "methods": []any{"totp", "email"}}))
	require.NoError(t, err)
	assert.IsType(t, &twofactor.Plugin{}, p)
	assert.Equal(t, factory.Name, p.Meta().Name)

	_, err = factory.Build(input(map[string]any{"issuer": "Example", "methods": "totp"}))
	assert.ErrorContains(t, err, `twofactor.methods: `, "a wrong value fails with its key")

	_, err = factory.Build(input(nil))
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "Validate: %v", err)
	assert.ErrorContains(t, err, `Options.Issuer is empty`)
}

// TestFactoryAdjust checks that the adjust functions run in order, after
// the section is decoded and before Validate.
func TestFactoryAdjust(t *testing.T) {
	fix := func(o *twofactor.Options) { o.MaxFailures = 10 }
	spoil := func(o *twofactor.Options) { o.MaxFailures = twofactor.DefaultMaxFailures + 1 }

	_, err := twofactor.Factory(fix).Build(input(map[string]any{"issuer": "Example", "max_failures": 101}))
	assert.NoError(t, err, "adjust overrides the file")

	_, err = twofactor.Factory(spoil, nil, fix).Build(input(map[string]any{"issuer": "Example", "methods": []any{"totp", "email"}}))
	assert.NoError(t, err, "the last adjust wins, and a nil one is skipped")

	_, err = twofactor.Factory(fix, spoil).Build(input(map[string]any{"issuer": "Example", "methods": []any{"totp", "email"}}))
	assert.ErrorContains(t, err, `Options.MaxFailures is 101`, "Validate checks what adjust set")
}
