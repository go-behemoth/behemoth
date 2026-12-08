package engine_test

import (
	"log/slog"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bootWarnings boots core with cfg and returns the Warn lines Boot wrote.
func bootWarnings(t *testing.T, cfg core.RateLimitConfig) []telemetrytest.LogEntry {
	t.Helper()
	tel, rec := telemetrytest.New()
	_, err := boot(t, t.Context(), engine.BootConfig{RateLimit: cfg, Telemetry: tel})
	require.NoError(t, err)
	var warnings []telemetrytest.LogEntry
	for _, e := range rec.Logger.At(slog.LevelWarn) {
		if e.Fields[telemetry.FieldComponent] == "boot" {
			warnings = append(warnings, e)
		}
	}
	return warnings
}

// Boot warns on every start while RateLimitConfig.Timeout is unset, and
// setting it, even to the default, removes the warning. Boot also names the
// rules the configuration turned off or set to fail open, and says so when
// every rule without a mode of its own fails open.
func TestBootWarnsAboutWeakenedRateLimits(t *testing.T) {
	unset := bootWarnings(t, core.RateLimitConfig{})
	require.Len(t, unset, 1)
	assert.Contains(t, unset[0].Message, "RateLimitConfig.Timeout is not set")
	assert.Equal(t, "500ms", unset[0].Fields["default"])

	assert.Empty(t, bootWarnings(t, core.RateLimitConfig{Timeout: core.DefaultRateLimitTimeout}))

	weakened := bootWarnings(t, core.RateLimitConfig{
		FailureMode: core.FailOpen,
		Timeout:     time.Second,
		Rules: map[string]core.RuleConfig{
			engine.RuleSignInAddress:       {FailureMode: core.FailOpen},
			engine.RuleSignUpAddress:       {Disabled: true},
			engine.RuleSessionTokenAddress: {FailureMode: core.FailClosed},
		},
	})
	require.Len(t, weakened, 1)
	assert.Equal(t, "fail_open", weakened[0].Fields["failure_mode"])
	assert.Equal(t, []string{engine.RuleSignInAddress}, weakened[0].Fields["fail_open"])
	assert.Equal(t, []string{engine.RuleSignUpAddress}, weakened[0].Fields["disabled"])
}

// Boot fails on a rate-limit setting it can't apply, so that a typo is
// found at start and not by the first request a rule covers.
func TestBootRefusesRateLimitSettingsItCantApply(t *testing.T) {
	for name, cfg := range map[string]core.RateLimitConfig{
		"a misspelled mode":            {FailureMode: "fail_closd"},
		"a misspelled mode for a rule": {Rules: map[string]core.RuleConfig{engine.RuleSignInAddress: {FailureMode: "closed"}}},
		"a negative timeout":           {Timeout: -time.Second},
		"a rule nobody declared":       {Rules: map[string]core.RuleConfig{"core.signin.route": {Disabled: true}}},
		"a limit without a window":     {Rules: map[string]core.RuleConfig{engine.RuleSignInAddress: {Limit: core.Limit{Max: 3}}}},
	} {
		_, err := boot(t, t.Context(), engine.BootConfig{RateLimit: cfg})
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%s: %v", name, err)
	}
}
