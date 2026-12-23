package core

import (
	"encoding/hex"
	"strings"
)

// ServiceKeyPrefix starts every service key, the credential that another
// service presents to call Behemoth as itself.
const ServiceKeyPrefix = "bhsvc_"

// serviceKeyLength is the length of a service key: ServiceKeyPrefix and 32
// random bytes in lowercase hex. Deployed keys depend on both, so neither
// changes. See ADR-0020.
var serviceKeyLength = len(ServiceKeyPrefix) + hex.EncodedLen(32)

// IsServiceKey reports whether value has the form of a service key: it starts
// with ServiceKeyPrefix and has 70 characters. It doesn't say whether a
// service has that key, which [Authenticator] checks.
//
// A transport calls it on a bearer value to choose the Kind of the
// [Credential]: CredentialService when it returns true, and CredentialSession
// otherwise. A session token has 43 characters, so it never has this form.
func IsServiceKey(value string) bool {
	return len(value) == serviceKeyLength && strings.HasPrefix(value, ServiceKeyPrefix)
}
