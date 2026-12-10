// Package config fills an options struct from one section of a
// configuration file, and lists the keys that such a struct accepts.
//
// A YAML, TOML or JSON library reads a file into maps, lists, strings,
// numbers and booleans. [Decode] takes one section of the result, such as
// the map under a plugin's name, and sets the fields whose keys the section
// has. A field's key is its config struct tag:
//
//	type Options struct {
//		LinkURL string                   `config:"link_url"`
//		TTL     time.Duration            `config:"ttl"`
//		Check   func(email string) error `config:"-"`
//	}
//
// A tag holds one of two things:
//
//   - a key: lowercase letters, digits and underscores, starting with a
//     letter
//   - "-": the field has no key, and only code sets it
//
// Each exported field needs a tag, and an unexported field can't have one.
// [Decode] and [Keys] fail on a struct that breaks these rules.
package config

import (
	"fmt"
	"reflect"
)

// Error is a problem with one value in a section of a configuration file,
// such as a value of the wrong kind, or a key that the struct doesn't have.
// [Decode] returns one Error for each problem it finds.
type Error struct {
	// Path is the value's key, after the keys above it, such as "ttl",
	// "request_limit.window" or "providers[0].client_id". With [Prefix], the
	// prefix comes first, as in "magiclink.ttl". Path is empty when the
	// section itself is wrong, such as a list, and there is no prefix.
	Path string

	// Err says what is wrong with the value.
	Err error
}

// Error returns the path and the problem, such as
// `magiclink.ttl: want a duration such as "15m" or "72h", got 15`, or only
// the problem when the path is empty.
func (e *Error) Error() string {
	if e.Path == "" {
		return e.Err.Error()
	}
	return e.Path + ": " + e.Err.Error()
}

// Unwrap returns Err.
func (e *Error) Unwrap() error { return e.Err }

// Option changes how [Decode] reads a section.
type Option func(*settings)

// settings holds what the options of one call of Decode set.
type settings struct {
	prefix string
	funcs  map[reflect.Type]decodeFunc // from With, by interface type
	errs   []error                     // a With that Decode can't use
}

// decodeFunc returns the value to set in a field of an interface type,
// from the field's value in the file.
type decodeFunc func(value any) (reflect.Value, error)

// Prefix sets the path of the section, which [Decode] writes in front of
// each key in an error. With Prefix("magiclink"), a wrong ttl is reported
// at "magiclink.ttl". Without it, the error names "ttl".
func Prefix(path string) Option {
	return func(s *settings) { s.prefix = path }
}

// With makes [Decode] fill each field of the interface type T with the
// value that fn returns. fn gets the field's value as the library read it
// from the file, such as a string or a map, and never gets nil: a null
// leaves the field as it is. Decode reports an error from fn at the field's
// path.
//
// T must be an interface type, such as crypto.SecretSource, and fn must not
// be nil. Decode fails on any other With. Without a With for its type, a
// field of an interface type with methods still has a key, but setting the
// key fails. When two With options name one type, the later one applies.
func With[T any](fn func(value any) (T, error)) Option {
	t := reflect.TypeFor[T]()
	return func(s *settings) {
		switch {
		case t.Kind() != reflect.Interface:
			s.errs = append(s.errs, fmt.Errorf("config: With needs an interface type, got %s", t))
		case fn == nil:
			s.errs = append(s.errs, fmt.Errorf("config: With got a nil function for %s", t))
		default:
			if s.funcs == nil {
				s.funcs = map[reflect.Type]decodeFunc{}
			}
			s.funcs[t] = func(value any) (reflect.Value, error) {
				v, err := fn(value)
				if err != nil {
					return reflect.Value{}, err
				}
				// The address keeps the type T when v is a nil interface.
				return reflect.ValueOf(&v).Elem(), nil
			}
		}
	}
}
