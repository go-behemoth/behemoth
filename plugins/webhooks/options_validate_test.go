package webhooks_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/plugins/webhooks"
	"github.com/go-behemoth/behemoth/secretsource"
)

// valid returns a callout with every required option.
func valid() webhooks.Callout {
	return webhooks.Callout{Point: hooks.HookSignUpBefore, URL: "https://hooks.example.com/sign-up", Secret: secret(1)}
}

func TestOptionsValidate(t *testing.T) {
	assert.NoError(t, webhooks.Options{}.Validate(), "no callouts")
	loopback := valid()
	loopback.URL, loopback.Timeout, loopback.OnFailure = "http://127.0.0.1:8080/x", time.Second, webhooks.OnFailureContinue
	assert.NoError(t, webhooks.Options{Callouts: []webhooks.Callout{valid(), loopback}, RedactKeys: []string{"pin"}}.Validate())

	for name, tc := range map[string]struct {
		change func(*webhooks.Callout)
		want   string
	}{
		"no point":            {func(c *webhooks.Callout) { c.Point = "" }, "Callouts[1].Point is empty"},
		"a transaction point": {func(c *webhooks.Callout) { c.Point = hooks.HookUserBeforeCreate }, "inside a database transaction"},
		"no URL":              {func(c *webhooks.Callout) { c.URL = "" }, "Callouts[1].URL is empty"},
		"plain http":          {func(c *webhooks.Callout) { c.URL = "http://hooks.example.com/?key=in-query" }, "Callouts[1].URL is not an absolute https URL"},
		"credentials":         {func(c *webhooks.Callout) { c.URL = "https://user:in-query@hooks.example.com" }, "Callouts[1].URL is not an absolute https URL"},
		"no secret":           {func(c *webhooks.Callout) { c.Secret = nil }, "Callouts[1].Secret is nil"},
		"a negative timeout":  {func(c *webhooks.Callout) { c.Timeout = -time.Second }, "Callouts[1].Timeout is negative: -1s"},
		"an unknown mode":     {func(c *webhooks.Callout) { c.OnFailure = "ignore" }, `Callouts[1].OnFailure is "ignore"`},
	} {
		t.Run(name, func(t *testing.T) {
			broken := valid()
			tc.change(&broken)
			opts := webhooks.Options{Callouts: []webhooks.Callout{valid(), broken}}
			err := opts.Validate()
			assert.ErrorContains(t, err, tc.want)
			assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
			assert.NotContains(t, err.Error(), "in-query")
			assert.Equal(t, err, webhooks.New(opts).Init(&core.AuthContext{}), "Init checks the options too")
		})
	}
	assert.ErrorContains(t, webhooks.Options{RedactKeys: []string{"pin", " "}}.Validate(), "RedactKeys[1] is empty")
}

// input returns the FactoryInput that engine.BuildPlugins gives the plugin
// for section.
func input(section any) core.FactoryInput {
	return core.FactoryInput{
		Decode: func(options any) error {
			return config.Decode(section, options, config.Prefix(webhooks.PluginName), config.With(secretsource.Decode))
		},
		Plugin: func(string) core.Plugin { return nil },
	}
}

// The factory reads the section that the package shows, and reports a wrong
// value and a wrong option.
func TestFactory(t *testing.T) {
	callout := func(changes map[string]any) map[string]any {
		c := map[string]any{
			"point": "auth.signUp.before", "url": "https://hooks.example.com/sign-up",
			"secret": map[string]any{"file": "/run/secrets/hooks"}, "timeout": "2s", "on_failure": "continue",
		}
		for k, v := range changes {
			c[k] = v
		}
		return map[string]any{"callouts": []any{c}, "redact_keys": []any{"pin"}}
	}
	factory := webhooks.Factory()
	assert.Equal(t, webhooks.PluginName, factory.Name)
	assert.Empty(t, factory.Needs)
	p, err := factory.Build(input(callout(nil)))
	require.NoError(t, err)
	assert.Equal(t, factory.Name, p.Meta().Name)
	assert.NotEmpty(t, p.Version())

	_, err = factory.Build(input(callout(map[string]any{"timeout": 5})))
	assert.ErrorContains(t, err, "webhooks.callouts[0].timeout: want a duration")
	_, err = factory.Build(input(callout(map[string]any{"secret": "whsec_in-file"})))
	assert.ErrorContains(t, err, "webhooks.callouts[0].secret")
	assert.NotContains(t, err.Error(), "in-file")
	_, err = factory.Build(input(callout(map[string]any{"on_failure": "ignore"})))
	assert.ErrorContains(t, err, `OnFailure is "ignore"`)
	_, err = factory.Build(input(map[string]any{"events": map[string]any{}}))
	assert.ErrorContains(t, err, "webhooks.events: unknown key", "events are not built")

	fix := func(o *webhooks.Options) { o.Callouts[0].OnFailure = webhooks.OnFailureRefuse }
	_, err = webhooks.Factory(nil, fix).Build(input(callout(map[string]any{"on_failure": "ignore"})))
	assert.NoError(t, err, "adjust overrides the file, before the check")
}
