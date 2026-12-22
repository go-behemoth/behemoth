package keyvalue_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/secretsource"
	"github.com/go-behemoth/behemoth/storage/keyvalue"
)

// fakeStorage stands in for an adapter. Open never calls it.
type fakeStorage struct{ behemoth.KeyValueStorage }

// fakeSource is a secret source that returns secrets and current, or err.
type fakeSource struct {
	secrets map[int]string
	current int
	err     error
}

func (s fakeSource) Load(context.Context) (map[int]string, int, error) {
	return s.secrets, s.current, s.err
}

// urlSource returns a source whose current secret is url.
func urlSource(url string) fakeSource {
	return fakeSource{secrets: map[int]string{1: url}, current: 1}
}

// recordingOpener returns an opener named name that records its input in
// *got and returns result and err. calls counts its calls.
func recordingOpener(name string, got *keyvalue.OpenInput, calls *int, result *keyvalue.Opened, err error) keyvalue.Opener {
	return keyvalue.Opener{
		Name: name,
		Open: func(_ context.Context, in keyvalue.OpenInput) (*keyvalue.Opened, error) {
			*calls++
			if got != nil {
				*got = in
			}
			return result, err
		},
	}
}

// opened returns a result with a storage and a Close that counts its calls in
// *closed.
func opened(closed *int) *keyvalue.Opened {
	return &keyvalue.Opened{Storage: fakeStorage{}, Close: func() error { *closed++; return nil }}
}

// refused checks that err is a configuration error whose text holds want.
func refused(t *testing.T, err error, want string) {
	t.Helper()
	require.Error(t, err)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
	assert.ErrorContains(t, err, want)
}

func TestOpenPassesTheURLAndReturnsTheResult(t *testing.T) {
	var got keyvalue.OpenInput
	var calls, closed int
	result := opened(&closed)
	openers := []keyvalue.Opener{
		recordingOpener("valkey", nil, new(int), nil, errors.New("not this one")),
		recordingOpener("redis", &got, &calls, result, nil),
	}

	kv, err := keyvalue.Open(t.Context(), openers, keyvalue.Config{Adapter: "redis", URL: urlSource("redis://:p@h:6379/0")})
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	assert.Equal(t, keyvalue.OpenInput{URL: "redis://:p@h:6379/0"}, got)
	assert.Same(t, result, kv)
	assert.Zero(t, closed, "the caller closes the storage")
}

func TestOpenRefusesAProblemBeforeItCallsAnOpener(t *testing.T) {
	good := keyvalue.Config{Adapter: "redis", URL: urlSource("redis://cache")}
	noOpener := func(calls *int) []keyvalue.Opener { return nil }
	cases := map[string]struct {
		cfg   keyvalue.Config
		extra func(calls *int) []keyvalue.Opener // openers after the one named redis
		want  string
	}{
		"no adapter": {keyvalue.Config{URL: good.URL}, noOpener, "Adapter is empty"},
		"no URL":     {keyvalue.Config{Adapter: "redis"}, noOpener, "URL is nil"},
		"an adapter it does not know": {
			keyvalue.Config{Adapter: "memcached", URL: good.URL},
			func(calls *int) []keyvalue.Opener {
				return []keyvalue.Opener{recordingOpener("badger", nil, calls, nil, nil)}
			},
			`no opener for the adapter "memcached"; the openers are: badger, redis`,
		},
		"an opener with no name": {good, func(calls *int) []keyvalue.Opener {
			return []keyvalue.Opener{recordingOpener("", nil, calls, nil, nil)}
		}, "opener 1 of the list has no Name or no Open"},
		"an opener with no Open": {good, func(*int) []keyvalue.Opener {
			return []keyvalue.Opener{{Name: "badger"}}
		}, "opener 1 of the list has no Name or no Open"},
		"two openers with one name": {good, func(calls *int) []keyvalue.Opener {
			return []keyvalue.Opener{recordingOpener("redis", nil, calls, nil, nil)}
		}, `two openers in the list are named "redis"`},
		"a source that fails": {
			keyvalue.Config{Adapter: "redis", URL: fakeSource{err: errors.New("no such file")}}, noOpener,
			"the redis URL: no such file",
		},
		"an empty URL": {
			keyvalue.Config{Adapter: "redis", URL: urlSource("")}, noOpener,
			"the redis URL: the source has no current secret, or an empty one",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var calls int
			openers := append([]keyvalue.Opener{recordingOpener("redis", nil, &calls, opened(new(int)), nil)}, tc.extra(&calls)...)

			kv, err := keyvalue.Open(t.Context(), openers, tc.cfg)
			refused(t, err, tc.want)
			assert.Nil(t, kv)
			assert.Zero(t, calls)
		})
	}
}

func TestOpenRefusesAnIncompleteResult(t *testing.T) {
	cases := map[string]struct {
		result     func(closed *int) *keyvalue.Opened
		wantClosed int
	}{
		"no result":  {func(*int) *keyvalue.Opened { return nil }, 0},
		"no Storage": {func(closed *int) *keyvalue.Opened { o := opened(closed); o.Storage = nil; return o }, 1},
		"no Close":   {func(closed *int) *keyvalue.Opened { o := opened(closed); o.Close = nil; return o }, 0},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var closed int
			openers := []keyvalue.Opener{recordingOpener("redis", nil, new(int), tc.result(&closed), nil)}

			kv, err := keyvalue.Open(t.Context(), openers, keyvalue.Config{Adapter: "redis", URL: urlSource("redis://cache")})
			refused(t, err, "the redis opener returned no Storage or no Close")
			assert.Nil(t, kv)
			assert.Equal(t, tc.wantClosed, closed, "connections that were opened are closed")
		})
	}
}

func TestOpenWrapsTheOpenersError(t *testing.T) {
	down := errors.New("connection refused")
	openers := []keyvalue.Opener{recordingOpener("redis", nil, new(int), nil, down)}

	_, err := keyvalue.Open(t.Context(), openers, keyvalue.Config{Adapter: "redis", URL: urlSource("redis://:hunter2@cache:6379/0")})
	require.ErrorIs(t, err, down)
	assert.EqualError(t, err, "keyvalue.Open: open the redis storage: connection refused")
}

func TestOpenRemovesTheURLAndThePasswordFromTheOpenersError(t *testing.T) {
	const url = "redis://:hunter2@cache:6379/0"
	for name, text := range map[string]string{
		"the URL":      `parse "` + url + `": invalid port`,
		"the password": `WRONGPASS for "hunter2"`,
	} {
		t.Run(name, func(t *testing.T) {
			cause := errors.New(text)
			openers := []keyvalue.Opener{recordingOpener("redis", nil, new(int), nil, cause)}

			_, err := keyvalue.Open(t.Context(), openers, keyvalue.Config{Adapter: "redis", URL: urlSource(url)})
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "hunter2")
			assert.Contains(t, err.Error(), "[redacted]")
			assert.NotErrorIs(t, err, cause, "the original error still holds the secret, so it isn't wrapped")
		})
	}
}

// The section of a file decodes into Config, and Open reads the URL from the
// mounted file that it names.
func TestOpenFromAFileSection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "redis-url")
	require.NoError(t, os.WriteFile(path, []byte("redis://:hunter2@cache:6379/0\n"), 0o600))
	var cfg keyvalue.Config
	require.NoError(t, config.Decode(map[string]any{
		"adapter": "redis", "url": map[string]any{"file": path},
	}, &cfg, config.With(secretsource.Decode)))
	assert.Equal(t, keyvalue.Config{Adapter: "redis", URL: secretsource.File{Path: path}}, cfg)

	var got keyvalue.OpenInput
	openers := []keyvalue.Opener{recordingOpener("redis", &got, new(int), opened(new(int)), nil)}
	_, err := keyvalue.Open(t.Context(), openers, cfg)
	require.NoError(t, err)
	assert.Equal(t, "redis://:hunter2@cache:6379/0", got.URL)
}

// TestConfigKeys compares the keys of keyvalue.Config in a configuration file
// with the saved list. A file that uses a key fails at start once the key is
// renamed or removed, so a change to this list needs a CHANGELOG entry.
func TestConfigKeys(t *testing.T) {
	keys, err := config.Keys(keyvalue.Config{})
	require.NoError(t, err)
	assert.Equal(t, []string{"adapter", "url"}, keys)
}
