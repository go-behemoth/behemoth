package phonenumber

import (
	"fmt"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
)

// Factory returns the factory that builds the plugin from its section of a
// configuration file. Its Needs names the email/password plugin, so the
// file needs a section for that plugin too. Its Build decodes the section
// into Options, passes the result to each adjust function in order, checks
// it with [Options.Validate], and returns the plugin that [New] makes from
// it and the email/password plugin. Options set through adjust override the
// file's.
func Factory(adjust ...func(*Options)) core.PluginFactory {
	return core.PluginFactory{
		Name:  PluginName,
		Needs: []string{emailpassword.PluginName},
		Build: func(in core.FactoryInput) (core.Plugin, error) {
			var opts Options
			if err := in.Decode(&opts); err != nil {
				return nil, err
			}
			for _, fn := range adjust {
				if fn != nil {
					fn(&opts)
				}
			}
			if err := opts.Validate(); err != nil {
				return nil, err
			}
			passwords, err := passwordsFrom(in)
			if err != nil {
				return nil, err
			}
			return New(passwords, opts), nil
		},
	}
}

// passwordsFrom returns the email/password plugin that in holds, or a
// configuration error when it holds none or holds another type under that
// plugin's name.
func passwordsFrom(in core.FactoryInput) (*emailpassword.Plugin, error) {
	const op = "phonenumber.Factory"
	got := in.Plugin(emailpassword.PluginName)
	passwords, ok := got.(*emailpassword.Plugin)
	switch {
	case !ok && got != nil:
		return nil, errs.NewConfigurationError(op, fmt.Sprintf(
			"the plugin %q is a %T, and phonenumber needs an *emailpassword.Plugin", emailpassword.PluginName, got), nil)
	case passwords == nil:
		return nil, errs.NewConfigurationError(op, fmt.Sprintf(
			"FactoryInput.Plugin returned no plugin %q, which phonenumber needs", emailpassword.PluginName), nil)
	}
	return passwords, nil
}
