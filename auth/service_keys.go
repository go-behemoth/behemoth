package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
)

// ServiceKeys holds the keys of the services that may call Behemoth, with the
// permissions of each service. It keeps the SHA-256 digest of a key and never
// the key itself. [DefaultAuthenticator] looks up the key of a call in it.
//
// It is safe for concurrent use: Set can replace the keys of a service while
// calls are authenticated.
type ServiceKeys struct {
	mu       sync.RWMutex
	byDigest map[[sha256.Size]byte]service
}

// service is what a key stands for: the service's name, and the names of the
// admin permissions that it holds.
type service struct {
	name        string
	permissions []string
}

// NewServiceKeys returns a set that holds no key.
func NewServiceKeys() *ServiceKeys {
	return &ServiceKeys{byDigest: map[[sha256.Size]byte]service{}}
}

// Set gives the service called name the keys in keys and the admin
// permissions in permissions, in place of those it had. A call with any of
// the keys is a call of that service. More than one key lets a service change
// to a new key while the old one still works.
//
// It returns a configuration error, and changes nothing, in these cases:
//
//   - keys is empty
//   - a key isn't core.ServiceKeyPrefix and 64 lowercase hex characters
//   - another service has one of the keys
//
// The error names the services and never holds a key. Set doesn't check that
// the permissions are declared.
//
// changed reports whether the keys or the permissions differ from those that
// the service had. A watch that polls calls Set with the same keys again and
// again.
func (k *ServiceKeys) Set(name string, permissions []core.Permission, keys []string) (changed bool, err error) {
	const op = "ServiceKeys.Set"
	if len(keys) == 0 {
		return false, errs.NewConfigurationError(op, fmt.Sprintf("service %q has no key", name), nil)
	}
	held := service{name: name, permissions: make([]string, len(permissions))}
	for i, p := range permissions {
		held.permissions[i] = string(p)
	}
	digests := make(map[[sha256.Size]byte]bool, len(keys))
	for _, key := range keys {
		if !wellFormedServiceKey(key) {
			return false, errs.NewConfigurationError(op, fmt.Sprintf("a key of service %q isn't %s and 64 lowercase hex characters", name, core.ServiceKeyPrefix), nil)
		}
		digests[sha256.Sum256([]byte(key))] = true
	}

	k.mu.Lock()
	defer k.mu.Unlock()
	for digest := range digests {
		other, ok := k.byDigest[digest]
		if ok && other.name != name {
			return false, errs.NewConfigurationError(op, fmt.Sprintf("services %q and %q have the same key", other.name, name), nil)
		}
		if !ok || !slices.Equal(other.permissions, held.permissions) {
			changed = true
		}
	}
	maps.DeleteFunc(k.byDigest, func(digest [sha256.Size]byte, s service) bool {
		if s.name != name {
			return false
		}
		if !digests[digest] {
			changed = true
		}
		return true
	})
	for digest := range digests {
		k.byDigest[digest] = held
	}
	return changed, nil
}

// lookup returns the service that has key. ok is false when no service has
// it, and always on a nil set.
//
// The map compares digests, so the time a lookup takes says nothing useful
// about a key. A plain hash is enough, because a key is 32 random bytes that
// nobody can guess.
func (k *ServiceKeys) lookup(key string) (s service, ok bool) {
	if k == nil {
		return service{}, false
	}
	digest := sha256.Sum256([]byte(key))
	k.mu.RLock()
	defer k.mu.RUnlock()
	s, ok = k.byDigest[digest]
	return s, ok
}

// wellFormedServiceKey reports whether key could have been generated as a
// service key: its form is right, and what follows the prefix is lowercase
// hex.
func wellFormedServiceKey(key string) bool {
	if !core.IsServiceKey(key) {
		return false
	}
	digits := strings.TrimPrefix(key, core.ServiceKeyPrefix)
	_, err := hex.DecodeString(digits)
	return err == nil && digits == strings.ToLower(digits)
}
