package core

import (
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/go-behemoth/behemoth/crypto"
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

// ServiceConfig describes a service that may call Behemoth as itself, such as
// an order service of the same company. engine.BootConfig.Services holds one
// for each service, under the service's name. A configuration file can hold
// them as a section:
//
//	orders:
//	  key: {dir: /run/secrets/orders}
//	  permissions: ["user:set_password"]
//
// Its key comes from a crypto.SecretSource, so config.Decode needs a
// config.With for that interface, such as secretsource.Decode.
type ServiceConfig struct {
	// Key is the source of the service's key: ServiceKeyPrefix and 64
	// lowercase hex characters, which "behemoth secret generate -service"
	// prints. Every version that the source holds is accepted, whichever is
	// current, so a service can change to a new key while the old one still
	// works. Boot loads the source, and follows one that reports changes (a
	// crypto.WatchableSecretSource, such as a secretsource.Dir) until
	// Instance.Close. The keys of any other source change with a restart.
	// Required.
	Key crypto.SecretSource `config:"key"`

	// Permissions lists what the service may do, by the names of the admin
	// permissions that core and the plugins declare, such as
	// "user:set_password". The service is refused everything else. At least
	// one is required. A self-service permission is refused, since a service
	// has no account for it to act on.
	Permissions []Permission `config:"permissions"`
}

// maxServiceNameLength is the most characters that a service's name may have.
const maxServiceNameLength = 64

// serviceName matches the name of a service: lowercase snake case. The audit
// log records it as the actor's ID.
var serviceName = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)

// Validate reports the first problem of the service called name that can be
// found without loading its key: a name that isn't lowercase snake case of at
// most 64 characters, no Key, or no permission. CheckPermissions checks the
// permissions themselves.
func (c ServiceConfig) Validate(name string) error {
	switch {
	case len(name) > maxServiceNameLength || !serviceName.MatchString(name):
		return fmt.Errorf("a service's name is lowercase snake case of at most %d characters, such as order_service", maxServiceNameLength)
	case c.Key == nil:
		return errors.New("Key is not set: name the place of the service's key, such as {dir: /run/secrets/orders}")
	case len(c.Permissions) == 0:
		return errors.New("Permissions is empty: list the admin permissions that the service needs, since it may do nothing else")
	}
	return nil
}

// CheckPermissions reports the first of c's permissions that a service can't
// have: one that declared lacks, or a self-service one. declared is the
// catalog that engine.Prepare filled.
func (c ServiceConfig) CheckPermissions(declared PermissionCatalog) error {
	for _, p := range c.Permissions {
		def, ok := declared.Lookup(p)
		switch {
		case !ok:
			return fmt.Errorf("Permissions names %q, which no plugin in use declares", p)
		case def.Kind != PermissionAdmin:
			return fmt.Errorf("Permissions names %q, a self-service permission: a service has no account for it to act on, so list admin permissions only", p)
		}
	}
	return nil
}
