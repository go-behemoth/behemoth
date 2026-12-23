package core_test

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth/auth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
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

// Validate finds the problems of a service's settings that need no key, and
// CheckPermissions those of its permissions.
func TestServiceConfigValidate(t *testing.T) {
	key := crypto.StaticSecretSource{}
	admin := []core.Permission{"note:delete"}
	for _, name := range []string{"orders", "order_service", "s3", "a", strings.Repeat("a", 64)} {
		assert.NoError(t, core.ServiceConfig{Key: key, Permissions: admin}.Validate(name), name)
	}
	const badName = "a service's name is lowercase snake case of at most 64 characters"
	for _, name := range []string{"", "Orders", "order-service", "order service", "orders\n", "_orders", "orders_", "order__service", "3s", "zamówienia", strings.Repeat("a", 65)} {
		assert.ErrorContains(t, core.ServiceConfig{Key: key, Permissions: admin}.Validate(name), badName, "%q", name)
	}
	assert.ErrorContains(t, core.ServiceConfig{Permissions: admin}.Validate("orders"), "Key is not set")
	assert.ErrorContains(t, core.ServiceConfig{Key: key}.Validate("orders"), "Permissions is empty")
}

func TestServiceConfigCheckPermissions(t *testing.T) {
	declared := auth.NewDefaultPermissionCatalog()
	for name, kind := range map[core.Permission]core.PermissionKind{"note:delete": core.PermissionAdmin, "note:read": core.PermissionSelf} {
		assert.NoError(t, declared.Declare(core.PermissionDef{Name: name, Kind: kind, Description: "notes", Owner: "notes"}))
	}
	check := func(permissions ...core.Permission) error {
		return core.ServiceConfig{Permissions: permissions}.CheckPermissions(declared)
	}
	assert.NoError(t, check("note:delete"))
	assert.ErrorContains(t, check("note:delete", "note:purge"), `"note:purge", which no plugin in use declares`)
	assert.ErrorContains(t, check("note:delete", "note:read"), `"note:read", a self-service permission`)
}
