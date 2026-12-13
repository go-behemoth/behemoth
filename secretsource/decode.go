package secretsource

import (
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/go-behemoth/behemoth/crypto"
)

// Decode returns the source of a secret that a configuration file names,
// such as an OAuth provider's client_secret:
//
//   - {file: <path>} gives a File, which reads the secret from the file.
//   - {env: <variable>} gives a Variable, which reads it from the
//     environment variable.
//
// value is the key's value, as a YAML, TOML or JSON library reads it: a map
// with exactly one key, file or env, whose value is a string that isn't
// empty. Decode refuses anything else, including a string, which could be
// the secret itself written into the file. Its errors show no value from
// the file, and no key other than file and env, since a secret in the
// wrong place could be either.
//
// Pass it to engine.BuildPlugins, or to config.Decode, through config.With:
//
//	plugins, err := engine.BuildPlugins(factories, sections, config.With(secretsource.Decode))
//
// Decode reads nothing. The source reads the file or the variable at each
// Load, so a missing file or an unset variable fails the first Load, which
// the OAuth plugin makes at Init.
func Decode(value any) (crypto.SecretSource, error) {
	const want = "want {file: <path>} or {env: <variable>}"
	m := reflect.ValueOf(value)
	if m.Kind() != reflect.Map {
		return nil, fmt.Errorf("%s, got %s", want, kindOf(value))
	}
	found := make(map[string]any, 2)
	for it := m.MapRange(); it.Next(); {
		// A key of an interface type, as yaml.v2 reads one, gives its
		// dynamic value.
		key, _ := it.Key().Interface().(string)
		if key != "file" && key != "env" {
			// The key stays out of the error: YAML reads {<secret>} as a
			// map whose only key is the secret.
			return nil, fmt.Errorf("%s, got a key other than file and env", want)
		}
		found[key] = it.Value().Interface()
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("%s, got an empty map", want)
	case 2:
		return nil, fmt.Errorf("%s, got both keys", want)
	}

	if value, ok := found["file"]; ok {
		path, err := textOf(value, "a path under file")
		if err != nil {
			return nil, err
		}
		return File{Path: path}, nil
	}
	name, err := textOf(found["env"], "a variable's name under env")
	if err != nil {
		return nil, err
	}
	return Variable{Name: name}, nil
}

// textOf returns value as a string. When value isn't a string, or is
// empty, the error says what it should be, want, without showing it.
func textOf(value any, want string) (string, error) {
	s, ok := value.(string)
	switch {
	case !ok:
		return "", fmt.Errorf("want %s, got %s", want, kindOf(value))
	case s == "":
		return "", fmt.Errorf("want %s, got an empty string", want)
	}
	return s, nil
}

// kindOf names the kind of value, a value from a configuration file,
// without showing it. Under a secret's key, even a number may be the
// secret.
func kindOf(value any) string {
	if value == nil {
		return "null"
	}
	if _, ok := value.(json.Number); ok {
		return "a number"
	}
	switch reflect.ValueOf(value).Kind() {
	case reflect.String:
		return "a string"
	case reflect.Bool:
		return "a boolean"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return "a number"
	case reflect.Slice, reflect.Array:
		return "a list"
	case reflect.Map:
		return "a map"
	}
	return fmt.Sprintf("a value of type %T", value)
}
