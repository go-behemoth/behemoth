package username_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/plugins/username"
)

// TestOptionsValidate checks the options username.Options.Validate accepts
// and the configuration error it returns for each wrong one.
func TestOptionsValidate(t *testing.T) {
	for name, opts := range map[string]username.Options{
		"zero options":       {},
		"only a minimum":     {MinLength: 1},
		"the column's limit": {MinLength: 5, MaxLength: username.MaxColumnLength},
		"one length":         {MinLength: 8, MaxLength: 8},
	} {
		assert.NoError(t, opts.Validate(), name)
	}

	for name, opts := range map[string]username.Options{
		"negative minimum":             {MinLength: -1},
		"maximum below the default":    {MaxLength: username.DefaultMinLength - 1},
		"maximum below the minimum":    {MinLength: 10, MaxLength: 9},
		"maximum over the column":      {MaxLength: username.MaxColumnLength + 1},
		"minimum over the default max": {MinLength: username.DefaultMaxLength + 1},
	} {
		err := opts.Validate()
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%s: %v", name, err)
		assert.ErrorContains(t, err, "username length limits are invalid", name)
	}
}
