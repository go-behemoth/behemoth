// Package pathparam decodes the path parameters that a router read from an
// undecoded path. The chi and echo adapters use it, since those routers match
// a request's URL.RawPath when it is set and hand out what they find there.
package pathparam

import (
	"net/url"
	"regexp"
)

var param = regexp.MustCompile(`\{(\w+)\}`)

// Decode decodes the parameters of a route in params, in place, when the
// router read them from an undecoded path. pattern is the route's path, with
// its parameters as {name}. rawPaths are the undecoded forms of the part of
// the request's path that pattern matched. Other entries of params are left
// alone.
//
// The router may have matched the decoded path even when URL.RawPath is set,
// because of a setting or a middleware. Its values are then decoded already,
// and decoding them again can change them: "%2540" means the text "%40", which
// a second decoding turns into "@". So Decode puts the values into pattern,
// and decodes them only when the result is one of rawPaths. The values are
// then still the text that the client sent.
func Decode(pattern string, params map[string]string, rawPaths ...string) {
	matched := param.ReplaceAllStringFunc(pattern, func(p string) string { return params[p[1:len(p)-1]] })
	for _, raw := range rawPaths {
		if raw == "" || raw != matched {
			continue
		}
		for _, name := range param.FindAllStringSubmatch(pattern, -1) {
			if decoded, err := url.PathUnescape(params[name[1]]); err == nil {
				params[name[1]] = decoded
			}
		}
		return
	}
}
