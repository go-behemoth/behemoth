package secretsource_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/secretsource"
)

// TestDecodeBuildsTheSource checks the two forms Decode takes, in each kind
// of map that YAML, TOML and JSON libraries return.
func TestDecodeBuildsTheSource(t *testing.T) {
	for name, tc := range map[string]struct {
		value any
		want  crypto.SecretSource
	}{
		"a file":     {map[string]any{"file": "/run/secrets/google"}, secretsource.File{Path: "/run/secrets/google"}},
		"a variable": {map[string]any{"env": "GOOGLE_CLIENT_SECRET"}, secretsource.Variable{Name: "GOOGLE_CLIENT_SECRET"}},
		// As yaml.v2 reads every map, and yaml.v3 a map with a key that
		// isn't a string.
		"a map whose keys are of an interface type": {map[any]any{"file": "/run/secrets/google"}, secretsource.File{Path: "/run/secrets/google"}},
		"a map of strings":                          {map[string]string{"env": "GOOGLE_CLIENT_SECRET"}, secretsource.Variable{Name: "GOOGLE_CLIENT_SECRET"}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := secretsource.Decode(tc.value)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestDecodeRefuses checks each value Decode refuses, and that its errors
// show no value of the file and no key but file and env: pasted stands in
// for a secret written in the wrong place.
func TestDecodeRefuses(t *testing.T) {
	const want = "want {file: <path>} or {env: <variable>}, got "
	for name, tc := range map[string]struct {
		value any
		want  string // the error's message
	}{
		"the secret itself":               {pasted, want + "a string"},
		"a number":                        {123456, want + "a number"},
		"a number that JSON kept as text": {json.Number("123456"), want + "a number"},
		"a fraction":                      {1.5, want + "a number"},
		"a boolean":                       {true, want + "a boolean"},
		"a list":                          {[]any{"file", "/run/secrets/google"}, want + "a list"},
		"null":                            {nil, want + "null"},
		"an empty map":                    {map[string]any{}, want + "an empty map"},
		"both keys":                       {map[string]any{"file": "/run/secrets/google", "env": "GOOGLE_CLIENT_SECRET"}, want + "both keys"},
		"the secret as a key":             {map[string]any{pasted: nil}, want + "a key other than file and env"},
		// A map gives its keys in a new order at each run, and the error
		// must not depend on it.
		"another key beside both":     {map[string]any{"file": "/run/secrets/google", "env": "GOOGLE_CLIENT_SECRET", pasted: ""}, want + "a key other than file and env"},
		"a key that isn't a string":   {map[any]any{1: "/run/secrets/google"}, want + "a key other than file and env"},
		"a null key":                  {map[any]any{nil: "/run/secrets/google"}, want + "a key other than file and env"},
		"a file that isn't a string":  {map[string]any{"file": 42}, "want a path under file, got a number"},
		"a null file":                 {map[string]any{"file": nil}, "want a path under file, got null"},
		"an empty file":               {map[string]any{"file": ""}, "want a path under file, got an empty string"},
		"an env that is a map":        {map[string]any{"env": map[string]any{"name": pasted}}, "want a variable's name under env, got a map"},
		"an empty env":                {map[string]any{"env": ""}, "want a variable's name under env, got an empty string"},
		"a null env beside a file":    {map[string]any{"file": "/run/secrets/google", "env": nil}, want + "both keys"},
		"an env that is a whole list": {map[string]any{"env": []any{pasted}}, "want a variable's name under env, got a list"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := secretsource.Decode(tc.value)
			assert.Nil(t, got)
			assert.EqualError(t, err, tc.want)
		})
	}
}

// TestDecodeNamesTheKey decodes a section through config.Decode, as
// engine.BuildPlugins does, and checks that the error names the key that
// holds the value Decode refused.
func TestDecodeNamesTheKey(t *testing.T) {
	var opts struct {
		Providers []struct {
			ClientSecret crypto.SecretSource `config:"client_secret"`
		} `config:"providers"`
	}
	err := config.Decode(map[string]any{"providers": []any{
		map[string]any{"client_secret": map[string]any{"file": "/run/secrets/google"}},
		map[string]any{"client_secret": pasted},
	}}, &opts, config.With(secretsource.Decode))
	assert.EqualError(t, err, "providers[1].client_secret: want {file: <path>} or {env: <variable>}, got a string")
}
