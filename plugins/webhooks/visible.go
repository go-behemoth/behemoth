package webhooks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"

	"github.com/go-behemoth/behemoth"
)

// visiblePayload is what a receiver sees of a payload.
type visiblePayload struct {
	payload behemoth.M
	// redacted names what was left out, sorted: "password", or
	// "metadata.items[0].token" for one inside another value. It is never
	// nil, so that the JSON is always a list.
	redacted []string
	// partial holds the payload's own keys that something was left out of,
	// or that were left out as a whole.
	partial map[string]bool
}

// visible returns payload without the values whose key matches redacts, at
// any depth. It leaves payload as it is.
//
// Each value goes through JSON first, so the keys that are checked are the
// ones the receiver would see, whatever type the value has: a struct, a map
// of strings, or a type that writes its own JSON. A value that can't be
// written as JSON is an error, which names its key and not the value.
func visible(payload behemoth.M, redacts func(key string) bool) (visiblePayload, error) {
	v := visiblePayload{payload: make(behemoth.M, len(payload)), redacted: []string{}, partial: map[string]bool{}}
	for key, value := range payload {
		if redacts(key) {
			v.redacted = append(v.redacted, key)
			v.partial[key] = true
			continue
		}
		plain, err := plainJSON(value)
		if err != nil {
			return visiblePayload{}, fmt.Errorf("the payload's %q can't be written as JSON", key)
		}
		before := len(v.redacted)
		v.strip(plain, key, redacts)
		if len(v.redacted) > before {
			v.partial[key] = true
		}
		v.payload[key] = plain
	}
	slices.Sort(v.redacted)
	return v, nil
}

// strip removes the matching keys from the maps in value, which plainJSON
// returned, and records them. path is where value is in the payload.
func (v *visiblePayload) strip(value any, path string, redacts func(key string) bool) {
	switch value := value.(type) {
	case map[string]any:
		for key, inner := range value {
			at := path + "." + key
			if redacts(key) {
				delete(value, key)
				v.redacted = append(v.redacted, at)
				continue
			}
			v.strip(inner, at, redacts)
		}
	case []any:
		for i, inner := range value {
			v.strip(inner, path+"["+strconv.Itoa(i)+"]", redacts)
		}
	}
}

// plainJSON returns value as decoded JSON: maps with string keys, lists,
// strings, booleans, nil, and numbers in the digits they were written with.
func plainJSON(value any) (any, error) {
	b, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.UseNumber()
	var plain any
	err = decoder.Decode(&plain)
	return plain, err
}
