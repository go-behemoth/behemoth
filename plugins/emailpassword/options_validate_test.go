package emailpassword_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
)

// TestOptionsValidate checks the options emailpassword.Options.Validate
// accepts and the configuration error it returns for each wrong one.
func TestOptionsValidate(t *testing.T) {
	for name, opts := range map[string]emailpassword.Options{
		"zero options":         {},
		"one length":           {MinPasswordLength: 12, MaxPasswordLength: 12},
		"reset with a link":    {Reset: emailpassword.ResetOptions{LinkURL: "https://app.example.com/reset"}},
		"reset over http":      {Reset: emailpassword.ResetOptions{LinkURL: "http://localhost:3000/reset"}},
		"insecure reset":       {Reset: emailpassword.ResetOptions{LinkURL: "http://192.168.1.20:3000/reset", AllowInsecureURL: true}},
		"reset TTL is given":   {Reset: emailpassword.ResetOptions{LinkURL: "https://app.example.com/reset", TTL: time.Hour}},
		"reset limit is given": {Reset: emailpassword.ResetOptions{LinkURL: "https://app.example.com/reset", RequestLimit: core.Limit{Max: 3, Window: time.Hour}}},
		// Without a LinkURL, reset is off and its other options aren't read.
		"reset off": {Reset: emailpassword.ResetOptions{TTL: -time.Hour, RequestLimit: core.Limit{Max: 3}}},
	} {
		assert.NoError(t, opts.Validate(), name)
	}

	reset := func(link string, ttl time.Duration) emailpassword.ResetOptions {
		return emailpassword.ResetOptions{LinkURL: link, TTL: ttl}
	}
	cases := map[string]struct {
		opts emailpassword.Options
		want string
	}{
		"negative minimum": {emailpassword.Options{MinPasswordLength: -1},
			"password length limits are invalid: min -1, max 128"},
		"maximum below the default minimum": {emailpassword.Options{MaxPasswordLength: 7},
			"password length limits are invalid: min 8, max 7"},
		"minimum over the default maximum": {emailpassword.Options{MinPasswordLength: 129},
			"password length limits are invalid: min 129, max 128"},
		"negative reset TTL": {emailpassword.Options{Reset: reset("https://app.example.com/reset", -time.Second)},
			"Options.Reset.TTL is negative: -1s"},
		"relative reset link": {emailpassword.Options{Reset: reset("/reset", 0)},
			`Options.Reset.LinkURL "/reset" is not an absolute http or https URL`},
		"reset link without a host": {emailpassword.Options{Reset: reset("https:///reset", 0)},
			`Options.Reset.LinkURL "https:///reset" is not`},
		"reset link with another scheme": {emailpassword.Options{Reset: reset("mailto:a@example.com", 0)},
			`Options.Reset.LinkURL "mailto:a@example.com" is not`},
		"reset link with plain http": {emailpassword.Options{Reset: reset("http://app.example.com/reset", 0)},
			`Options.Reset.LinkURL "http://app.example.com/reset" is plain http`},
		"relative reset link with plain http allowed": {emailpassword.Options{Reset: emailpassword.ResetOptions{LinkURL: "/reset", AllowInsecureURL: true}},
			`Options.Reset.LinkURL "/reset" is not`},
		"reset limit without a window": {emailpassword.Options{Reset: emailpassword.ResetOptions{LinkURL: "https://app.example.com/reset", RequestLimit: core.Limit{Max: 3}}},
			"Options.Reset.RequestLimit has Max 3 and Window 0s: set both above zero, or neither for the default"},
		"reset limit without a max": {emailpassword.Options{Reset: emailpassword.ResetOptions{LinkURL: "https://app.example.com/reset", RequestLimit: core.Limit{Window: time.Hour}}},
			"Options.Reset.RequestLimit has Max 0 and Window 1h0m0s"},
	}
	for name, tc := range cases {
		err := tc.opts.Validate()
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%s: %v", name, err)
		assert.ErrorContains(t, err, tc.want, name)
	}
}
