package secretsource

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
// with exactly one key, file or env. Under file is an absolute path, and
// under env a variable's name of ASCII letters, digits and underscores that
// doesn't start with a digit. Decode refuses anything else, including a
// string, which could be the secret itself written into the file. Its
// errors show no value from the file, and no key other than file and env,
// since a secret in the wrong place could be either.
//
// The checks of the path and the name catch most secrets written under file
// or env, which the error of the first Load would show as the file or the
// variable it names. A secret of letters, digits and underscores that starts
// with a letter passes as a name.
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
		if !rooted(path) {
			return nil, errors.New("want an absolute path under file, got a relative one")
		}
		return File{Path: path}, nil
	}
	name, err := textOf(found["env"], "a variable's name under env")
	if err != nil {
		return nil, err
	}
	if err := checkName(name); err != nil {
		return nil, err
	}
	return Variable{Name: name}, nil
}

// rooted reports whether path, which isn't empty, starts at the root: an
// absolute path, or on Windows a path that starts with a slash or a
// backslash, on the current drive. A relative path would also depend on the
// process's working directory.
func rooted(path string) bool {
	return filepath.IsAbs(path) || os.IsPathSeparator(path[0])
}

// checkName checks that name, which isn't empty, is a portable name of an
// environment variable: ASCII letters, digits and underscores, not starting
// with a digit. Its errors don't show name, which may be a secret.
func checkName(name string) error {
	const want = "want a variable's name under env, got a string "
	if '0' <= name[0] && name[0] <= '9' {
		return errors.New(want + "that starts with a digit")
	}
	for i := range len(name) {
		if c := name[i]; c != '_' && !('a' <= c && c <= 'z') && !('A' <= c && c <= 'Z') && !('0' <= c && c <= '9') {
			return errors.New(want + "with a character other than an ASCII letter, a digit or an underscore")
		}
	}
	return nil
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
