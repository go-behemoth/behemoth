package webhooks_test

import (
	"fmt"
	"strings"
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

	target := webhooks.EventTarget{URL: "https://crm.example.com/behemoth", Secret: secret(1),
		Points: []core.HookPoint{hooks.HookUserCreated, hooks.HookSignInFailed}}
	for _, name := range []string{"crm", "crm-eu_2", "2", strings.Repeat("a", 64)} {
		assert.NoError(t, webhooks.Options{Events: map[string]webhooks.EventTarget{name: target}}.Validate(), name)
	}
	for _, name := range []string{"", "CRM", "crm.eu", "-crm", "crm ", "crm\n", strings.Repeat("a", 65)} {
		err := webhooks.Options{Events: map[string]webhooks.EventTarget{"billing": target, name: target}}.Validate()
		assert.ErrorContains(t, err, fmt.Sprintf("Options.Events has the target %q", name))
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
	}
	for want, broken := range map[string]webhooks.EventTarget{
		`Options.Events["crm"].URL is empty`:                     {Secret: target.Secret},
		`Options.Events["crm"].URL is not an absolute https URL`: {URL: "http://crm.example.com/?key=in-query", Secret: target.Secret},
		`Options.Events["crm"].Secret is nil`:                    {URL: target.URL},
		`Options.Events["crm"].Points is empty`:                  {URL: target.URL, Secret: target.Secret},
		`Options.Events["crm"].Points[1] is empty`:               {URL: target.URL, Secret: target.Secret, Points: []core.HookPoint{"auth.signIn.after", ""}},
		`Options.Events["crm"].Points[2] is "auth.signIn.after", which is in the list already`: {URL: target.URL, Secret: target.Secret,
			Points: []core.HookPoint{"auth.signIn.after", "auth.signIn.failed", "auth.signIn.after"}},
		`Points[0] is "data.user.afterCreate", which fires before the change has committed: use data.user.created`: {
			URL: target.URL, Secret: target.Secret, Points: []core.HookPoint{"data.user.afterCreate"}},
		`Points[0] is "data.user.afterUpdate", which fires before the change has committed: use data.user.updated`: {
			URL: target.URL, Secret: target.Secret, Points: []core.HookPoint{"data.user.afterUpdate"}},
		`Points[0] is "data.user.afterDelete", which fires before the change has committed: use data.user.deleted`: {
			URL: target.URL, Secret: target.Secret, Points: []core.HookPoint{"data.user.afterDelete"}},
	} {
		err := webhooks.Options{Events: map[string]webhooks.EventTarget{"billing": target, "crm": broken}}.Validate()
		assert.ErrorContains(t, err, want)
		assert.NotContains(t, err.Error(), "in-query")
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

	target := map[string]any{"url": "https://crm.example.com/behemoth", "secret": map[string]any{"file": "/run/secrets/crm"},
		"points": []any{"data.user.created", "auth.signIn.failed"}}
	_, err = factory.Build(input(map[string]any{"events": map[string]any{"crm": target}}))
	assert.NoError(t, err)
	_, err = factory.Build(input(map[string]any{"events": map[string]any{"CRM": target}}))
	assert.ErrorContains(t, err, `the target "CRM"`)

	fix := func(o *webhooks.Options) { o.Callouts[0].OnFailure = webhooks.OnFailureRefuse }
	_, err = webhooks.Factory(nil, fix).Build(input(callout(map[string]any{"on_failure": "ignore"})))
	assert.NoError(t, err, "adjust overrides the file, before the check")
}
