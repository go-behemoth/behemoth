package service

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/errs"
)

// overridePrefix starts the name of each environment variable that sets a key
// of the configuration file. The key's path follows in uppercase, with two
// underscores between its parts:
//
//	BEHEMOTH_CONFIG__DATABASE__ADAPTER=mysql
//
// sets the key adapter in the section database. Kubernetes sets variables
// such as BEHEMOTH_PORT in every pod beside a Service named behemoth, so a
// shorter prefix would match variables that nobody meant as settings.
const overridePrefix = "BEHEMOTH_CONFIG__"

// applyOverrides sets the keys that the environment (environ, in the form of
// os.Environ) overrides in the file's top map (file). It returns the name of
// the variable that set each key, by the key's path, such as
// "database.adapter".
//
// A value is read as YAML, so it can be a list or a map, and it replaces the
// file's value whole. An empty value is what an empty key is in the file: it
// leaves an option at its default, and turns a plugin on without options.
// When one variable sets a section and another a key in it, the key's
// variable wins. A variable for an option of a plugin needs the plugin's
// section, from the file or from another variable.
//
// A variable that can't be applied is skipped, and its problem is in the
// returned list. applyOverrides doesn't know the file's keys: config.Decode
// reports a path that names none.
func applyOverrides(file map[string]any, environ []string) (vars map[string]string, problems []error) {
	values := map[string]string{} // by the variable's name
	for _, entry := range environ {
		if name, value, _ := strings.Cut(entry, "="); strings.HasPrefix(name, overridePrefix) {
			values[name] = value
		}
	}
	vars = map[string]string{}
	// In sorted order, a section comes before the keys in it.
	for _, name := range slices.Sorted(maps.Keys(values)) {
		path, err := overridePath(name)
		if err == nil {
			err = override(file, path, values[name])
		}
		if err != nil {
			problems = append(problems, errs.NewConfigurationError(name, err.Error(), err))
			continue
		}
		vars[strings.Join(path, ".")] = name
	}
	return vars, problems
}

// overridePath returns the parts of the key's path that the variable called
// name sets.
func overridePath(name string) ([]string, error) {
	key := strings.TrimPrefix(name, overridePrefix)
	if strings.ContainsFunc(key, func(c rune) bool {
		return c != '_' && (c < 'A' || c > 'Z') && (c < '0' || c > '9')
	}) {
		return nil, errors.New("the name of an override holds only uppercase letters, digits, and underscores")
	}
	path := strings.Split(strings.ToLower(key), "__")
	if slices.Contains(path, "") {
		return nil, fmt.Errorf("the name has an empty part: it is %s and the key's path, with two underscores between the parts", overridePrefix)
	}
	if path[0] == "version" {
		return nil, errors.New("a variable can't set version, which says how the file is written")
	}
	return path, nil
}

// override sets the key at path in the file's top map (file) to value, which
// is YAML. It creates the sections above the key that the file lacks. Its
// errors don't show the value, which could be a secret in the wrong place.
func override(file map[string]any, path []string, value string) error {
	v, err := decodeYAML([]byte(value))
	switch {
	case errors.Is(err, errSecondDocument):
		return err
	case err != nil:
		// The library's error can quote the value.
		return errors.New("the value is not valid YAML: put a string that holds YAML's own characters in quotes")
	}
	if err := checkPluginSection(file, path); err != nil {
		return err
	}
	section, last := file, len(path)-1
	for i, key := range path[:last] {
		next, ok := section[key].(map[string]any)
		if !ok {
			if section[key] != nil {
				return fmt.Errorf("%s is not a map of keys, so the variable can't set a key in it", strings.Join(path[:i+1], "."))
			}
			next = map[string]any{}
			section[key] = next
		}
		section = next
	}
	section[path[last]] = v
	return nil
}

// checkPluginSection returns an error when path is the path of a plugin's
// option and the file's top map (file) has no section for the plugin. The
// option would turn the plugin on, so a variable left behind would keep a
// plugin running after its section was removed from the file.
func checkPluginSection(file map[string]any, path []string) error {
	if path[0] != "plugins" || len(path) < 3 {
		return nil
	}
	plugins, ok := file["plugins"].(map[string]any)
	if !ok && file["plugins"] != nil {
		return nil // override reports that plugins isn't a map
	}
	if _, ok := plugins[path[1]]; ok {
		return nil
	}
	return fmt.Errorf("the plugin %q has no section, and an option alone doesn't turn a plugin on: add the section to the file, or set %sPLUGINS__%s too",
		path[1], overridePrefix, strings.ToUpper(path[1]))
}

// source says where the values of a Config came from, for the errors about
// them.
type source struct {
	file string            // the configuration file's path
	vars map[string]string // the variable that set each overridden key, from applyOverrides
}

// problems returns err as configuration errors that start with the place to
// correct: the variable that set the value, or the file. When err joins
// several, as that of config.Decode does, the list has one for each.
func (s source) problems(err error) []error {
	list := []error{err}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		list = joined.Unwrap()
	}
	out := make([]error, len(list))
	for i, p := range list {
		var at *config.Error
		if !errors.As(p, &at) {
			out[i] = errs.NewConfigurationError(s.file, p.Error(), p)
			continue
		}
		place, inside := s.find(at.Path)
		text := p.Error()
		if len(inside) > 0 {
			text += fmt.Sprintf(" (the environment sets a part of it: %s)", strings.Join(inside, ", "))
		}
		out[i] = errs.NewConfigurationError(place, text, p)
	}
	return out
}

// find returns the place that set the value of key, a path in the form of
// config.Error.Path:
//
//   - the variable that set the key, or the closest section or list above it
//   - the file, when no variable did
//
// inside names the variables that set a key below the value. A value put
// together from the file and from variables can be wrong although each part
// is right, such as a secret with both a file and a variable.
func (s source) find(key string) (place string, inside []string) {
	place = s.file
	closest := -1
	for _, path := range slices.Sorted(maps.Keys(s.vars)) {
		switch {
		case (path == key || below(key, path)) && len(path) > closest:
			place, closest = s.vars[path], len(path)
		case below(path, key):
			inside = append(inside, s.vars[path])
		}
	}
	return place, inside
}

// below reports whether the value at path is inside the value at above, both
// in the form of config.Error.Path: after a dot, or in brackets.
func below(path, above string) bool {
	rest, ok := strings.CutPrefix(path, above)
	return ok && rest != "" && (rest[0] == '.' || rest[0] == '[')
}
