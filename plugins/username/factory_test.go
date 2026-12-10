package username_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/plugins/username"
)

// input returns the FactoryInput that engine.BuildPlugins gives the plugin
// for section, with an email/password plugin to look up.
func input(section any) core.FactoryInput {
	passwords := emailpassword.New(emailpassword.Options{})
	return core.FactoryInput{
		Decode: func(options any) error {
			return config.Decode(section, options, config.Prefix(username.PluginName))
		},
		Plugin: func(name string) core.Plugin {
			if name == emailpassword.PluginName {
				return passwords
			}
			return nil
		},
	}
}

// TestFactory builds the plugin from sections of a configuration file.
func TestFactory(t *testing.T) {
	factory := username.Factory()
	assert.Equal(t, username.PluginName, factory.Name)
	assert.Equal(t, []string{emailpassword.PluginName}, factory.Needs)

	p, err := factory.Build(input(map[string]any{"min_length": 4, "reserved": []any{"admin"}}))
	require.NoError(t, err)
	assert.IsType(t, &username.Plugin{}, p)
	assert.Equal(t, factory.Name, p.Meta().Name)

	_, err = factory.Build(input(map[string]any{"max_length": "long"}))
	assert.ErrorContains(t, err, `username.max_length: `, "a wrong value fails with its key")

	_, err = factory.Build(input(map[string]any{"min_length": -1}))
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "Validate: %v", err)
	assert.ErrorContains(t, err, `username length limits are invalid`)
}

// TestFactoryAdjust checks that the adjust functions run in order, after
// the section is decoded and before Validate.
func TestFactoryAdjust(t *testing.T) {
	fix := func(o *username.Options) { o.MinLength = 3 }
	spoil := func(o *username.Options) { o.MinLength = -1 }

	_, err := username.Factory(fix).Build(input(map[string]any{"min_length": -1}))
	assert.NoError(t, err, "adjust overrides the file")

	_, err = username.Factory(spoil, nil, fix).Build(input(map[string]any{"min_length": 4, "reserved": []any{"admin"}}))
	assert.NoError(t, err, "the last adjust wins, and a nil one is skipped")

	_, err = username.Factory(fix, spoil).Build(input(map[string]any{"min_length": 4, "reserved": []any{"admin"}}))
	assert.ErrorContains(t, err, `username length limits are invalid: min -1`, "Validate checks what adjust set")
}

// otherPlugin is a plugin of another type under the email/password
// plugin's name.
type otherPlugin struct{ core.Plugin }

// TestFactoryNeedsEmailPassword checks the errors of a Build that doesn't
// get the email/password plugin.
func TestFactoryNeedsEmailPassword(t *testing.T) {
	cases := map[string]struct {
		got  core.Plugin
		want string
	}{
		"no plugin":                   {nil, `FactoryInput.Plugin returned no plugin "emailpassword", which username needs`},
		"a nil *emailpassword.Plugin": {(*emailpassword.Plugin)(nil), `FactoryInput.Plugin returned no plugin "emailpassword"`},
		"another type": {&otherPlugin{},
			`the plugin "emailpassword" is a *username_test.otherPlugin, and username needs an *emailpassword.Plugin`},
	}
	for name, tc := range cases {
		in := input(nil)
		in.Plugin = func(string) core.Plugin { return tc.got }
		_, err := username.Factory().Build(in)
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%s: %v", name, err)
		assert.ErrorContains(t, err, tc.want, name)
	}
}
