package magiclink_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/plugins/magiclink"
)

// TestOptionsValidate checks the options magiclink.Options.Validate accepts
// and the configuration error it returns for each wrong one.
func TestOptionsValidate(t *testing.T) {
	valid := magiclink.Options{LinkURL: "https://app.example.com/magic"}
	assert.NoError(t, valid.Validate(), "zero options with a link URL")
	given := valid
	given.RequestLimit = core.Limit{Max: 3, Window: time.Hour}
	assert.NoError(t, given.Validate(), "a request limit is given")
	assert.NoError(t, magiclink.Options{LinkURL: "http://localhost:3000/magic"}.Validate(), "plain http on localhost")
	assert.NoError(t, magiclink.Options{LinkURL: "http://192.168.1.20:3000/magic", AllowInsecureURL: true}.Validate(), "plain http, allowed")

	cases := map[string]struct {
		edit func(*magiclink.Options)
		want string
	}{
		"negative TTL":        {func(o *magiclink.Options) { o.TTL = -time.Second }, "Options.TTL is negative: -1s"},
		"no link URL":         {func(o *magiclink.Options) { o.LinkURL = "" }, `Options.LinkURL "" is not an absolute http or https URL`},
		"relative link URL":   {func(o *magiclink.Options) { o.LinkURL = "/magic" }, `Options.LinkURL "/magic" is not`},
		"other scheme":        {func(o *magiclink.Options) { o.LinkURL = "ftp://app.example.com/magic" }, `"ftp://app.example.com/magic" is not`},
		"no host":             {func(o *magiclink.Options) { o.LinkURL = "https:///magic" }, `"https:///magic" is not`},
		"unparsable link URL": {func(o *magiclink.Options) { o.LinkURL = "https://app.example.com/%zz" }, `is not an absolute`},
		"plain http": {func(o *magiclink.Options) { o.LinkURL = "http://app.example.com/magic" },
			`Options.LinkURL "http://app.example.com/magic" is plain http`},
		"relative link URL with plain http allowed": {func(o *magiclink.Options) { o.LinkURL, o.AllowInsecureURL = "/magic", true },
			`Options.LinkURL "/magic" is not`},
		"limit without a window": {func(o *magiclink.Options) { o.RequestLimit = core.Limit{Max: 3} }, "Options.RequestLimit has Max 3 and Window 0s: set both above zero, or neither for the default"},
		"limit without a max":    {func(o *magiclink.Options) { o.RequestLimit = core.Limit{Window: time.Hour} }, "Options.RequestLimit has Max 0 and Window 1h0m0s"},
		"negative limit max":     {func(o *magiclink.Options) { o.RequestLimit = core.Limit{Max: -1, Window: time.Hour} }, "Options.RequestLimit has Max -1 and Window 1h0m0s"},
		"negative limit window":  {func(o *magiclink.Options) { o.RequestLimit = core.Limit{Max: 3, Window: -time.Hour} }, "Options.RequestLimit has Max 3 and Window -1h0m0s"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			opts := valid
			tc.edit(&opts)
			err := opts.Validate()
			assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}
