package core

// PluginFactory builds a plugin from its section of a configuration file.
// engine.BuildPlugins calls Build once for each section the file has, after
// it builds the plugins that Needs names. Each first-party plugin returns
// its factory from a Factory function in its package. An application that
// builds its plugins in code calls the package's New, and needs no factory.
type PluginFactory struct {
	// Name is the key of the plugin's section in the file. It is also the
	// PluginMeta.Name of the plugin that Build returns.
	Name string

	// Needs names the plugins that Build gets through FactoryInput.Plugin,
	// such as "emailpassword" for the username plugin.
	Needs []string

	// Build decodes the plugin's options with in.Decode, checks the ones it
	// can check without the AuthContext, and returns the plugin.
	Build func(in FactoryInput) (Plugin, error)
}

// FactoryInput is what PluginFactory.Build gets from engine.BuildPlugins,
// which sets every field. A new input is added as a field, so a factory
// written in another module keeps compiling.
type FactoryInput struct {
	// Decode fills options, a pointer to the plugin's options struct, from
	// the plugin's section, with the rules of config.Decode. Its errors name
	// the key, such as "magiclink.ttl". A section with no value leaves the
	// options as they are.
	Decode func(options any) error

	// Plugin returns a plugin that Needs names, already built. It returns
	// nil for a name that Needs doesn't list.
	Plugin func(name string) Plugin
}
