package pathparam

import (
	"maps"
	"testing"
)

func TestDecode(t *testing.T) {
	type values = map[string]string
	for _, tc := range []struct {
		name, pattern string
		rawPaths      []string
		params, want  values
	}{
		{"as sent", "/users/{id}", []string{"/users/ada%40example.com"}, values{"id": "ada%40example.com"}, values{"id": "ada@example.com"}},
		{"already decoded", "/users/{id}", []string{"/users/a%2Cb%2540"}, values{"id": "a,b%40"}, values{"id": "a,b%40"}},
		{"decoded once only", "/users/{id}", []string{"/users/a%2Cb%2540"}, values{"id": "a%2Cb%2540"}, values{"id": "a,b%40"}},
		{"no undecoded path", "/users/{id}", []string{""}, values{"id": "%40"}, values{"id": "%40"}},
		{"none given", "/users/{id}", nil, values{"id": "%40"}, values{"id": "%40"}},
		{"several parameters", "/orgs/{org}/users/{id}", []string{"/orgs/a%2Fb/users/%40"}, values{"org": "a%2Fb", "id": "%40"}, values{"org": "a/b", "id": "@"}},
		{"two in one segment", "/{a}-{b}", []string{"/%40-%2C"}, values{"a": "%40", "b": "%2C"}, values{"a": "@", "b": ","}},
		{"the second form", "/users/{id}", []string{"/users/%40/", "/users/%40"}, values{"id": "%40"}, values{"id": "@"}},
		{"two forms that both match", "/users/{id}", []string{"/users/%2540", "/users/%2540"}, values{"id": "%2540"}, values{"id": "%40"}},
		{"a parameter of another route", "/users/{id}", []string{"/users/%40"}, values{"id": "%40", "org": "%40"}, values{"id": "@", "org": "%40"}},
		{"a parameter that is missing", "/users/{id}", []string{"/users/%40"}, values{"other": "%40"}, values{"other": "%40"}},
		{"a value with a parameter's syntax", "/{a}/{b}", []string{"/{b}/%40"}, values{"a": "{b}", "b": "%40"}, values{"a": "{b}", "b": "@"}},
		{"a value with the syntax of a replacement", "/{a}/{b}", []string{"/$1/%40"}, values{"a": "$1", "b": "%40"}, values{"a": "$1", "b": "@"}},
		{"a broken escape next to a good one", "/{a}/{b}", []string{"/%zz/%40"}, values{"a": "%zz", "b": "%40"}, values{"a": "%zz", "b": "@"}},
		{"no parameters", "/users", []string{"/users"}, values{}, values{}},
	} {
		got := maps.Clone(tc.params)
		Decode(tc.pattern, got, tc.rawPaths...)
		if !maps.Equal(got, tc.want) {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
