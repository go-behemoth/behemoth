package engine_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errNoStorage is what idleKV and idleVersionedKV return. Boot doesn't call
// them, so no test sees it.
var errNoStorage = errors.New("no storage behind this key-value store")

// idleKV is a key-value storage without versions. Boot only needs one to be
// set.
type idleKV struct{}

func (idleKV) Get(context.Context, string) (string, error)    { return "", errNoStorage }
func (idleKV) Set(context.Context, string, string, int) error { return errNoStorage }
func (idleKV) Delete(context.Context, string) error           { return errNoStorage }

// idleVersionedKV is an idleKV that implements core.VersionedCache, as the
// Redis adapter does.
type idleVersionedKV struct{ idleKV }

func (idleVersionedKV) SetIfNewer(context.Context, string, string, int64, time.Duration) (bool, error) {
	return false, errNoStorage
}

func (idleVersionedKV) GetVersioned(context.Context, string) (string, int64, error) {
	return "", 0, errNoStorage
}

// Boot warns on every start while a revoke whose session cache write fails
// succeeds (SessionConfig.CacheFailureMode set to core.FailOpen). The
// warning's "cache_ttl" field gives the longest a revoked session can stay
// valid: the versioned cap with a storage that has versions, and the
// unversioned one without. Without a key-value storage there is no cache,
// so Boot says nothing.
func TestBootWarnsWhenARevokeIgnoresAFailedCacheWrite(t *testing.T) {
	const head = "SessionConfig.CacheFailureMode is fail_open"
	for name, tc := range map[string]struct {
		kv      behemoth.KeyValueStorage
		session core.SessionConfig
		want    string // the warning's cache_ttl; empty = no warning
	}{
		"fail open with versions":     {idleVersionedKV{}, core.SessionConfig{CacheFailureMode: core.FailOpen}, "5m0s"},
		"fail open without versions":  {idleKV{}, core.SessionConfig{CacheFailureMode: core.FailOpen}, "1m0s"},
		"a chosen versioned cap":      {idleVersionedKV{}, core.SessionConfig{CacheFailureMode: core.FailOpen, VersionedCacheTTL: 30 * time.Second}, "30s"},
		"a chosen unversioned cap":    {idleKV{}, core.SessionConfig{CacheFailureMode: core.FailOpen, UnversionedCacheTTL: 20 * time.Second}, "20s"},
		"fail open without a storage": {nil, core.SessionConfig{CacheFailureMode: core.FailOpen}, ""},
		"fail closed":                 {idleVersionedKV{}, core.SessionConfig{CacheFailureMode: core.FailClosed}, ""},
		"the default":                 {idleKV{}, core.SessionConfig{}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := engine.BootConfig{
				KV:        tc.kv,
				RateLimit: core.RateLimitConfig{Timeout: core.DefaultRateLimitTimeout},
				Session:   tc.session,
			}
			var got []string // the cache_ttl of each warning about the mode
			for _, w := range bootWarnings(t, cfg) {
				if strings.HasPrefix(w.Message, head) {
					got = append(got, w.Fields["cache_ttl"].(string))
				}
			}
			if tc.want == "" {
				assert.Empty(t, got)
				return
			}
			assert.Equal(t, []string{tc.want}, got)
		})
	}
}

// Boot fails on a session cache setting it can't apply, so that a typo is
// found at start and not by the first revoke.
func TestBootRefusesSessionCacheSettingsItCantApply(t *testing.T) {
	for name, cfg := range map[string]core.SessionConfig{
		"a misspelled mode":    {CacheFailureMode: "fail_opn"},
		"a negative cap":       {VersionedCacheTTL: -time.Second},
		"a negative plain cap": {UnversionedCacheTTL: -time.Second},
	} {
		_, err := boot(t, t.Context(), engine.BootConfig{Session: cfg})
		require.Error(t, err, name)
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%s: %v", name, err)
	}
}
