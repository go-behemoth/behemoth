package config

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
)

// Keys returns the path of each value that the struct v, or the struct
// that v points to, takes from a configuration file, sorted. A path joins
// the keys from the top of the section with dots, and marks the elements
// of a list with [] and the entries of a map with .*:
//
//   - "ttl": the key ttl
//   - "request_limit.window": the key window in the map under request_limit
//   - "tags[]": each element of the list under tags
//   - "providers[].client_id": the key client_id in each element of the
//     list under providers
//   - "rules.*.max": the key max in each entry of the map under rules
//
// A key that holds a struct's keys, such as request_limit, has no path of
// its own, and its keys have theirs. A field of an interface type has a
// path, whether or not the caller of [Decode] passes a [With] for it.
//
// Keys fails on the structs that [Decode] fails on: a struct that breaks
// the tag rules of this package, has a field of a type Decode can't fill,
// or contains itself.
//
// A plugin's tests compare its list with a saved copy, so that a renamed
// key shows up in review. An operator's file that uses the old key fails
// after a rename.
func Keys(v any) ([]string, error) {
	t := reflect.TypeOf(v)
	if t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("config: Keys needs a struct or a pointer to one, got %T", v)
	}
	w := walk(t)
	if len(w.errs) > 0 {
		return nil, errors.Join(w.errs...)
	}
	slices.Sort(w.keys)
	return w.keys, nil
}

// walker checks the types of an options struct, and lists the paths of
// their values. Decode runs it before it reads a file, and Keys returns
// the paths.
type walker struct {
	keys  []string       // the path of each value, in the form Keys returns
	errs  []error        // a problem with a type
	stack []reflect.Type // the types from the top struct to the one being walked
}

// walk checks the struct type t, and lists its keys.
func walk(t reflect.Type) *walker {
	w := &walker{stack: []reflect.Type{t}}
	w.structure(t, "")
	return w
}

// structure walks the fields of the struct type t, whose keys are below
// path.
func (w *walker) structure(t reflect.Type, path string) {
	fields, errs := fieldsOf(t)
	w.errs = append(w.errs, errs...)
	for _, f := range fields {
		w.value(t.Field(f.index).Type, keyPath(path, f.key), t.String()+"."+f.name)
	}
}

// value walks t, the type of the value at path, which belongs to the
// struct field named by field, such as "magiclink.Options.TTL".
func (w *walker) value(t reflect.Type, path, field string) {
	if slices.Contains(w.stack, t) {
		w.errs = append(w.errs, fmt.Errorf("config: %s: %s contains itself", field, t))
		return
	}
	w.stack = append(w.stack, t)
	defer func() { w.stack = w.stack[:len(w.stack)-1] }()

	k := t.Kind()
	switch {
	case k == reflect.Pointer:
		w.value(t.Elem(), path, field)
	case t == durationType, reflect.PointerTo(t).Implements(textUnmarshalerType),
		k == reflect.Bool, k == reflect.String, isSigned(k), isUnsigned(k),
		k == reflect.Float32, k == reflect.Float64, k == reflect.Interface:
		w.keys = append(w.keys, path)
	case k == reflect.Struct:
		w.structure(t, path)
	case k == reflect.Slice:
		w.value(t.Elem(), path+"[]", field)
	case k == reflect.Map && t.Key().Kind() == reflect.String:
		w.value(t.Elem(), path+".*", field)
	case k == reflect.Map:
		w.errs = append(w.errs, fmt.Errorf("config: %s: Decode can't fill a %s, since its keys aren't strings", field, t))
	default:
		w.errs = append(w.errs, fmt.Errorf(`config: %s: Decode can't fill a %s; tag the field config:"-" if only code sets it`, field, t))
	}
}

// field is a struct field that has a key.
type field struct {
	key   string
	index int    // the field's index in its struct
	name  string // the field's Go name
}

// fieldsOf returns the fields of the struct type t that have a key, in
// their order in t. It also returns an error for each field whose tag
// breaks the rules of the package.
func fieldsOf(t reflect.Type) ([]field, []error) {
	var (
		fields []field
		errs   []error
		owner  = map[string]string{} // the field that has each key
	)
	for i := range t.NumField() {
		sf := t.Field(i)
		key, tagged := sf.Tag.Lookup("config")
		where := t.String() + "." + sf.Name
		switch {
		case !sf.IsExported():
			if tagged {
				errs = append(errs, fmt.Errorf("config: %s is unexported, so it can't have a config tag", where))
			}
		case !tagged:
			errs = append(errs, fmt.Errorf(`config: %s has no config tag: give it a key, or "-" if only code sets it`, where))
		case key == "-":
		case !validKey(key):
			errs = append(errs, fmt.Errorf("config: %s has the key %q: a key is lowercase letters, digits and underscores, starting with a letter", where, key))
		case owner[key] != "":
			errs = append(errs, fmt.Errorf("config: %s has the same key %q as %s.%s", where, key, t, owner[key]))
		default:
			owner[key] = sf.Name
			fields = append(fields, field{key: key, index: i, name: sf.Name})
		}
	}
	return fields, errs
}

// validKey reports whether key is lowercase letters, digits and
// underscores, starting with a letter.
func validKey(key string) bool {
	for i, c := range key {
		switch {
		case 'a' <= c && c <= 'z':
		case i > 0 && ('0' <= c && c <= '9' || c == '_'):
		default:
			return false
		}
	}
	return key != ""
}
