package secretsource_test

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/secretsource"
)

// TestDecodeBuildsTheSource checks the three forms Decode takes, in each kind
// of map that YAML, TOML and JSON libraries return.
func TestDecodeBuildsTheSource(t *testing.T) {
	// absolute is an absolute path on every platform, with a drive letter
	// on Windows.
	absolute := filepath.Join(t.TempDir(), "google")
	for name, tc := range map[string]struct {
		value any
		want  crypto.SecretSource
	}{
		"a file":                              {map[string]any{"file": "/run/secrets/google"}, secretsource.File{Path: "/run/secrets/google"}},
		"a file on this platform's disk":      {map[string]any{"file": absolute}, secretsource.File{Path: absolute}},
		"a directory":                         {map[string]any{"dir": "/run/secrets/webhook"}, secretsource.Dir{Path: "/run/secrets/webhook"}},
		"a directory on this platform's disk": {map[string]any{"dir": absolute}, secretsource.Dir{Path: absolute}},
		"a variable":                          {map[string]any{"env": "GOOGLE_CLIENT_SECRET"}, secretsource.Variable{Name: "GOOGLE_CLIENT_SECRET"}},
		"a variable in lower case":            {map[string]any{"env": "google_client_secret"}, secretsource.Variable{Name: "google_client_secret"}},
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
// show no value of the file and no key but file, dir and env: pasted stands in
// for a secret written in the wrong place.
func TestDecodeRefuses(t *testing.T) {
	const want = "want {file: <path>}, {dir: <path>} or {env: <variable>}, got "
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
		"both keys":                       {map[string]any{"file": "/run/secrets/google", "env": "GOOGLE_CLIENT_SECRET"}, want + "more than one key"},
		"the secret as a key":             {map[string]any{pasted: nil}, want + "a key other than file, dir and env"},
		// A map gives its keys in a new order at each run, and the error
		// must not depend on it.
		"another key beside both":     {map[string]any{"file": "/run/secrets/google", "env": "GOOGLE_CLIENT_SECRET", pasted: ""}, want + "a key other than file, dir and env"},
		"a key that isn't a string":   {map[any]any{1: "/run/secrets/google"}, want + "a key other than file, dir and env"},
		"a null key":                  {map[any]any{nil: "/run/secrets/google"}, want + "a key other than file, dir and env"},
		"a file that isn't a string":  {map[string]any{"file": 42}, "want a path under file, got a number"},
		"a null file":                 {map[string]any{"file": nil}, "want a path under file, got null"},
		"an empty file":               {map[string]any{"file": ""}, "want a path under file, got an empty string"},
		"a relative file":             {map[string]any{"file": "secrets/google"}, "want an absolute path under file, got a relative one"},
		"a file in the working dir":   {map[string]any{"file": "./google"}, "want an absolute path under file, got a relative one"},
		"the secret under file":       {map[string]any{"file": pasted}, "want an absolute path under file, got a relative one"},
		"a file and a directory":      {map[string]any{"file": "/run/secrets/google", "dir": "/run/secrets"}, want + "more than one key"},
		"all three keys":              {map[string]any{"file": "/run/secrets/google", "dir": "/run/secrets", "env": "GOOGLE_CLIENT_SECRET"}, want + "more than one key"},
		"a dir that isn't a string":   {map[string]any{"dir": []any{pasted}}, "want a path under dir, got a list"},
		"an empty dir":                {map[string]any{"dir": ""}, "want a path under dir, got an empty string"},
		"the secret under dir":        {map[string]any{"dir": pasted}, "want an absolute path under dir, got a relative one"},
		"an env that is a map":        {map[string]any{"env": map[string]any{"name": pasted}}, "want a variable's name under env, got a map"},
		"an empty env":                {map[string]any{"env": ""}, "want a variable's name under env, got an empty string"},
		"the secret under env":        {map[string]any{"env": "GOCSPX-" + pasted}, "want a variable's name under env, got a string that has a character other than an ASCII letter, a digit or an underscore"},
		"a null env beside a file":    {map[string]any{"file": "/run/secrets/google", "env": nil}, want + "more than one key"},
		"an env that is a whole list": {map[string]any{"env": []any{pasted}}, "want a variable's name under env, got a list"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := secretsource.Decode(tc.value)
			assert.Nil(t, got)
			assert.EqualError(t, err, tc.want)
		})
	}
}

// TestDecodeChecksTheName checks the characters a variable's name may hold
// at each end of each range, and those just outside them.
func TestDecodeChecksTheName(t *testing.T) {
	for _, name := range []string{"AZ_az_09", "_9", "Z", "z"} {
		got, err := secretsource.Decode(map[string]any{"env": name})
		if assert.NoError(t, err, name) {
			assert.Equal(t, secretsource.Variable{Name: name}, got)
		}
	}
	const want = "want a variable's name under env, got a string "
	for _, c := range "@[`{/:-. =\x00é" {
		for _, name := range []string{string(c) + "NAME", "NAME" + string(c)} {
			_, err := secretsource.Decode(map[string]any{"env": name})
			assert.EqualError(t, err, want+"that has a character other than an ASCII letter, a digit or an underscore", "%q", name)
		}
	}
	for _, name := range []string{"0X", "9X", "2FA_SECRET"} {
		_, err := secretsource.Decode(map[string]any{"env": name})
		assert.EqualError(t, err, want+"that starts with a digit", name)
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
	assert.EqualError(t, err, "providers[1].client_secret: want {file: <path>}, {dir: <path>} or {env: <variable>}, got a string")
}
