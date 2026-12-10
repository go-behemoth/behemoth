package emailpassword_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
)

// input returns the FactoryInput that engine.BuildPlugins gives the plugin
// for section.
func input(section any) core.FactoryInput {
	return core.FactoryInput{
		Decode: func(options any) error {
			return config.Decode(section, options, config.Prefix(emailpassword.PluginName))
		},
		Plugin: func(string) core.Plugin { return nil },
	}
}

// TestFactory builds the plugin from sections of a configuration file.
func TestFactory(t *testing.T) {
	factory := emailpassword.Factory()
	assert.Equal(t, emailpassword.PluginName, factory.Name)
	assert.Empty(t, factory.Needs)

	p, err := factory.Build(input(map[string]any{"min_password_length": 10, "reset": map[string]any{"link_url": "https://app.example.com/reset", "ttl": "30m"}}))
	require.NoError(t, err)
	assert.IsType(t, &emailpassword.Plugin{}, p)
	assert.Equal(t, factory.Name, p.Meta().Name)

	_, err = factory.Build(input(map[string]any{"reset": map[string]any{"ttl": 15}}))
	assert.ErrorContains(t, err, `emailpassword.reset.ttl: want a duration`, "a wrong value fails with its key")

	_, err = factory.Build(input(map[string]any{"max_password_length": 7}))
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "Validate: %v", err)
	assert.ErrorContains(t, err, `password length limits are invalid: min 8, max 7`)
}

// TestFactoryAdjust checks that the adjust functions run in order, after
// the section is decoded and before Validate.
func TestFactoryAdjust(t *testing.T) {
	fix := func(o *emailpassword.Options) { o.MinPasswordLength = 10 }
	spoil := func(o *emailpassword.Options) { o.MinPasswordLength = -1 }

	_, err := emailpassword.Factory(fix).Build(input(map[string]any{"min_password_length": -1}))
	assert.NoError(t, err, "adjust overrides the file")

	_, err = emailpassword.Factory(spoil, nil, fix).Build(input(map[string]any{"min_password_length": 10, "reset": map[string]any{"link_url": "https://app.example.com/reset", "ttl": "30m"}}))
	assert.NoError(t, err, "the last adjust wins, and a nil one is skipped")

	_, err = emailpassword.Factory(fix, spoil).Build(input(map[string]any{"min_password_length": 10, "reset": map[string]any{"link_url": "https://app.example.com/reset", "ttl": "30m"}}))
	assert.ErrorContains(t, err, `password length limits are invalid: min -1`, "Validate checks what adjust set")
}
