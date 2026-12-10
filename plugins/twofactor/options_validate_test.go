package twofactor_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/plugins/twofactor"
)

// TestOptionsValidate checks the options twofactor.Options.Validate accepts
// and the configuration error it returns for each wrong one.
func TestOptionsValidate(t *testing.T) {
	email := []twofactor.Method{twofactor.MethodEmail}
	for name, opts := range map[string]twofactor.Options{
		"TOTP by default":     {Issuer: "Example"},
		"every method":        {Issuer: "Example", Methods: []twofactor.Method{twofactor.MethodTOTP, twofactor.MethodEmail, twofactor.MethodSMS}},
		"codes, no issuer":    {Methods: email},
		"one recovery code":   {Issuer: "Example", RecoveryCodes: 1},
		"most recovery codes": {Issuer: "Example", RecoveryCodes: 20},
		"one failure":         {Issuer: "Example", MaxFailures: 1},
		"most failures":       {Issuer: "Example", MaxFailures: twofactor.DefaultMaxFailures},
		"limits are given":    {Issuer: "Example", SendLimit: core.Limit{Max: 3, Window: time.Hour}, VerifyLimit: core.Limit{Max: 5, Window: time.Hour}},
		// Without a method that sends codes, the code options aren't read.
		"TOTP ignores the code options": {Issuer: "Example", CodeLength: 2, CodeTTL: -time.Second},
	} {
		assert.NoError(t, opts.Validate(), name)
	}

	cases := map[string]struct {
		opts twofactor.Options
		want string
	}{
		"no issuer": {twofactor.Options{},
			"Options.Issuer is empty; TOTP needs it"},
		"blank issuer": {twofactor.Options{Issuer: "  "},
			"Options.Issuer is empty"},
		"unknown method": {twofactor.Options{Methods: []twofactor.Method{"push"}},
			`Options.Methods names "push", which is not a method`},
		"code too short": {twofactor.Options{Methods: email, CodeLength: 3},
			"code options are invalid: length 3"},
		"code too long": {twofactor.Options{Methods: email, CodeLength: 13},
			"code options are invalid: length 13"},
		"negative code TTL": {twofactor.Options{Methods: []twofactor.Method{twofactor.MethodSMS}, CodeTTL: -time.Second},
			"code options are invalid"},
		"negative attempts": {twofactor.Options{Methods: email, MaxAttempts: -1},
			"code options are invalid"},
		"negative recovery codes": {twofactor.Options{Issuer: "Example", RecoveryCodes: -1},
			"Options.RecoveryCodes is -1: a set has 1 to 20 codes"},
		"too many recovery codes": {twofactor.Options{Issuer: "Example", RecoveryCodes: 21},
			"Options.RecoveryCodes is 21"},
		"negative failures": {twofactor.Options{Issuer: "Example", MaxFailures: -1},
			"Options.MaxFailures is -1"},
		"too many failures": {twofactor.Options{Issuer: "Example", MaxFailures: twofactor.DefaultMaxFailures + 1},
			"Options.MaxFailures is 101"},
		// TOTP alone still has the send rule, so its limit is checked.
		"send limit without a window": {twofactor.Options{Issuer: "Example", SendLimit: core.Limit{Max: 3}},
			"Options.SendLimit has Max 3 and Window 0s: set both above zero, or neither for the default"},
		"send limit without a max": {twofactor.Options{Issuer: "Example", SendLimit: core.Limit{Window: time.Hour}},
			"Options.SendLimit has Max 0 and Window 1h0m0s"},
		"verify limit without a window": {twofactor.Options{Issuer: "Example", VerifyLimit: core.Limit{Max: 5}},
			"Options.VerifyLimit has Max 5 and Window 0s: set both above zero, or neither for the default"},
		"verify limit without a max": {twofactor.Options{Issuer: "Example", VerifyLimit: core.Limit{Window: time.Hour}},
			"Options.VerifyLimit has Max 0 and Window 1h0m0s"},
	}
	for name, tc := range cases {
		err := tc.opts.Validate()
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%s: %v", name, err)
		assert.ErrorContains(t, err, tc.want, name)
	}
}
