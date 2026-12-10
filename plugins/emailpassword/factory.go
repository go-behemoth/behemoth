package emailpassword

import "github.com/go-behemoth/behemoth/core"

// Factory returns the factory that builds the plugin from its section of a
// configuration file. Its Build decodes the section into Options, passes
// the result to each adjust function in order, checks it with
// [Options.Validate], and returns the plugin that [New] makes from it.
// A custom build sets ValidatePassword and ValidateEmail, which a file
// can't set, through adjust. Options set through adjust override the file's.
func Factory(adjust ...func(*Options)) core.PluginFactory {
	return core.PluginFactory{
		Name: PluginName,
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
			return New(opts), nil
		},
	}
}
