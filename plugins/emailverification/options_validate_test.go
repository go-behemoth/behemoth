package emailverification_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/plugins/emailverification"
)

// TestOptionsValidate checks the options emailverification.Options.Validate
// accepts and the configuration error it returns for each wrong one.
func TestOptionsValidate(t *testing.T) {
	const (
		link   = "https://app.example.com/verify"
		change = "https://app.example.com/change"
		revert = "https://app.example.com/revert"
		plain  = "http://app.example.com/page"
	)
	for name, opts := range map[string]emailverification.Options{
		"zero options with a link": {LinkURL: link},
		"email change":             {LinkURL: link, ChangeLinkURL: change, RevertLinkURL: revert},
		"email change TTLs given":  {LinkURL: link, ChangeLinkURL: change, RevertLinkURL: revert, ChangeTTL: time.Hour, RevertTTL: 24 * time.Hour},
		"limits are given": {LinkURL: link, SendLimit: core.Limit{Max: 5, Window: time.Hour},
			ChangeLinkURL: change, RevertLinkURL: revert, ChangeLimit: core.Limit{Max: 3, Window: time.Hour}},
		"plain http on localhost": {LinkURL: "http://localhost/v", ChangeLinkURL: "http://127.0.0.1/c", RevertLinkURL: "http://[::1]/r"},
		"plain http, allowed":     {LinkURL: plain, ChangeLinkURL: plain, RevertLinkURL: plain, AllowInsecureURL: true},
		// Without the change pages, the change flow is off and its TTLs and
		// limit aren't read.
		"email change off": {LinkURL: link, ChangeTTL: -time.Hour, ChangeLimit: core.Limit{Max: 3}},
	} {
		assert.NoError(t, opts.Validate(), name)
	}

	cases := map[string]struct {
		opts emailverification.Options
		want string
	}{
		"negative TTL": {emailverification.Options{LinkURL: link, TTL: -time.Second},
			"Options.TTL is negative: -1s"},
		"no link": {emailverification.Options{},
			`Options.LinkURL "" is not an absolute http or https URL`},
		"relative link": {emailverification.Options{LinkURL: "/verify"},
			`Options.LinkURL "/verify" is not`},
		"plain http link": {emailverification.Options{LinkURL: plain, ChangeLinkURL: change, RevertLinkURL: revert},
			`Options.LinkURL "http://app.example.com/page" is plain http`},
		"plain http change page": {emailverification.Options{LinkURL: link, ChangeLinkURL: plain, RevertLinkURL: revert},
			`Options.ChangeLinkURL "http://app.example.com/page" is plain http`},
		"plain http revert page": {emailverification.Options{LinkURL: link, ChangeLinkURL: change, RevertLinkURL: plain},
			`Options.RevertLinkURL "http://app.example.com/page" is plain http`},
		"only the change page": {emailverification.Options{LinkURL: link, ChangeLinkURL: change},
			"Options.ChangeLinkURL and Options.RevertLinkURL go together"},
		"only the revert page": {emailverification.Options{LinkURL: link, RevertLinkURL: revert},
			"Options.ChangeLinkURL and Options.RevertLinkURL go together"},
		"negative change TTL": {emailverification.Options{LinkURL: link, ChangeLinkURL: change, RevertLinkURL: revert, ChangeTTL: -time.Second},
			"Options.ChangeTTL (-1s) and Options.RevertTTL (72h0m0s) can't be negative"},
		"negative revert TTL": {emailverification.Options{LinkURL: link, ChangeLinkURL: change, RevertLinkURL: revert, RevertTTL: -time.Second},
			"can't be negative"},
		"relative change page": {emailverification.Options{LinkURL: link, ChangeLinkURL: "/change", RevertLinkURL: revert},
			`Options.ChangeLinkURL "/change" is not`},
		"relative revert page": {emailverification.Options{LinkURL: link, ChangeLinkURL: change, RevertLinkURL: "/revert"},
			`Options.RevertLinkURL "/revert" is not`},
		"send limit without a window": {emailverification.Options{LinkURL: link, SendLimit: core.Limit{Max: 5}},
			"Options.SendLimit has Max 5 and Window 0s: set both above zero, or neither for the default"},
		"send limit without a max": {emailverification.Options{LinkURL: link, SendLimit: core.Limit{Window: time.Hour}},
			"Options.SendLimit has Max 0 and Window 1h0m0s"},
		"change limit without a window": {emailverification.Options{LinkURL: link, ChangeLinkURL: change, RevertLinkURL: revert, ChangeLimit: core.Limit{Max: 3}},
			"Options.ChangeLimit has Max 3 and Window 0s: set both above zero, or neither for the default"},
		"change limit without a max": {emailverification.Options{LinkURL: link, ChangeLinkURL: change, RevertLinkURL: revert, ChangeLimit: core.Limit{Window: time.Hour}},
			"Options.ChangeLimit has Max 0 and Window 1h0m0s"},
	}
	for name, tc := range cases {
		err := tc.opts.Validate()
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%s: %v", name, err)
		assert.ErrorContains(t, err, tc.want, name)
	}
}
