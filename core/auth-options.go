package core

import (
	"fmt"
	"time"

	"github.com/go-behemoth/behemoth"
)

// type JWTConfig struct {
// 	Secret        string
// 	Expiry        time.Duration
// 	SigningMethod jwt.SigningMethod
// 	Claims        jwt.Claims
// }

// Defaults of SessionConfig, applied by SessionConfig.WithDefaults to the
// fields left at zero.
const (
	DefaultSessionExpiresIn        = 7 * 24 * time.Hour
	DefaultSessionPendingExpiresIn = 10 * time.Minute
	// DefaultFreshAge is how long a session counts as fresh.
	DefaultFreshAge = 15 * time.Minute
	// DefaultUnversionedCacheTTL is how long a session stays in a session
	// cache that can't order its writes.
	DefaultUnversionedCacheTTL = time.Minute
	// DefaultVersionedCacheTTL is how long a copy of an active or pending
	// session stays in a session cache that orders its writes.
	DefaultVersionedCacheTTL = 5 * time.Minute
	// DefaultSessionCacheTimeout is how long a method of the session manager
	// waits for the session cache to answer.
	DefaultSessionCacheTimeout = 500 * time.Millisecond
)

// SessionConfig configures the session manager. The zero value works: a
// field left at zero takes the default named on it (WithDefaults), or means
// what its comment says zero means. A configuration file can hold it as a
// section.
//
// How the session token travels over HTTP, and the session cookie, are the
// token carrier's settings (httpapi.RouterConfig.Carrier).
type SessionConfig struct {
	// ExpiresIn is how long an active session lasts. Default 7 days.
	ExpiresIn time.Duration `config:"expires_in"`
	// PendingExpiresIn is how long a session that waits for a second factor
	// lasts. Default 10 minutes.
	PendingExpiresIn time.Duration `config:"pending_expires_in"`
	// UpdateAge turns the rolling expiration on: a session in use is
	// extended by ExpiresIn once less than UpdateAge is left of it. Zero,
	// the default, means a session is not extended and ends ExpiresIn after
	// its sign-in. It has no other default on purpose: a value that is not
	// smaller than ExpiresIn extends the session, with a write, on every
	// request.
	//
	// "In use" means a request that carries the session's token: the
	// authenticator extends the session there (Authenticator, Touch). With
	// a cookie delivery that response sets the cookie again, so that it
	// expires with the extended session.
	UpdateAge time.Duration `config:"update_age"`
	// FreshAge is how long after a sign-in a session counts as fresh
	// (SessionManager.IsFresh). Default DefaultFreshAge, 15 minutes.
	FreshAge time.Duration `config:"fresh_age"`
	// MaxConcurrent limits the sessions a user can use at once: active ones
	// that have not expired. A session that waits for a second factor does
	// not count. Zero, the default, means no limit.
	MaxConcurrent int `config:"max_concurrent"`
	// EvictOldestOnLimit decides what happens at the limit: true ends the
	// user's oldest active session to make room, false refuses the new
	// session. A sign-in whose session waits for a second factor makes room
	// only once the second factor has passed (SessionManager.Promote).
	// Without eviction it is refused at once.
	EvictOldestOnLimit bool `config:"evict_oldest_on_limit"`
	// UnversionedCacheTTL is how long a session stays in the session cache
	// (BootConfig.KV) when the key-value storage can't order its writes:
	// it doesn't implement VersionedCache. A revoke that races a cache
	// write can leave the session valid from such a cache for this long.
	// Default DefaultUnversionedCacheTTL, one minute. With a storage that
	// implements VersionedCache, such as the Redis adapter,
	// VersionedCacheTTL applies instead.
	UnversionedCacheTTL time.Duration `config:"unversioned_cache_ttl"`
	// VersionedCacheTTL is how long a copy of an active or pending session
	// stays in the session cache when the key-value storage orders its
	// writes: it implements VersionedCache, as the Redis adapter does. A
	// session in use is read from the database once per VersionedCacheTTL,
	// and a revoke whose cache write failed leaves the session valid from
	// the cache for this long at most. Default DefaultVersionedCacheTTL, 5
	// minutes. A revoked copy and the gone value of a deleted session keep
	// their own lifetimes, so that they outlive every older copy. See
	// ADR-0014.
	VersionedCacheTTL time.Duration `config:"versioned_cache_ttl"`
	// CacheFailureMode decides what a revoke and the deletion of a user
	// report when they can't write the session cache. Another replica may
	// then still read the active copy of a session from the cache.
	//
	//   - FailClosed, the default, returns an unavailable error of code
	//     errs.CodeServerBusy, a 503 over HTTP. Revoke and RevokeAllForUser
	//     have revoked the rows by then, and calling them again writes the
	//     cache again. Store.DeleteUser has deleted nothing, and calling it
	//     again deletes the user.
	//   - FailOpen logs the failure and returns nil. The rows are revoked,
	//     or deleted with their user. The active copy can validate the
	//     session for up to VersionedCacheTTL, or UnversionedCacheTTL, and
	//     Boot warns on every start.
	//
	// Validate refuses any other value. See ADR-0014 and ADR-0023.
	CacheFailureMode FailureMode `config:"cache_failure_mode"`
	// CacheTimeout is how long a method of the session manager waits for the
	// session cache (BootConfig.KV) to answer. After it, a lookup reads the
	// database. A write counts as failed, and CacheFailureMode decides what a
	// revoke or a user's deletion reports. A method that calls the cache
	// several times, such as RevokeAllForUser, stops calling it after one
	// timeout. Default DefaultSessionCacheTimeout, half a second.
	CacheTimeout time.Duration `config:"cache_timeout"`
	// SecondaryStorage does nothing. The session cache is the key-value
	// storage in BootConfig.KV.
	SecondaryStorage behemoth.KeyValueStorage `config:"-"`
	// CaptureIPAndAgent records the client's IP address and user agent on
	// each session. False, the default, records neither.
	CaptureIPAndAgent bool `config:"capture_ip_and_agent"`
}

// WithDefaults returns c with every field left at zero set to its default.
// The session manager applies it, so a SessionConfig read anywhere else may
// still hold zeros.
func (c SessionConfig) WithDefaults() SessionConfig {
	if c.ExpiresIn == 0 {
		c.ExpiresIn = DefaultSessionExpiresIn
	}
	if c.PendingExpiresIn == 0 {
		c.PendingExpiresIn = DefaultSessionPendingExpiresIn
	}
	if c.FreshAge == 0 {
		c.FreshAge = DefaultFreshAge
	}
	if c.UnversionedCacheTTL == 0 {
		c.UnversionedCacheTTL = DefaultUnversionedCacheTTL
	}
	if c.VersionedCacheTTL == 0 {
		c.VersionedCacheTTL = DefaultVersionedCacheTTL
	}
	if c.CacheFailureMode == "" {
		c.CacheFailureMode = FailClosed
	}
	if c.CacheTimeout == 0 {
		c.CacheTimeout = DefaultSessionCacheTimeout
	}
	return c
}

// Validate reports a setting no default can repair: a negative duration,
// or a CacheFailureMode other than FailClosed and FailOpen. Boot calls it. A
// zero field is not an error; it takes its default.
func (c SessionConfig) Validate() error {
	for name, d := range map[string]time.Duration{
		"ExpiresIn": c.ExpiresIn, "PendingExpiresIn": c.PendingExpiresIn, "UpdateAge": c.UpdateAge, "FreshAge": c.FreshAge,
		"UnversionedCacheTTL": c.UnversionedCacheTTL, "VersionedCacheTTL": c.VersionedCacheTTL, "CacheTimeout": c.CacheTimeout,
	} {
		if d < 0 {
			return fmt.Errorf("SessionConfig.%s is negative: %s", name, d)
		}
	}
	switch c.CacheFailureMode {
	case "", FailClosed, FailOpen:
		return nil
	}
	return fmt.Errorf("SessionConfig.CacheFailureMode is %q; use %q or %q", c.CacheFailureMode, FailClosed, FailOpen)
}
