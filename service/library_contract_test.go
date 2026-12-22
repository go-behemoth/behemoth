package service_test

import (
	"fmt"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

// These are contract tests of the YAML library. They check the behavior that
// this package relies on to read a configuration file, and each names the code
// that relies on it. They call the library directly, so a failure after an
// update shows what the library does differently. When one fails, read the
// named code before you change the test: the update may give a file that an
// operator already has another meaning.
//
// TestParse and TestParseRefuses check the outcome: which files the service
// reads, and the errors of the others.

// config.Decode checks each value against the type of its field, so the type
// that the library picks for a plain value decides which files work. The
// documentation tells operators about some of them: "0123" is the number 83,
// and has to be in quotes to be text.
func TestLibraryPicksTheTypeOfAValue(t *testing.T) {
	for value, want := range map[string]any{
		"":     nil,
		"~":    nil,
		"null": nil,

		"true": true,
		// These are booleans in YAML 1.1, and text here.
		"yes": "yes",
		"on":  "on",
		"off": "off",

		"24":                      24,
		"-1":                      -1,
		"0123":                    83,
		"0o123":                   83,
		"0x1F":                    31,
		"1_000":                   1000,
		"12345678901234567890":    uint64(12345678901234567890),
		"99999999999999999999999": 1e23,
		"0.5":                     0.5,
		"1e3":                     1000.0,
		".inf":                    math.Inf(1),

		"1h":         "1h",
		"12:30:45":   "12:30:45",
		"10.0.0.0/8": "10.0.0.0/8",
		"2026-01-02": time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		`"0123"`:     "0123",
		"'true'":     "true",
	} {
		t.Run(value, func(t *testing.T) {
			var got map[string]any
			require.NoError(t, yaml.Unmarshal([]byte("key: "+value), &got))
			require.Contains(t, got, "key")
			assert.Equal(t, want, got["key"])
		})
	}
}

// parse, config.Decode, and secretsource.Decode tell a map whose keys are all
// strings from one with another key by its type. parse takes the first only at
// the top of a file.
func TestLibraryPicksTheTypeOfAMap(t *testing.T) {
	for file, want := range map[string]any{
		"a: {b: {c: 1}}": map[string]any{"a": map[string]any{"b": map[string]any{"c": 1}}},
		"a: {b: 1, 2: c}": map[string]any{"a": map[any]any{
			"b": 1, 2: "c",
		}},
		"1: a":        map[any]any{1: "a"},
		"a: [1, {}]":  map[string]any{"a": []any{1, map[string]any{}}},
		"[a, b]":      []any{"a", "b"},
		"just a text": "just a text",
	} {
		t.Run(file, func(t *testing.T) {
			var got any
			require.NoError(t, yaml.Unmarshal([]byte(file), &got))
			assert.Equal(t, want, got)
		})
	}
}

// decodeYAML decodes twice, since a Decoder reads one document at a time and
// returns io.EOF after the last. Without the second call, the service would
// ignore everything below a "---".
func TestLibraryReadsOneDocumentAtATime(t *testing.T) {
	d := yaml.NewDecoder(strings.NewReader("a: 1\n---\nb: 2\n"))
	var first, second any
	require.NoError(t, d.Decode(&first))
	require.NoError(t, d.Decode(&second))
	assert.Equal(t, map[string]any{"a": 1}, first)
	assert.Equal(t, map[string]any{"b": 2}, second)
	assert.ErrorIs(t, d.Decode(new(any)), io.EOF)

	assert.ErrorIs(t, yaml.NewDecoder(strings.NewReader("# a comment\n")).Decode(new(any)), io.EOF)
}

// yamlError puts the problems of a *yaml.TypeError on one line. A key that a
// map has twice has to be one of them: the service would otherwise start with
// one of the two values, and say nothing about the other.
func TestLibraryRefusesAKeyTwice(t *testing.T) {
	err := yaml.Unmarshal([]byte("a: {b: 1, b: 2}\nc: {d: 1, d: 2}\n"), new(any))
	var typeErr *yaml.TypeError
	require.ErrorAs(t, err, &typeErr)
	require.Len(t, typeErr.Errors, 2)
	assert.Contains(t, typeErr.Errors[0], `line 1: mapping key "b" already defined`)
	assert.Contains(t, typeErr.Errors[1], `line 2: mapping key "d" already defined`)
}

// decodeYAML leaves "<<" to the library, so what a file means that shares
// settings between sections with an anchor depends on it. A key next to "<<"
// wins over the one it brings in, wherever it stands.
func TestLibraryMergesAnAnchor(t *testing.T) {
	for name, section := range map[string]string{
		"the key after":  "{<<: *shared, b: 3}",
		"the key before": "{b: 3, <<: *shared}",
	} {
		t.Run(name, func(t *testing.T) {
			var got map[string]any
			require.NoError(t, yaml.Unmarshal([]byte("shared: &shared {a: 1, b: 2}\nsection: "+section), &got))
			assert.Equal(t, map[string]any{"a": 1, "b": 3}, got["section"])
		})
	}
}

// decodeYAML sets no limit on what a file expands to. It relies on the
// library's, which refuses a short file whose aliases stand for billions of
// values and would take all of the memory.
func TestLibraryRefusesAFileThatExpandsWithoutLimit(t *testing.T) {
	var file strings.Builder
	file.WriteString("a0: &a0 [x, x, x, x, x, x, x, x, x]\n")
	for i := 1; i < 10; i++ {
		aliases := strings.Repeat(fmt.Sprintf("*a%d, ", i-1), 9)
		fmt.Fprintf(&file, "a%d: &a%d [%s]\n", i, i, strings.TrimSuffix(aliases, ", "))
	}
	assert.Error(t, yaml.Unmarshal([]byte(file.String()), new(any)))
}
