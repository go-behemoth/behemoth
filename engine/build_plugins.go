package engine

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/utils"
)

// BuildPlugins builds a plugin for each section of a configuration file's
// plugins, with the factory of the same name, and returns the plugins for
// Prepare. sections holds each section by its plugin's name, as a YAML,
// TOML or JSON library reads it. A section without a value builds its
// plugin with the defaults. opts go to config.Decode for every section,
// such as a config.With for a field of an interface type. BuildPlugins adds
// config.Prefix with the plugin's name after them, so an error names a key
// such as "magiclink.ttl". It needs no database, so a command can check a
// file without one.
//
// A plugin is built after the plugins that its factory's Needs names, and
// the result is in that order, with ties sorted by name. The factory's
// Build gets those plugins through FactoryInput.Plugin.
//
// These mistakes in the factories fail BuildPlugins before it builds
// anything:
//
//   - a factory without a Name or a Build
//   - two factories with one name
//   - Needs that form a cycle
//
// Otherwise BuildPlugins builds every plugin it can, and returns all the
// problems with the file joined with errors.Join:
//
//   - a section that no factory builds. The error lists the plugins that
//     the factories build.
//   - a plugin that needs a plugin the file has no section for, or that no
//     factory builds
//   - an error from a factory's Build. An error joined with errors.Join,
//     such as the one config.Decode returns, gives one problem for each
//     error it holds.
//   - a factory that returns no plugin, or a plugin whose PluginMeta.Name
//     isn't the factory's Name
//
// A plugin that needs a plugin that failed is skipped, and its section is
// checked once the needed plugin builds. Each problem is a configuration
// error.
func BuildPlugins(factories []core.PluginFactory, sections map[string]any, opts ...config.Option) ([]core.Plugin, error) {
	const op = "BuildPlugins"
	byName, order, err := orderFactories(factories)
	if err != nil {
		return nil, err
	}

	var problems []error
	report := func(format string, args ...any) {
		problems = append(problems, errs.NewConfigurationError(op, fmt.Sprintf(format, args...), nil))
	}
	known := strings.Join(slices.Sorted(maps.Keys(byName)), ", ")
	if known == "" {
		known = "none"
	}
	for _, name := range slices.Sorted(maps.Keys(sections)) {
		if _, ok := byName[name]; !ok {
			report("no plugin is named %q; the plugins are: %s", name, known)
		}
	}

	built := make(map[string]core.Plugin, len(sections))
	plugins := make([]core.Plugin, 0, len(sections))
	for _, name := range order {
		section, named := sections[name]
		if !named {
			continue
		}
		factory := byName[name]

		// order puts each factory after the ones it needs, so a needed
		// plugin is built by now, unless it is missing or failed.
		needed := make(map[string]core.Plugin, len(factory.Needs))
		ready := true
		for _, need := range factory.Needs {
			if p := built[need]; p != nil {
				needed[need] = p
				continue
			}
			ready = false
			if _, ok := byName[need]; !ok {
				report("%s needs the plugin %q, and no factory builds it", name, need)
			} else if _, ok := sections[need]; !ok {
				report("%s needs the plugin %q, and the file has no section for it", name, need)
			}
			// Otherwise the needed plugin failed, and its problems are
			// reported already.
		}
		if !ready {
			continue
		}

		decodeOpts := slices.Concat(opts, []config.Option{config.Prefix(name)})
		p, err := factory.Build(core.FactoryInput{
			Decode: func(options any) error { return config.Decode(section, options, decodeOpts...) },
			Plugin: func(name string) core.Plugin { return needed[name] },
		})
		switch {
		case err != nil:
			for _, e := range splitJoined(err) {
				problems = append(problems, errs.NewConfigurationError(op, e.Error(), e))
			}
		case p == nil:
			report("the factory %q returned no plugin", name)
		case p.Meta().Name != name:
			// The file and Needs name a plugin by its factory's Name, and
			// Prepare by PluginMeta.Name, as PluginMeta.Dependencies does.
			// The two must agree.
			report("the factory %q built a plugin whose PluginMeta.Name is %q", name, p.Meta().Name)
		default:
			built[name] = p
			plugins = append(plugins, p)
		}
	}
	if len(problems) > 0 {
		return nil, errors.Join(problems...)
	}
	return plugins, nil
}

// orderFactories checks the factories and returns them by name, with their
// names in the order BuildPlugins builds them: each after the factories its
// Needs names, ties sorted by name. A Needs entry that no factory has adds
// no edge, and BuildPlugins reports it if the file names the plugin that
// needs it.
func orderFactories(factories []core.PluginFactory) (map[string]core.PluginFactory, []string, error) {
	const op = "BuildPlugins"
	byName := make(map[string]core.PluginFactory, len(factories))
	var problems []error
	for i, f := range factories {
		var problem string
		switch _, dup := byName[f.Name]; {
		case f.Name == "":
			problem = fmt.Sprintf("factories[%d] has no Name", i)
		case f.Build == nil:
			problem = fmt.Sprintf("the factory %q has no Build", f.Name)
		case dup:
			problem = fmt.Sprintf("two factories have the name %q", f.Name)
		default:
			byName[f.Name] = f
			continue
		}
		problems = append(problems, errs.NewConfigurationError(op, problem, nil))
	}
	if len(problems) > 0 {
		return nil, nil, errors.Join(problems...)
	}

	// KahnSort takes each node with the nodes that depend on it.
	graph := make(map[string][]string, len(byName))
	for name, f := range byName {
		if _, ok := graph[name]; !ok {
			graph[name] = nil
		}
		for _, need := range f.Needs {
			if _, ok := byName[need]; ok {
				graph[need] = append(graph[need], name)
			}
		}
	}
	order, cycle, ok := utils.KahnSort(graph, func(a, b string) bool { return a < b })
	if !ok {
		return nil, nil, errs.NewConfigurationError(op, fmt.Sprintf(
			"the factories' Needs form a cycle, where each plugin needs the next: %s", strings.Join(cycle, " -> ")), nil)
	}
	return byName, order, nil
}

// splitJoined returns the errors that err joins, as errors.Join does, or
// err alone when it joins none.
func splitJoined(err error) []error {
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return []error{err}
	}
	var list []error
	for _, e := range joined.Unwrap() {
		if e != nil {
			list = append(list, e)
		}
	}
	if len(list) == 0 {
		return []error{err}
	}
	return list
}
