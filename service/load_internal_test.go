package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	want := map[string]any{"version": 1, "plugins": map[string]any{"emailpassword": nil}}
	for name, file := range map[string]string{
		"a file":                      "version: 1\nplugins:\n  emailpassword:\n",
		"a document start and an end": "---\nversion: 1\nplugins:\n  emailpassword:\n...\n",
		"comments around it":          "# before\nversion: 1\nplugins:\n  emailpassword:\n# after\n",
		"a byte order mark":           "\ufeffversion: 1\nplugins:\n  emailpassword:\n",
		"JSON":                        `{"version": 1, "plugins": {"emailpassword": null}}`,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parse([]byte(file))
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestParseRefuses(t *testing.T) {
	const (
		empty  = "the file is empty"
		second = "there is a second YAML document"
		notMap = "the top level of the file is not a map of sections"
	)
	for name, tc := range map[string]struct{ file, want string }{
		"no content":                      {"", empty},
		"comments only":                   {"# version: 1\n", empty},
		"an empty document":               {"---\n", empty},
		"a second document":               {"version: 1\n---\nsession:\n  expires_in: 1h\n", second},
		"a second document that is empty": {"version: 1\n---\n", second},
		"a document after an empty one":   {"---\n---\nversion: 1\n", second},
		"a second document with an error": {"version: 1\n---\nsession: [\n", "yaml: line 3: did not find expected node content"},
		"a list":                          {"- version: 1\n", notMap},
		"a string":                        {"version\n", notMap},
		"a key that is a number":          {"version: 1\n2: two\n", "a key at the top level of the file is not a string"},
		"wrong syntax":                    {"version: 1\nplugins: [a\n", "did not find expected ',' or ']'"},
		"a tab as indentation":            {"session:\n\texpires_in: 1h\n", "yaml: line 2: found"},
		"a key twice":                     {"version: 1\nversion: 1\n", `yaml: line 2: mapping key "version" already defined at line 1`},
		"two keys twice, on one line": {"a: {b: 1, b: 2}\nc: {d: 1, d: 2}\n",
			`yaml: line 1: mapping key "b" already defined at line 1; line 2: mapping key "d" already defined at line 2`},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parse([]byte(tc.file))
			assert.ErrorContains(t, err, tc.want)
			assert.Nil(t, got)
		})
	}
}

func TestCheckVersion(t *testing.T) {
	for name, tc := range map[string]struct {
		file string
		want string // empty when the version is accepted
	}{
		"version 1":                  {"version: 1\n", ""},
		"version 1 in JSON":          {`{"version": 1}`, ""},
		"no version":                 {"session: {}\n", `version is missing: add "version: 1" to the file`},
		"an empty version":           {"version:\n", `version is missing: add "version: 1" to the file`},
		"a newer version":            {"version: 2\n", "version is 2, and this service reads files of version 1 only"},
		"version 0":                  {"version: 0\n", "version is 0, and this service reads files of version 1 only"},
		"a newer version's new keys": {"version: 2\nnew_section: {a: 1}\n", "version is 2, and this service reads files of version 1 only"},
		"a string":                   {`version: "1"`, "version: want a whole number, got a string"},
		"a version like a release's": {"version: 1.2\n", "version: want a whole number, got 1.2"},
	} {
		t.Run(name, func(t *testing.T) {
			file, err := parse([]byte(tc.file))
			require.NoError(t, err)
			err = checkVersion(file)
			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tc.want)
		})
	}
}
