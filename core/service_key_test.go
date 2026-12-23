package core_test

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth/core"
	"github.com/stretchr/testify/assert"
)

// A service key is told from a session token by its prefix and its length.
// Deployed keys depend on both, so the test spells them out.
func TestIsServiceKey(t *testing.T) {
	digits := strings.Repeat("0a", 32)
	assert.True(t, core.IsServiceKey("bhsvc_"+digits))
	for name, value := range map[string]string{
		"empty":                                  "",
		"the prefix alone":                       "bhsvc_",
		"one character short":                    "bhsvc_" + digits[1:],
		"one character long":                     "bhsvc_" + digits + "0",
		"another prefix":                         "whsec_" + digits,
		"the prefix in capitals":                 "BHSVC_" + digits,
		"the length alone":                       strings.Repeat("b", 70),
		"a session token":                        base64.RawURLEncoding.EncodeToString(make([]byte, 32)),
		"a session token that starts like a key": "bhsvc_" + strings.Repeat("x", 37),
	} {
		assert.False(t, core.IsServiceKey(value), name)
	}
}
