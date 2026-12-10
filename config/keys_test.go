package config

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKeysListsTheKeysOfEachValue(t *testing.T) {
	keys, err := Keys(options{})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"addr",
		"addr_ptr",
		"big",
		"count",
		"enabled",
		"extra",
		"labels.*",
		"level",
		"limit.max",
		"limit.window",
		"limit_ptr.max",
		"limit_ptr.window",
		"name",
		"port",
		"providers[].client_secret",
		"providers[].kind",
		"providers[].scopes[]",
		"ratio",
		"rules.*.max",
		"rules.*.window",
		"small",
		"tags[]",
		"ttl",
		"weight",
	}, keys)
}

func TestKeysTakesAPointer(t *testing.T) {
	want, err := Keys(limit{})
	require.NoError(t, err)

	got, err := Keys(&limit{})
	require.NoError(t, err)
	assert.Equal(t, want, got)

	got, err = Keys((*limit)(nil))
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestKeysOfAStructWithoutKeys(t *testing.T) {
	type codeOnly struct {
		Check func() error `config:"-"`
	}
	keys, err := Keys(codeOnly{})
	require.NoError(t, err)
	assert.Empty(t, keys)
}

func TestKeysNeedsAStruct(t *testing.T) {
	n := 3
	for name, v := range map[string]any{"an int": 3, "a pointer to an int": &n, "nil": nil} {
		t.Run(name, func(t *testing.T) {
			_, err := Keys(v)
			assert.ErrorContains(t, err, "config: Keys needs a struct or a pointer to one")
		})
	}
}

type untagged struct {
	Name string
}

type emptyTag struct {
	Name string `config:""`
}

type upperTag struct {
	LinkURL string `config:"linkURL"`
}

type hyphenTag struct {
	LinkURL string `config:"link-url"`
}

type digitFirst struct {
	TTL string `config:"1ttl"`
}

type underscoreFirst struct {
	TTL string `config:"_ttl"`
}

type sameKey struct {
	TTL     string `config:"ttl"`
	OtherTT string `config:"ttl"`
}

type taggedUnexported struct {
	ttl string `config:"ttl"`
}

type funcWithKey struct {
	Check func() error `config:"check"`
}

type chanWithKey struct {
	Events chan string `config:"events"`
}

type complexWithKey struct {
	Z complex128 `config:"z"`
}

type arrayWithKey struct {
	Pair [2]string `config:"pair"`
}

type intKeys struct {
	ByNumber map[int]string `config:"by_number"`
}

type selfByPointer struct {
	Next *selfByPointer `config:"next"`
}

type selfBySlice struct {
	Children []selfBySlice `config:"children"`
}

type selfByMap struct {
	Children map[string]selfByMap `config:"children"`
}

type loop *loop

type pointerLoop struct {
	L loop `config:"l"`
}

type nestedProblem struct {
	Inner untagged `config:"inner"`
}

// Decode and Keys check a struct the same way, so a plugin's test of its
// keys also finds a struct that Decode would refuse at start.
func TestDecodeAndKeysRefuseABadStruct(t *testing.T) {
	for name, tc := range map[string]struct {
		v    any
		want string
	}{
		"an exported field without a tag": {
			untagged{}, `config: config.untagged.Name has no config tag: give it a key, or "-" if only code sets it`,
		},
		"an empty tag": {
			emptyTag{}, `config: config.emptyTag.Name has the key "": a key is lowercase letters, digits and underscores, starting with a letter`,
		},
		"a key with capitals": {
			upperTag{}, `config: config.upperTag.LinkURL has the key "linkURL": a key is lowercase letters, digits and underscores, starting with a letter`,
		},
		"a key with a hyphen": {
			hyphenTag{}, `config: config.hyphenTag.LinkURL has the key "link-url": a key is lowercase letters, digits and underscores, starting with a letter`,
		},
		"a key that starts with a digit": {
			digitFirst{}, `config: config.digitFirst.TTL has the key "1ttl": a key is lowercase letters, digits and underscores, starting with a letter`,
		},
		"a key that starts with an underscore": {
			underscoreFirst{}, `config: config.underscoreFirst.TTL has the key "_ttl": a key is lowercase letters, digits and underscores, starting with a letter`,
		},
		"two fields with one key": {
			sameKey{}, `config: config.sameKey.OtherTT has the same key "ttl" as config.sameKey.TTL`,
		},
		"an unexported field with a tag": {
			taggedUnexported{}, "config: config.taggedUnexported.ttl is unexported, so it can't have a config tag",
		},
		"a function with a key": {
			funcWithKey{}, `config: config.funcWithKey.Check: Decode can't fill a func() error; tag the field config:"-" if only code sets it`,
		},
		"a channel with a key": {
			chanWithKey{}, `config: config.chanWithKey.Events: Decode can't fill a chan string; tag the field config:"-" if only code sets it`,
		},
		"a complex number with a key": {
			complexWithKey{}, `config: config.complexWithKey.Z: Decode can't fill a complex128; tag the field config:"-" if only code sets it`,
		},
		"an array with a key": {
			arrayWithKey{}, `config: config.arrayWithKey.Pair: Decode can't fill a [2]string; tag the field config:"-" if only code sets it`,
		},
		"a map without string keys": {
			intKeys{}, "config: config.intKeys.ByNumber: Decode can't fill a map[int]string, since its keys aren't strings",
		},
		"a struct that points to itself": {
			selfByPointer{}, "config: config.selfByPointer.Next: config.selfByPointer contains itself",
		},
		"a struct with a list of itself": {
			selfBySlice{}, "config: config.selfBySlice.Children: config.selfBySlice contains itself",
		},
		"a struct with a map of itself": {
			selfByMap{}, "config: config.selfByMap.Children: config.selfByMap contains itself",
		},
		"a pointer type that points to itself": {
			pointerLoop{}, "config: config.pointerLoop.L: config.loop contains itself",
		},
		"a problem in a struct below the top": {
			nestedProblem{}, `config: config.untagged.Name has no config tag: give it a key, or "-" if only code sets it`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Keys(tc.v)
			assert.EqualError(t, err, tc.want)

			// A struct to decode into, of the type of tc.v.
			dst := reflectNew(tc.v)
			assert.EqualError(t, Decode(nil, dst), tc.want)
		})
	}
}

// Every problem of a struct is reported, not only the first.
func TestKeysReportsEveryProblemOfAStruct(t *testing.T) {
	type twoProblems struct {
		Name  string
		Check func() `config:"check"`
	}
	_, err := Keys(twoProblems{})
	require.Error(t, err)
	assert.Len(t, err.(interface{ Unwrap() []error }).Unwrap(), 2)
	assert.ErrorContains(t, err, "Name has no config tag")
	assert.ErrorContains(t, err, "Check: Decode can't fill a func()")
}

// reflectNew returns a pointer to a new zero value of v's type.
func reflectNew(v any) any {
	return reflect.New(reflect.TypeOf(v)).Interface()
}
