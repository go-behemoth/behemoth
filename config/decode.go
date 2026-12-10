package config

import (
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The types that Decode reads by rules of their own.
var (
	durationType        = reflect.TypeFor[time.Duration]()
	jsonNumberType      = reflect.TypeFor[json.Number]()
	textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()
)

// Decode sets the fields of the struct that dst points to from src, one
// section of a configuration file. src is the section as a YAML, TOML or
// JSON library read it: a map with string keys, or nil for an empty
// section. Decode sets only the fields whose keys src has, and leaves the
// others as they are. A key whose value is null leaves its field as it is
// too.
//
// Each kind of field takes one kind of value:
//
//   - bool: true or false
//   - string, or a type based on string: a string. A number or a boolean
//     fails, so that the file quotes a value such as 0123, which YAML reads
//     as the number 83.
//   - an integer type: a whole number in the type's range. A fraction
//     fails, and so does a number outside the range.
//   - a floating-point type: a finite number in the type's range. A NaN
//     fails.
//   - time.Duration: a string in Go's syntax, such as "15m" or "72h". A
//     number fails, since its unit would be a guess.
//   - a type whose pointer implements encoding.TextUnmarshaler: a string,
//     which its UnmarshalText method reads
//   - a struct: a map of the struct's keys. A key the struct doesn't have
//     fails.
//   - a slice: a list, which replaces the slice
//   - a map with string keys: a map, which replaces the field's map
//   - a pointer: what the type it points to takes. Decode allocates the
//     value when the pointer is nil.
//   - an interface: the value that the function of a [With] for its type
//     returns. Without one, the empty interface takes the value as the
//     library read it, and setting any other interface fails.
//
// Decode reports each problem in src as an [*Error], and returns them
// joined with [errors.Join], in the order of their keys. It fails without
// reading src in these cases:
//
//   - dst isn't a non-nil pointer to a struct
//   - the struct breaks the tag rules of this package, or has a field of a
//     type that Decode can't fill, such as a function or a channel with a
//     key. [Keys] fails on the same structs.
//   - the struct contains itself, such as through a field that points to
//     its own type
//   - an option is a [With] for a type that isn't an interface, or with a
//     nil function
//
// Calls of Decode can run at the same time, each with its own dst.
func Decode(src, dst any, opts ...Option) error {
	var s settings
	for _, opt := range opts {
		if opt != nil {
			opt(&s)
		}
	}
	if len(s.errs) > 0 {
		return errors.Join(s.errs...)
	}

	v := reflect.ValueOf(dst)
	if v.Kind() != reflect.Pointer || v.IsNil() || v.Elem().Kind() != reflect.Struct {
		got := fmt.Sprintf("%T", dst)
		if v.Kind() == reflect.Pointer && v.IsNil() {
			got = "a nil " + got
		}
		return fmt.Errorf("config: Decode needs a non-nil pointer to a struct, got %s", got)
	}
	if w := walk(v.Elem().Type()); len(w.errs) > 0 {
		return errors.Join(w.errs...)
	}

	d := decoder{funcs: s.funcs}
	if src != nil {
		d.structure(src, v.Elem(), s.prefix)
	}
	return errors.Join(d.errs...)
}

// decoder sets the fields of one struct during one call of Decode, and
// collects the problems it finds in the section.
type decoder struct {
	funcs map[reflect.Type]decodeFunc // from With, by interface type
	errs  []error                     // an *Error for each problem
}

// fail records err as the problem with the value at path.
func (d *decoder) fail(path string, err error) {
	d.errs = append(d.errs, &Error{Path: path, Err: err})
}

// failf records a problem with the value at path, formatted as by
// fmt.Errorf.
func (d *decoder) failf(path, format string, args ...any) {
	d.fail(path, fmt.Errorf(format, args...))
}

// value sets dst from src, the value at path in the file. dst is settable,
// and its type has passed the checks of walk. A nil src leaves dst as it
// is.
func (d *decoder) value(src any, dst reflect.Value, path string) {
	if src == nil {
		return
	}
	t := dst.Type()
	if fn, ok := d.funcs[t]; ok {
		v, err := fn(src)
		if err != nil {
			d.fail(path, err)
			return
		}
		dst.Set(v)
		return
	}

	switch {
	case t.Kind() == reflect.Pointer:
		if dst.IsNil() {
			dst.Set(reflect.New(t.Elem()))
		}
		d.value(src, dst.Elem(), path)
		return
	case t == durationType:
		d.duration(src, dst, path)
		return
	case reflect.PointerTo(t).Implements(textUnmarshalerType):
		d.text(src, dst, path)
		return
	}

	switch t.Kind() {
	case reflect.Bool:
		if v := reflect.ValueOf(src); v.Kind() == reflect.Bool {
			dst.SetBool(v.Bool())
		} else {
			d.failf(path, "want true or false, got %s", describe(src))
		}
	case reflect.String:
		if s, ok := stringOf(src); ok {
			dst.SetString(s)
		} else {
			d.fail(path, notString(src))
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		d.integer(src, dst, path)
	case reflect.Float32, reflect.Float64:
		d.float(src, dst, path)
	case reflect.Slice:
		d.list(src, dst, path)
	case reflect.Map:
		d.mapping(src, dst, path)
	case reflect.Struct:
		d.structure(src, dst, path)
	case reflect.Interface:
		if t.NumMethod() == 0 {
			dst.Set(reflect.ValueOf(src))
		} else {
			d.failf(path, "this program can't read a %s from a configuration file", t)
		}
	default:
		// walk refuses these types before Decode reads the file.
		d.failf(path, "Decode can't fill a %s", t)
	}
}

// duration sets dst, a time.Duration, from src, which must be a string in
// the syntax of time.ParseDuration. Like describe, the error for a string
// that isn't a duration leaves the string out.
func (d *decoder) duration(src any, dst reflect.Value, path string) {
	const want = `want a duration such as "15m" or "72h"`
	s, ok := stringOf(src)
	if !ok {
		d.failf(path, "%s, got %s", want, describe(src))
		return
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		d.fail(path, errors.New(want))
		return
	}
	dst.SetInt(int64(v))
}

// text sets dst, whose pointer implements encoding.TextUnmarshaler, from
// src, which must be a string.
func (d *decoder) text(src any, dst reflect.Value, path string) {
	s, ok := stringOf(src)
	if !ok {
		d.fail(path, notString(src))
		return
	}
	if err := dst.Addr().Interface().(encoding.TextUnmarshaler).UnmarshalText([]byte(s)); err != nil {
		d.fail(path, err)
	}
}

// integer sets dst, of an integer type, from src, which must be a whole
// number in the range of dst's type.
func (d *decoder) integer(src any, dst reflect.Value, path string) {
	n, ok := numberOf(src)
	if !ok || n.kind == reflect.Float64 && (math.IsNaN(n.f) || n.f != math.Trunc(n.f)) {
		d.failf(path, "want a whole number, got %s", describe(src))
		return
	}
	bits := dst.Type().Bits()
	if isSigned(dst.Kind()) {
		hi := int64(math.MaxInt64 >> (64 - bits))
		i, ok := n.int64()
		if !ok || i < -hi-1 || i > hi {
			d.failf(path, "want a whole number from %d to %d, got %s", -hi-1, hi, describe(src))
			return
		}
		dst.SetInt(i)
		return
	}
	hi := uint64(math.MaxUint64 >> (64 - bits))
	u, ok := n.uint64()
	if !ok || u > hi {
		d.failf(path, "want a whole number from 0 to %d, got %s", hi, describe(src))
		return
	}
	dst.SetUint(u)
}

// float sets dst, of a floating-point type, from src, which must be a
// finite number in the range of dst's type. A NaN fails: every comparison
// with it is false, so it would pass a check such as
// `ratio < 0 || ratio > 1` in a Validate method.
func (d *decoder) float(src any, dst reflect.Value, path string) {
	n, ok := numberOf(src)
	if !ok || n.kind == reflect.Float64 && math.IsNaN(n.f) {
		d.failf(path, "want a number, got %s", describe(src))
		return
	}
	f := n.float64()
	if math.IsInf(f, 0) || dst.OverflowFloat(f) {
		d.failf(path, "want a number in the range of %s, got %s", dst.Type(), describe(src))
		return
	}
	dst.SetFloat(f)
}

// list sets dst, a slice, to a new slice with an element for each element
// of src, which must be a list.
func (d *decoder) list(src any, dst reflect.Value, path string) {
	v := reflect.ValueOf(src)
	if v.Kind() != reflect.Slice && v.Kind() != reflect.Array {
		d.failf(path, "want a list, got %s", describe(src))
		return
	}
	out := reflect.MakeSlice(dst.Type(), v.Len(), v.Len())
	for i := range v.Len() {
		d.value(v.Index(i).Interface(), out.Index(i), path+"["+strconv.Itoa(i)+"]")
	}
	dst.Set(out)
}

// mapping sets dst, a map with string keys, to a new map with an entry for
// each entry of src, which must be a map.
func (d *decoder) mapping(src any, dst reflect.Value, path string) {
	entries, ok := d.entries(src, path)
	if !ok {
		return
	}
	t := dst.Type()
	out := reflect.MakeMapWithSize(t, len(entries))
	for _, e := range entries {
		v := reflect.New(t.Elem()).Elem()
		d.value(e.value, v, keyPath(path, e.key))
		out.SetMapIndex(reflect.ValueOf(e.key).Convert(t.Key()), v)
	}
	dst.Set(out)
}

// structure sets the fields of dst, a struct, from src, which must be a map
// of the struct's keys.
func (d *decoder) structure(src any, dst reflect.Value, path string) {
	entries, ok := d.entries(src, path)
	if !ok {
		return
	}
	fields, _ := fieldsOf(dst.Type()) // walk has reported the errors
	for _, e := range entries {
		p := keyPath(path, e.key)
		i := slices.IndexFunc(fields, func(f field) bool { return f.key == e.key })
		if i < 0 {
			d.fail(p, unknownKey(fields))
			continue
		}
		d.value(e.value, dst.Field(fields[i].index), p)
	}
}

// entry is a key and its value in a map of a configuration file.
type entry struct {
	key   string
	value any
}

// entries returns the entries of src, a map, sorted by key, so that the
// errors come in the same order on every run. A key that isn't a string is
// reported at path and left out. ok is false when src isn't a map.
func (d *decoder) entries(src any, path string) (entries []entry, ok bool) {
	v := reflect.ValueOf(src)
	if v.Kind() != reflect.Map {
		d.failf(path, "want a map, got %s", describe(src))
		return nil, false
	}
	var bad []string
	for it := v.MapRange(); it.Next(); {
		k := it.Key()
		if k.Kind() == reflect.Interface {
			k = k.Elem()
		}
		if !k.IsValid() || k.Kind() != reflect.String {
			bad = append(bad, fmt.Sprint(it.Key().Interface()))
			continue
		}
		entries = append(entries, entry{key: k.String(), value: it.Value().Interface()})
	}
	if len(bad) > 0 {
		slices.Sort(bad)
		d.failf(path, "want string keys, got the keys %s", strings.Join(bad, ", "))
	}
	slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(a.key, b.key) })
	return entries, true
}

// unknownKey is the error for a key that is none of fields' keys.
func unknownKey(fields []field) error {
	if len(fields) == 0 {
		return errors.New("unknown key (this map takes no keys)")
	}
	keys := make([]string, len(fields))
	for i, f := range fields {
		keys[i] = f.key
	}
	slices.Sort(keys)
	return fmt.Errorf("unknown key (known keys: %s)", strings.Join(keys, ", "))
}

// keyPath returns the path of the value of key, in the map at path. A key
// with characters other than letters, digits, underscores and hyphens is
// quoted in brackets, as in `rules["a.b"]`, since a dot in it would read
// as a level of the path.
func keyPath(path, key string) string {
	plain := key != ""
	for _, c := range key {
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '_' || c == '-') {
			plain = false
			break
		}
	}
	switch {
	case !plain:
		return path + "[" + strconv.Quote(key) + "]"
	case path == "":
		return key
	default:
		return path + "." + key
	}
}

// stringOf returns src as a string. ok is false when src isn't a string,
// or is a json.Number, which holds a number as text.
func stringOf(src any) (s string, ok bool) {
	v := reflect.ValueOf(src)
	if v.Kind() != reflect.String || v.Type() == jsonNumberType {
		return "", false
	}
	return v.String(), true
}

// notString is the error for src in a place that takes a string. For a
// number or a boolean, it says to quote the value, since YAML reads
// unquoted text such as 0123 or true as a number or a boolean.
func notString(src any) error {
	if _, ok := numberOf(src); ok || reflect.ValueOf(src).Kind() == reflect.Bool {
		return fmt.Errorf("want a string, got %s (write it in quotes)", describe(src))
	}
	return fmt.Errorf("want a string, got %s", describe(src))
}

// number is a number from a file. Its kind says which field holds the
// value:
//
//   - reflect.Int64: i
//   - reflect.Uint64: u
//   - reflect.Float64: f
type number struct {
	kind reflect.Kind
	i    int64
	u    uint64
	f    float64
}

// numberOf returns src as a number. ok is false when src isn't a number. A
// json.Number too large for a float64 becomes an infinity.
func numberOf(src any) (n number, ok bool) {
	if s, isNumber := src.(json.Number); isNumber {
		if i, err := strconv.ParseInt(string(s), 10, 64); err == nil {
			return number{kind: reflect.Int64, i: i}, true
		}
		if u, err := strconv.ParseUint(string(s), 10, 64); err == nil {
			return number{kind: reflect.Uint64, u: u}, true
		}
		f, err := strconv.ParseFloat(string(s), 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return number{}, false
		}
		return number{kind: reflect.Float64, f: f}, true
	}
	v := reflect.ValueOf(src)
	switch {
	case isSigned(v.Kind()):
		return number{kind: reflect.Int64, i: v.Int()}, true
	case isUnsigned(v.Kind()):
		return number{kind: reflect.Uint64, u: v.Uint()}, true
	case v.Kind() == reflect.Float32 || v.Kind() == reflect.Float64:
		return number{kind: reflect.Float64, f: v.Float()}, true
	}
	return number{}, false
}

// int64 returns n, a whole number, as an int64. ok is false when n is out
// of the int64 range.
func (n number) int64() (i int64, ok bool) {
	switch n.kind {
	case reflect.Int64:
		return n.i, true
	case reflect.Uint64:
		return int64(n.u), n.u <= math.MaxInt64
	default:
		return int64(n.f), n.f >= -1<<63 && n.f < 1<<63
	}
}

// uint64 returns n, a whole number, as a uint64. ok is false when n is out
// of the uint64 range.
func (n number) uint64() (u uint64, ok bool) {
	switch n.kind {
	case reflect.Int64:
		return uint64(n.i), n.i >= 0
	case reflect.Uint64:
		return n.u, true
	default:
		return uint64(n.f), n.f >= 0 && n.f < 1<<64
	}
}

// float64 returns n as a float64, rounded when n is an integer that a
// float64 can't hold exactly.
func (n number) float64() float64 {
	switch n.kind {
	case reflect.Int64:
		return float64(n.i)
	case reflect.Uint64:
		return float64(n.u)
	default:
		return n.f
	}
}

// isSigned reports whether k is a signed integer kind.
func isSigned(k reflect.Kind) bool {
	switch k {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return true
	}
	return false
}

// isUnsigned reports whether k is an unsigned integer kind.
func isUnsigned(k reflect.Kind) bool {
	switch k {
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return true
	}
	return false
}

// describe names src, a value from a file, in an error: a number or a
// boolean as the file wrote it, and any other value by its kind. It doesn't
// show a string, so that an error can't carry a secret that the file has
// under the wrong key.
func describe(src any) string {
	if n, ok := src.(json.Number); ok {
		return n.String()
	}
	v := reflect.ValueOf(src)
	switch k := v.Kind(); {
	case k == reflect.Bool:
		return strconv.FormatBool(v.Bool())
	case isSigned(k):
		return strconv.FormatInt(v.Int(), 10)
	case isUnsigned(k):
		return strconv.FormatUint(v.Uint(), 10)
	case k == reflect.Float32 || k == reflect.Float64:
		return strconv.FormatFloat(v.Float(), 'g', -1, v.Type().Bits())
	case k == reflect.String:
		return "a string"
	case k == reflect.Slice || k == reflect.Array:
		return "a list"
	case k == reflect.Map:
		return "a map"
	}
	return fmt.Sprintf("a value of type %T", src)
}
