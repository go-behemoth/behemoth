package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type limit struct {
	Max    int64         `config:"max"`
	Window time.Duration `config:"window"`
}

// secret stands for an interface such as crypto.SecretSource, which only a
// function of With can decode.
type secret interface{ Value() string }

type plainSecret string

func (s plainSecret) Value() string { return string(s) }

// level is based on string, and its UnmarshalText takes two values only.
type level string

func (l *level) UnmarshalText(b []byte) error {
	if s := string(b); s == "low" || s == "high" {
		*l = level(s)
		return nil
	}
	return errors.New("want low or high")
}

type provider struct {
	Kind   string   `config:"kind"`
	Secret secret   `config:"client_secret"`
	Scopes []string `config:"scopes"`
}

type options struct {
	Name      string            `config:"name"`
	Enabled   bool              `config:"enabled"`
	Count     int               `config:"count"`
	Small     int8              `config:"small"`
	Big       uint64            `config:"big"`
	Port      uint16            `config:"port"`
	Ratio     float64           `config:"ratio"`
	Weight    float32           `config:"weight"`
	TTL       time.Duration     `config:"ttl"`
	Addr      netip.Addr        `config:"addr"`
	AddrPtr   *netip.Addr       `config:"addr_ptr"`
	Level     level             `config:"level"`
	Limit     limit             `config:"limit"`
	LimitPtr  *limit            `config:"limit_ptr"`
	Tags      []string          `config:"tags"`
	Providers []provider        `config:"providers"`
	Rules     map[string]limit  `config:"rules"`
	Labels    map[string]string `config:"labels"`
	Extra     any               `config:"extra"`
	Hook      func()            `config:"-"`
	internal  int
}

// readSecret decodes a secret from a string, the way a composition root
// passes a function for crypto.SecretSource.
func readSecret(value any) (secret, error) {
	s, ok := value.(string)
	if !ok {
		return nil, fmt.Errorf("want the secret as a string, got %T", value)
	}
	return plainSecret(s), nil
}

func TestDecodeSetsEachKindOfField(t *testing.T) {
	src := map[string]any{
		"name":     "behemoth",
		"enabled":  true,
		"count":    3,
		"small":    -8,
		"big":      uint64(math.MaxUint64),
		"port":     8080,
		"ratio":    0.25,
		"weight":   1.5,
		"ttl":      "1h30m",
		"addr":     "10.0.0.1",
		"addr_ptr": "::1",
		"level":    "high",
		"limit":    map[string]any{"max": 5, "window": "1m"},
		"limit_ptr": map[string]any{
			"max": 2,
		},
		"tags": []any{"a", "b"},
		"providers": []any{
			map[string]any{"kind": "google", "client_secret": "s3cret", "scopes": []any{"email"}},
		},
		"rules":  map[string]any{"sign_in": map[string]any{"max": 10, "window": "15m"}},
		"labels": map[string]any{"team": "auth"},
		"extra":  map[string]any{"anything": []any{1, "two"}},
	}

	var got options
	require.NoError(t, Decode(src, &got, With(readSecret)))

	addrPtr := netip.MustParseAddr("::1")
	assert.Equal(t, options{
		Name:      "behemoth",
		Enabled:   true,
		Count:     3,
		Small:     -8,
		Big:       math.MaxUint64,
		Port:      8080,
		Ratio:     0.25,
		Weight:    1.5,
		TTL:       90 * time.Minute,
		Addr:      netip.MustParseAddr("10.0.0.1"),
		AddrPtr:   &addrPtr,
		Level:     "high",
		Limit:     limit{Max: 5, Window: time.Minute},
		LimitPtr:  &limit{Max: 2},
		Tags:      []string{"a", "b"},
		Providers: []provider{{Kind: "google", Secret: plainSecret("s3cret"), Scopes: []string{"email"}}},
		Rules:     map[string]limit{"sign_in": {Max: 10, Window: 15 * time.Minute}},
		Labels:    map[string]string{"team": "auth"},
		Extra:     map[string]any{"anything": []any{1, "two"}},
	}, got)
}

// Each library reads numbers, lists and maps into types of its own. The
// sections below hold the same values as each library returns them.
func TestDecodeReadsWhatEachLibraryReturns(t *testing.T) {
	type section struct {
		Count     int        `config:"count"`
		Ratio     float64    `config:"ratio"`
		Limit     limit      `config:"limit"`
		Providers []provider `config:"providers"`
	}
	want := section{
		Count: 3,
		Ratio: 0.5,
		Limit: limit{Max: 10, Window: time.Hour},
		Providers: []provider{
			{Kind: "google", Scopes: []string{"email"}},
			{Kind: "github"},
		},
	}

	for name, src := range map[string]any{
		// gopkg.in/yaml.v3 and go.yaml.in/yaml/v3
		"yaml": map[string]any{
			"count": 3, "ratio": 0.5,
			"limit": map[string]any{"max": 10, "window": "1h"},
			"providers": []any{
				map[string]any{"kind": "google", "scopes": []any{"email"}},
				map[string]any{"kind": "github"},
			},
		},
		// gopkg.in/yaml.v2, whose maps have keys of any type
		"yaml v2": map[any]any{
			"count": 3, "ratio": 0.5,
			"limit": map[any]any{"max": 10, "window": "1h"},
			"providers": []any{
				map[any]any{"kind": "google", "scopes": []any{"email"}},
				map[any]any{"kind": "github"},
			},
		},
		// github.com/goccy/go-yaml, which reads a positive integer as a uint64
		"goccy yaml": map[string]any{
			"count": uint64(3), "ratio": 0.5,
			"limit": map[string]any{"max": uint64(10), "window": "1h"},
			"providers": []any{
				map[string]any{"kind": "google", "scopes": []any{"email"}},
				map[string]any{"kind": "github"},
			},
		},
		// github.com/BurntSushi/toml, with an array of tables
		"toml": map[string]any{
			"count": int64(3), "ratio": 0.5,
			"limit": map[string]any{"max": int64(10), "window": "1h"},
			"providers": []map[string]any{
				{"kind": "google", "scopes": []any{"email"}},
				{"kind": "github"},
			},
		},
		"json": map[string]any{
			"count": 3.0, "ratio": 0.5,
			"limit": map[string]any{"max": 10.0, "window": "1h"},
			"providers": []any{
				map[string]any{"kind": "google", "scopes": []any{"email"}},
				map[string]any{"kind": "github"},
			},
		},
		// encoding/json with UseNumber
		"json numbers": map[string]any{
			"count": json.Number("3"), "ratio": json.Number("5e-1"),
			"limit": map[string]any{"max": json.Number("1e1"), "window": "1h"},
			"providers": []any{
				map[string]any{"kind": "google", "scopes": []any{"email"}},
				map[string]any{"kind": "github"},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var got section
			require.NoError(t, Decode(src, &got))
			assert.Equal(t, want, got)
		})
	}
}

// A whole number fits a float field, a float that is whole fits an integer
// field, and a JSON number that only a uint64 can hold fits a uint64 field.
func TestDecodeConvertsNumbersBetweenKinds(t *testing.T) {
	var got options
	require.NoError(t, Decode(map[string]any{
		"ratio":  1,
		"weight": uint64(2),
		"count":  4.0,
		"big":    json.Number("18446744073709551615"),
	}, &got))
	assert.Equal(t, 1.0, got.Ratio)
	assert.Equal(t, float32(2), got.Weight)
	assert.Equal(t, 4, got.Count)
	assert.Equal(t, uint64(math.MaxUint64), got.Big)
}

// A missing key and a null leave the field as it was, also in a struct
// below the top. In the factory of a plugin the struct starts empty, so
// the field keeps its zero value, which New reads as the default.
func TestDecodeLeavesFieldsThatSrcDoesNotSet(t *testing.T) {
	got := options{
		Name:     "before",
		Count:    7,
		TTL:      time.Minute,
		Limit:    limit{Max: 1, Window: time.Second},
		Tags:     []string{"kept"},
		internal: 42,
	}
	src := map[string]any{
		"count": nil,
		"tags":  nil,
		"limit": map[string]any{"max": 9, "window": nil},
		"name":  "after",
	}

	require.NoError(t, Decode(src, &got))
	assert.Equal(t, "after", got.Name)
	assert.Equal(t, 7, got.Count)
	assert.Equal(t, time.Minute, got.TTL)
	assert.Equal(t, limit{Max: 9, Window: time.Second}, got.Limit)
	assert.Equal(t, []string{"kept"}, got.Tags)
	assert.Equal(t, 42, got.internal)
}

// A YAML file that names a section and sets nothing in it gives nil.
func TestDecodeOfAnEmptySectionChangesNothing(t *testing.T) {
	got := options{Name: "before"}
	require.NoError(t, Decode(nil, &got))
	assert.Equal(t, options{Name: "before"}, got)

	require.NoError(t, Decode(map[string]any{}, &got))
	assert.Equal(t, options{Name: "before"}, got)
}

// A list or a map from the file replaces the field's value, and an empty
// one gives an empty slice or map, which code can tell from a nil one.
func TestDecodeReplacesListsAndMaps(t *testing.T) {
	got := options{
		Tags:   []string{"old", "older"},
		Rules:  map[string]limit{"old": {Max: 1}},
		Labels: map[string]string{"old": "x"},
	}
	src := map[string]any{
		"tags":   []any{"new"},
		"rules":  map[string]any{"new": map[string]any{"max": 2}},
		"labels": map[string]any{},
	}

	require.NoError(t, Decode(src, &got))
	assert.Equal(t, []string{"new"}, got.Tags)
	assert.Equal(t, map[string]limit{"new": {Max: 2}}, got.Rules)
	assert.NotNil(t, got.Labels)
	assert.Empty(t, got.Labels)

	require.NoError(t, Decode(map[string]any{"tags": []any{}}, &got))
	assert.NotNil(t, got.Tags)
	assert.Empty(t, got.Tags)
}

// Decode allocates a nil pointer, and fills the value of a pointer that
// is already set, so that the keys the file leaves out keep their values.
func TestDecodeFillsPointers(t *testing.T) {
	var got options
	require.NoError(t, Decode(map[string]any{"limit_ptr": map[string]any{"max": 3}}, &got))
	assert.Equal(t, &limit{Max: 3}, got.LimitPtr)

	before := &limit{Max: 1, Window: time.Hour}
	got = options{LimitPtr: before}
	require.NoError(t, Decode(map[string]any{"limit_ptr": map[string]any{"max": 3}}, &got))
	assert.Same(t, before, got.LimitPtr)
	assert.Equal(t, limit{Max: 3, Window: time.Hour}, *got.LimitPtr)
}

func TestDecodeReportsAWrongValueAtItsPath(t *testing.T) {
	for name, tc := range map[string]struct {
		src     map[string]any
		path    string
		message string
	}{
		"a boolean from a string": {
			src: map[string]any{"enabled": "yes"}, path: "enabled",
			message: "want true or false, got a string",
		},
		"a string from a number": {
			src: map[string]any{"name": 83}, path: "name",
			message: "want a string, got 83 (write it in quotes)",
		},
		"a string from a JSON number": {
			src: map[string]any{"name": json.Number("12")}, path: "name",
			message: "want a string, got 12 (write it in quotes)",
		},
		"a string from a boolean": {
			src: map[string]any{"name": true}, path: "name",
			message: "want a string, got true (write it in quotes)",
		},
		"a string from a list": {
			src: map[string]any{"name": []any{"a"}}, path: "name",
			message: "want a string, got a list",
		},
		"a string from a date": {
			src: map[string]any{"name": time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)}, path: "name",
			message: "want a string, got a value of type time.Time",
		},
		"an integer from a fraction": {
			src: map[string]any{"count": 2.5}, path: "count",
			message: "want a whole number, got 2.5",
		},
		"an integer from a JSON fraction": {
			src: map[string]any{"count": json.Number("2.5")}, path: "count",
			message: "want a whole number, got 2.5",
		},
		"an integer from a string": {
			src: map[string]any{"count": "3"}, path: "count",
			message: "want a whole number, got a string",
		},
		"an integer from a NaN": {
			src: map[string]any{"count": math.NaN()}, path: "count",
			message: "want a whole number, got NaN",
		},
		"an integer over its type": {
			src: map[string]any{"small": 300}, path: "small",
			message: "want a whole number from -128 to 127, got 300",
		},
		"an integer under its type": {
			src: map[string]any{"small": -129}, path: "small",
			message: "want a whole number from -128 to 127, got -129",
		},
		"a negative unsigned integer": {
			src: map[string]any{"port": -1}, path: "port",
			message: "want a whole number from 0 to 65535, got -1",
		},
		"an int from a uint64 over its range": {
			src: map[string]any{"count": uint64(math.MaxUint64)}, path: "count",
			message: "want a whole number from -9223372036854775808 to 9223372036854775807, got 18446744073709551615",
		},
		// 2^63 is the first float64 over the int64 range.
		"an int from a float just over its range": {
			src: map[string]any{"count": float64(1 << 63)}, path: "count",
			message: "want a whole number from -9223372036854775808 to 9223372036854775807, got 9.223372036854776e+18",
		},
		"an integer from an infinity": {
			src: map[string]any{"small": math.Inf(1)}, path: "small",
			message: "want a whole number from -128 to 127, got +Inf",
		},
		"a uint64 from a JSON number over its range": {
			src: map[string]any{"big": json.Number("18446744073709551616")}, path: "big",
			message: "want a whole number from 0 to 18446744073709551615, got 18446744073709551616",
		},
		// 2^64 is the first float64 over the uint64 range.
		"a uint64 from a float just over its range": {
			src: map[string]any{"big": float64(1 << 64)}, path: "big",
			message: "want a whole number from 0 to 18446744073709551615, got 1.8446744073709552e+19",
		},
		"an integer from a JSON number that isn't one": {
			src: map[string]any{"count": json.Number("three")}, path: "count",
			message: "want a whole number, got three",
		},
		"a float from a string": {
			src: map[string]any{"ratio": "0.5"}, path: "ratio",
			message: "want a number, got a string",
		},
		"a float from a NaN": {
			src: map[string]any{"ratio": math.NaN()}, path: "ratio",
			message: "want a number, got NaN",
		},
		"a float from an infinity": {
			src: map[string]any{"ratio": math.Inf(-1)}, path: "ratio",
			message: "want a number in the range of float64, got -Inf",
		},
		"a float from a JSON number over its range": {
			src: map[string]any{"ratio": json.Number("1e400")}, path: "ratio",
			message: "want a number in the range of float64, got 1e400",
		},
		"a float32 over its range": {
			src: map[string]any{"weight": 1e39}, path: "weight",
			message: "want a number in the range of float32, got 1e+39",
		},
		"a duration from a number": {
			src: map[string]any{"ttl": 900}, path: "ttl",
			message: `want a duration such as "15m" or "72h", got 900`,
		},
		"a duration without a unit": {
			src: map[string]any{"ttl": "15"}, path: "ttl",
			message: `want a duration such as "15m" or "72h"`,
		},
		"a duration from a map": {
			src: map[string]any{"ttl": map[string]any{}}, path: "ttl",
			message: `want a duration such as "15m" or "72h", got a map`,
		},
		"a text type from a number": {
			src: map[string]any{"addr": 10}, path: "addr",
			message: "want a string, got 10 (write it in quotes)",
		},
		"a text type that refuses the text": {
			src: map[string]any{"level": "medium"}, path: "level",
			message: "want low or high",
		},
		"a text type behind a pointer": {
			src: map[string]any{"addr_ptr": "not an address"}, path: "addr_ptr",
			message: `ParseAddr("not an address"): unable to parse IP`,
		},
		"a struct from a string": {
			src: map[string]any{"limit": "3/1h"}, path: "limit",
			message: "want a map, got a string",
		},
		"an unknown key below the top": {
			src: map[string]any{"limit": map[string]any{"maximum": 3}}, path: "limit.maximum",
			message: "unknown key (known keys: max, window)",
		},
		"a list from a string": {
			src: map[string]any{"tags": "a"}, path: "tags",
			message: "want a list, got a string",
		},
		"an element of a list": {
			src: map[string]any{"tags": []any{"a", 1}}, path: "tags[1]",
			message: "want a string, got 1 (write it in quotes)",
		},
		"a key in an element of a list": {
			src: map[string]any{"providers": []any{
				map[string]any{"kind": "google"},
				map[string]any{"kind": 2},
			}},
			path: "providers[1].kind", message: "want a string, got 2 (write it in quotes)",
		},
		"a map from a list": {
			src: map[string]any{"rules": []any{}}, path: "rules",
			message: "want a map, got a list",
		},
		"a key in an entry of a map": {
			src: map[string]any{"rules": map[string]any{"sign_in": map[string]any{"max": "3"}}}, path: "rules.sign_in.max",
			message: "want a whole number, got a string",
		},
		"an entry whose name needs quotes": {
			src: map[string]any{"rules": map[string]any{"sign.in": map[string]any{"max": "3"}}}, path: `rules["sign.in"].max`,
			message: "want a whole number, got a string",
		},
		"keys that aren't strings": {
			src: map[string]any{"rules": map[any]any{2: nil, 1: nil, "ok": nil}}, path: "rules",
			message: "want string keys, got the keys 1, 2",
		},
		"an interface without a function": {
			src: map[string]any{"providers": []any{map[string]any{"client_secret": "s3cret"}}}, path: "providers[0].client_secret",
			message: "this program can't read a config.secret from a configuration file",
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := Decode(tc.src, &options{})
			require.Error(t, err)
			errs := err.(interface{ Unwrap() []error }).Unwrap()
			require.Len(t, errs, 1, "Decode reports one problem: %v", err)

			var e *Error
			require.ErrorAs(t, err, &e)
			assert.Equal(t, tc.path, e.Path)
			assert.Equal(t, tc.message, e.Err.Error())
		})
	}
}

// The error for an unknown key lists the keys at its level, so that an
// operator sees the right spelling.
func TestDecodeListsTheKnownKeysForAnUnknownKey(t *testing.T) {
	type section struct {
		LinkURL string        `config:"link_url"`
		TTL     time.Duration `config:"ttl"`
		Check   func() error  `config:"-"`
	}
	err := Decode(map[string]any{"linkURL": "x"}, &section{}, Prefix("magiclink"))
	assert.EqualError(t, err, "magiclink.linkURL: unknown key (known keys: link_url, ttl)")

	type nothing struct {
		Check func() error `config:"-"`
	}
	err = Decode(map[string]any{"check": "x"}, &nothing{})
	assert.EqualError(t, err, "check: unknown key (this map takes no keys)")
}

// Decode reports every problem in one error, in the order of the keys, so
// that an operator can fix the file in one pass.
func TestDecodeReportsEveryProblemInKeyOrder(t *testing.T) {
	src := map[string]any{
		"ttl":   900,
		"count": 2.5,
		"limit": map[string]any{"max": "3", "window": 1},
		"tagz":  []any{},
	}
	err := Decode(src, &options{}, Prefix("magiclink"))
	assert.EqualError(t, err, strings.Join([]string{
		"magiclink.count: want a whole number, got 2.5",
		"magiclink.limit.max: want a whole number, got a string",
		`magiclink.limit.window: want a duration such as "15m" or "72h", got 1`,
		"magiclink.tagz: unknown key (known keys: addr, addr_ptr, big, count, enabled, extra, labels, level, limit, limit_ptr, name, port, providers, ratio, rules, small, tags, ttl, weight)",
		`magiclink.ttl: want a duration such as "15m" or "72h", got 900`,
	}, "\n"))

	for _, e := range err.(interface{ Unwrap() []error }).Unwrap() {
		var de *Error
		assert.ErrorAs(t, e, &de)
	}
}

// A section that isn't a map is reported at the prefix, or with no path
// when there is no prefix.
func TestDecodeReportsASectionThatIsNotAMap(t *testing.T) {
	err := Decode([]any{"a"}, &options{}, Prefix("plugins.magiclink"))
	var e *Error
	require.ErrorAs(t, err, &e)
	assert.Equal(t, "plugins.magiclink", e.Path)
	assert.EqualError(t, err, "plugins.magiclink: want a map, got a list")

	err = Decode("magiclink", &options{})
	assert.EqualError(t, err, "want a map, got a string")
}

func TestErrorNamesThePath(t *testing.T) {
	inner := errors.New("want a map, got a list")
	assert.EqualError(t, &Error{Path: "oauth.providers[0]", Err: inner}, "oauth.providers[0]: want a map, got a list")
	assert.EqualError(t, &Error{Err: inner}, "want a map, got a list")
	assert.Same(t, inner, errors.Unwrap(&Error{Path: "a", Err: inner}))
}

// The function of With gets the value as the library read it, and its
// result goes in each field of its type, also in a list or a map.
func TestDecodeFillsAnInterfaceThroughWith(t *testing.T) {
	type section struct {
		One  secret            `config:"one"`
		Many []secret          `config:"many"`
		ByID map[string]secret `config:"by_id"`
	}
	var got section
	err := Decode(map[string]any{
		"one":   "a",
		"many":  []any{"b", map[string]any{"env": "C"}},
		"by_id": map[string]any{"d": "d"},
	}, &got, With(func(value any) (secret, error) {
		if m, ok := value.(map[string]any); ok {
			return plainSecret("from " + m["env"].(string)), nil
		}
		return readSecret(value)
	}))
	require.NoError(t, err)
	assert.Equal(t, section{
		One:  plainSecret("a"),
		Many: []secret{plainSecret("b"), plainSecret("from C")},
		ByID: map[string]secret{"d": plainSecret("d")},
	}, got)
}

func TestDecodeReportsTheErrorOfAWithFunction(t *testing.T) {
	src := map[string]any{"providers": []any{map[string]any{"client_secret": 42}}}
	err := Decode(src, &options{}, With(readSecret), Prefix("oauth"))
	assert.EqualError(t, err, "oauth.providers[0].client_secret: want the secret as a string, got int")
}

// The function of With can return a nil interface, which leaves the field
// nil.
func TestDecodeSetsANilInterfaceFromWith(t *testing.T) {
	got := provider{Secret: plainSecret("before")}
	err := Decode(map[string]any{"client_secret": "x"}, &got, With(func(any) (secret, error) { return nil, nil }))
	require.NoError(t, err)
	assert.Nil(t, got.Secret)
}

func TestDecodeUsesTheLaterWithForOneType(t *testing.T) {
	first := With(func(any) (secret, error) { return plainSecret("first"), nil })
	second := With(func(any) (secret, error) { return plainSecret("second"), nil })

	var got provider
	require.NoError(t, Decode(map[string]any{"client_secret": "x"}, &got, first, nil, second))
	assert.Equal(t, plainSecret("second"), got.Secret)
}

func TestDecodeRefusesAWithItCannotUse(t *testing.T) {
	err := Decode(nil, &options{}, With(func(any) (int, error) { return 0, nil }))
	assert.EqualError(t, err, "config: With needs an interface type, got int")

	err = Decode(nil, &options{}, With[secret](nil))
	assert.EqualError(t, err, "config: With got a nil function for config.secret")
}

// An empty interface takes the value as the library read it, for a caller
// that decodes it later.
func TestDecodeKeepsTheValueOfAnEmptyInterface(t *testing.T) {
	value := map[string]any{"nested": []any{1, "two", nil}}
	var got options
	require.NoError(t, Decode(map[string]any{"extra": value}, &got))
	assert.Equal(t, value, got.Extra)
}

func TestDecodeNeedsAPointerToAStruct(t *testing.T) {
	var nilOptions *options
	n := 3
	for name, tc := range map[string]struct {
		dst  any
		want string
	}{
		"a struct":            {options{}, "got config.options"},
		"a nil pointer":       {nilOptions, "got a nil *config.options"},
		"a pointer to an int": {&n, "got *int"},
		"nil":                 {nil, "got <nil>"},
		"a map":               {map[string]any{}, "got map[string]interface {}"},
	} {
		t.Run(name, func(t *testing.T) {
			err := Decode(map[string]any{}, tc.dst)
			assert.EqualError(t, err, "config: Decode needs a non-nil pointer to a struct, "+tc.want)
		})
	}
}
