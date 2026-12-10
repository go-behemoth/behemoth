package phonenumber_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/plugins/phonenumber"
)

// input returns the FactoryInput that engine.BuildPlugins gives the plugin
// for section, with an email/password plugin to look up.
func input(section any) core.FactoryInput {
	passwords := emailpassword.New(emailpassword.Options{})
	return core.FactoryInput{
		Decode: func(options any) error {
			return config.Decode(section, options, config.Prefix(phonenumber.PluginName))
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
	factory := phonenumber.Factory()
	assert.Equal(t, phonenumber.PluginName, factory.Name)
	assert.Equal(t, []string{emailpassword.PluginName}, factory.Needs)

	p, err := factory.Build(input(map[string]any{"code_length": 6, "code_ttl": "5m"}))
	require.NoError(t, err)
	assert.IsType(t, &phonenumber.Plugin{}, p)
	assert.Equal(t, factory.Name, p.Meta().Name)

	_, err = factory.Build(input(map[string]any{"code_ttl": 15}))
	assert.ErrorContains(t, err, `phonenumber.code_ttl: want a duration`, "a wrong value fails with its key")

	_, err = factory.Build(input(map[string]any{"code_length": 3}))
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "Validate: %v", err)
	assert.ErrorContains(t, err, `code options are invalid: length 3`)
}

// TestFactoryAdjust checks that the adjust functions run in order, after
// the section is decoded and before Validate.
func TestFactoryAdjust(t *testing.T) {
	fix := func(o *phonenumber.Options) { o.CodeLength = 6 }
	spoil := func(o *phonenumber.Options) { o.CodeLength = 3 }

	_, err := phonenumber.Factory(fix).Build(input(map[string]any{"code_length": 3}))
	assert.NoError(t, err, "adjust overrides the file")

	_, err = phonenumber.Factory(spoil, nil, fix).Build(input(map[string]any{"code_length": 6, "code_ttl": "5m"}))
	assert.NoError(t, err, "the last adjust wins, and a nil one is skipped")

	_, err = phonenumber.Factory(fix, spoil).Build(input(map[string]any{"code_length": 6, "code_ttl": "5m"}))
	assert.ErrorContains(t, err, `code options are invalid: length 3`, "Validate checks what adjust set")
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
		"no plugin":                   {nil, `FactoryInput.Plugin returned no plugin "emailpassword", which phonenumber needs`},
		"a nil *emailpassword.Plugin": {(*emailpassword.Plugin)(nil), `FactoryInput.Plugin returned no plugin "emailpassword"`},
		"another type": {&otherPlugin{},
			`the plugin "emailpassword" is a *phonenumber_test.otherPlugin, and phonenumber needs an *emailpassword.Plugin`},
	}
	for name, tc := range cases {
		in := input(nil)
		in.Plugin = func(string) core.Plugin { return tc.got }
		_, err := phonenumber.Factory().Build(in)
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%s: %v", name, err)
		assert.ErrorContains(t, err, tc.want, name)
	}
}
