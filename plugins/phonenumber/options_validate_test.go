package phonenumber_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/plugins/phonenumber"
)

// TestOptionsValidate checks the options phonenumber.Options.Validate
// accepts and the configuration error it returns for each wrong one.
func TestOptionsValidate(t *testing.T) {
	for name, opts := range map[string]phonenumber.Options{
		"zero options":          {},
		"shortest code":         {CodeLength: 4},
		"longest code":          {CodeLength: 12},
		"one attempt":           {MaxAttempts: 1},
		"a TTL is given":        {CodeTTL: time.Minute},
		"a send limit is given": {SendLimit: core.Limit{Max: 3, Window: time.Hour}},
	} {
		assert.NoError(t, opts.Validate(), name)
	}

	for name, opts := range map[string]phonenumber.Options{
		"code too short":    {CodeLength: 3},
		"code too long":     {CodeLength: 13},
		"negative TTL":      {CodeTTL: -time.Second},
		"negative attempts": {MaxAttempts: -1},
	} {
		err := opts.Validate()
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%s: %v", name, err)
		assert.ErrorContains(t, err, "code options are invalid", name)
	}

	for name, tc := range map[string]struct {
		limit core.Limit
		want  string
	}{
		"send limit without a window": {core.Limit{Max: 3}, "Options.SendLimit has Max 3 and Window 0s: set both above zero, or neither for the default"},
		"send limit without a max":    {core.Limit{Window: time.Hour}, "Options.SendLimit has Max 0 and Window 1h0m0s"},
	} {
		err := phonenumber.Options{SendLimit: tc.limit}.Validate()
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%s: %v", name, err)
		assert.ErrorContains(t, err, tc.want, name)
	}
}
