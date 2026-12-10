package emailverification_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/plugins/emailverification"
)

const link = "https://app.example.com/verify"

// input returns the FactoryInput that engine.BuildPlugins gives the plugin
// for section.
func input(section any) core.FactoryInput {
	return core.FactoryInput{
		Decode: func(options any) error {
			return config.Decode(section, options, config.Prefix(emailverification.PluginName))
		},
		Plugin: func(string) core.Plugin { return nil },
	}
}

// TestFactory builds the plugin from sections of a configuration file.
func TestFactory(t *testing.T) {
	factory := emailverification.Factory()
	assert.Equal(t, emailverification.PluginName, factory.Name)
	assert.Empty(t, factory.Needs)

	p, err := factory.Build(input(map[string]any{"link_url": link, "ttl": "48h"}))
	require.NoError(t, err)
	assert.IsType(t, &emailverification.Plugin{}, p)
	assert.Equal(t, factory.Name, p.Meta().Name)

	_, err = factory.Build(input(map[string]any{"link_url": link, "ttl": 15}))
	assert.ErrorContains(t, err, `emailverification.ttl: want a duration`, "a wrong value fails with its key")

	_, err = factory.Build(input(nil))
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "Validate: %v", err)
	assert.ErrorContains(t, err, `Options.LinkURL "" is not an absolute http or https URL`)
}

// TestFactoryAdjust checks that the adjust functions run in order, after
// the section is decoded and before Validate.
func TestFactoryAdjust(t *testing.T) {
	fix := func(o *emailverification.Options) { o.TTL = time.Hour }
	spoil := func(o *emailverification.Options) { o.TTL = -time.Second }

	_, err := emailverification.Factory(fix).Build(input(map[string]any{"link_url": link, "ttl": "-1s"}))
	assert.NoError(t, err, "adjust overrides the file")

	_, err = emailverification.Factory(spoil, nil, fix).Build(input(map[string]any{"link_url": link, "ttl": "48h"}))
	assert.NoError(t, err, "the last adjust wins, and a nil one is skipped")

	_, err = emailverification.Factory(fix, spoil).Build(input(map[string]any{"link_url": link, "ttl": "48h"}))
	assert.ErrorContains(t, err, `Options.TTL is negative: -1s`, "Validate checks what adjust set")
}
