package telemetry

import (
	"strings"

	"github.com/go-behemoth/behemoth"
)

// Redacted replaces the value of a redacted log field.
const Redacted = "[REDACTED]"

// redactedKeys are the field keys whose values never reach a log backend.
// A key matches when, lowercased, it equals one of these or ends with it:
// "password", "newPassword" and "refresh_token" match, "tokenID" does not.
var redactedKeys = []string{"password", "token", "secret", "hash", "cookie", "authorization"}

// emailKey is redacted unless WithEmailsInLogs is set. Logs carry user IDs
// by default; the audit log is where an email is recorded.
const emailKey = "email"

type redactor struct {
	keys []string
}

func newRedactor(o options) redactor {
	keys := append([]string{}, redactedKeys...)
	if !o.allowEmails {
		keys = append(keys, emailKey)
	}
	for _, k := range o.extraKeys {
		if k != "" {
			keys = append(keys, strings.ToLower(k))
		}
	}
	return redactor{keys: keys}
}

func (r redactor) matches(key string) bool {
	key = strings.ToLower(key)
	for _, k := range r.keys {
		if strings.HasSuffix(key, k) {
			return true
		}
	}
	return false
}

// redact returns a copy of fields with the value of every matching key
// replaced by Redacted. Maps and lists inside fields are copied and redacted
// the same way (redactValue). The caller's map is not changed. Matching is by
// key only: a secret placed in a message or under an unrelated key is not
// detected.
func (r redactor) redact(fields behemoth.M) behemoth.M {
	if fields == nil {
		return nil
	}
	out := make(behemoth.M, len(fields))
	for k, v := range fields {
		switch {
		case r.matches(k):
			out[k] = Redacted
		default:
			out[k] = r.redactValue(v)
		}
	}
	return out
}

// redactValue returns a redacted copy of a value that can hold fields of its
// own. It looks into the types that decoded JSON and Behemoth's own code
// have: a behemoth.M, a map[string]any, and lists of them or of any value. A
// value of any other type, such as a struct or a map[string]string, is
// returned as it is.
func (r redactor) redactValue(v any) any {
	switch v := v.(type) {
	case behemoth.M:
		return r.redact(v)
	case map[string]any:
		return map[string]any(r.redact(v))
	case []any:
		return redactList(v, r.redactValue)
	case []behemoth.M:
		return redactList(v, r.redact)
	case []map[string]any:
		return redactList(v, func(m map[string]any) map[string]any { return r.redact(m) })
	}
	return v
}

// redactList returns a copy of list with redact applied to each element. A
// nil list stays nil.
func redactList[T any](list []T, redact func(T) T) []T {
	if list == nil {
		return nil
	}
	out := make([]T, len(list))
	for i, v := range list {
		out[i] = redact(v)
	}
	return out
}

// Redact returns a copy of fields as a Logger built by New with opts would
// pass them to its backend. It is for code that writes fields somewhere
// other than a Logger and wants the same rules.
func Redact(fields behemoth.M, opts ...Option) behemoth.M {
	return redactorFor(opts).redact(fields)
}

// RedactsKey returns a function that reports whether [Redact] with opts
// replaces the value of a key. It is for code that treats such a value in
// another way, for example by leaving it out. With no opts, the function
// reports true for a key that is or ends with "email" too. It is safe for
// concurrent use.
func RedactsKey(opts ...Option) func(key string) bool {
	return redactorFor(opts).matches
}

func redactorFor(opts []Option) redactor {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	return newRedactor(o)
}
