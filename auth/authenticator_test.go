package auth

import (
	"context"
	"testing"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/identity"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noSessions is a session manager for calls that must not look up a session.
// Every method panics.
type noSessions struct{ core.SessionManager }

// A service key makes the caller its service, a key of no service makes it
// anonymous, and neither looks up a session.
func TestAuthenticateServiceKey(t *testing.T) {
	services := NewServiceKeys()
	require.NoError(t, services.Set("orders", []core.Permission{permAdmin}, []string{testKey("a")}))
	peer := identity.Peer{Transport: "http", IPAddress: "203.0.113.7"}

	tel, recorder := telemetrytest.New()
	a := NewAuthenticator(noSessions{}, services, tel)
	caller, outcome := a.Authenticate(context.Background(), &core.Credential{Kind: core.CredentialService, Value: testKey("a")}, peer)
	assert.Equal(t, identity.Principal{Type: identity.PrincipalService, ID: "orders"}, caller.Principal())
	assert.True(t, caller.Holds(string(permAdmin), true))
	assert.Equal(t, peer, caller.Peer())
	assert.NoError(t, caller.AuthError())
	assert.Zero(t, outcome)
	assert.Zero(t, recorder.Metrics.Count(telemetry.MetricServiceKeyRefused, nil))

	for name, a := range map[string]*DefaultAuthenticator{
		"a key of no service": a,
		"no services":         NewAuthenticator(noSessions{}, nil, tel),
	} {
		t.Run(name, func(t *testing.T) {
			before := recorder.Metrics.Count(telemetry.MetricServiceKeyRefused, nil)
			caller, outcome := a.Authenticate(context.Background(), &core.Credential{Kind: core.CredentialService, Value: testKey("b")}, peer)
			assert.True(t, caller.IsAnonymous())
			assert.Equal(t, peer, caller.Peer())
			assert.True(t, errs.IsCategory(caller.AuthError(), errs.CategoryUnauthorized), "%v", caller.AuthError())
			assert.True(t, errs.IsCode(caller.AuthError(), errs.CodeServiceKeyInvalid), "%v", caller.AuthError())
			assert.NotContains(t, caller.AuthError().Error(), testKey("b"))
			assert.Zero(t, outcome, "no session has ended, so a cookie next to the key stays")
			assert.Equal(t, before+1, recorder.Metrics.Count(telemetry.MetricServiceKeyRefused, nil))
			assert.Empty(t, recorder.Logger.Entries(), "anyone can send a wrong key, so it isn't logged")
		})
	}
}

// A transport that takes a service key for a session token gets a refusal.
// The key isn't looked up as a session, and the caller isn't the service.
func TestAuthenticateNeverTakesAServiceKeyForASession(t *testing.T) {
	services := NewServiceKeys()
	require.NoError(t, services.Set("orders", []core.Permission{permAdmin}, []string{testKey("a")}))
	a := NewAuthenticator(noSessions{}, services, nil)
	for name, cred := range map[string]core.Credential{
		"a service key as a session": {Kind: core.CredentialSession, Value: testKey("a")},
		"an unknown kind":            {Kind: "other", Value: "r8_token"},
	} {
		caller, outcome := a.Authenticate(context.Background(), &cred, identity.Peer{})
		assert.True(t, caller.IsAnonymous(), name)
		assert.True(t, errs.IsCode(caller.AuthError(), errs.CodeSessionInvalid), "%s: %v", name, caller.AuthError())
		assert.Zero(t, outcome, name)
	}
}
