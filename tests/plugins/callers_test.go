package plugins_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/identity"
	"github.com/go-behemoth/behemoth/models"
)

// actingFor returns ctx with a caller that acts for the user with userID:
// test code that runs a self-service flow for a user, as a job would. An
// empty userID returns ctx as it is, an anonymous caller.
func actingFor(ctx context.Context, userID string) context.Context {
	if userID == "" {
		return ctx
	}
	return identity.WithCaller(ctx, identity.System("test").For(userID))
}

// asAdmin returns ctx with a system caller, which holds every admin
// permission: test code that runs an admin operation, as a job would.
func asAdmin(ctx context.Context) context.Context {
	return identity.WithCaller(ctx, identity.System("test-admin"))
}

// presenting returns ctx with the caller the authenticator makes of the
// session token raw, as a transport would put it on the context: signed in
// for a live session, anonymous with the reason otherwise.
func presenting(ctx context.Context, ac *core.AuthContext, raw string) context.Context {
	caller, _ := ac.Authenticator.Authenticate(ctx, &core.Credential{Kind: core.CredentialSession, Value: raw}, identity.Peer{Transport: "test"})
	return identity.WithCaller(ctx, caller)
}

// presentingStale is presenting for a session that is still valid and no
// longer fresh: it moves the last sign-in of raw's session back past
// core.DefaultFreshAge first. A test that waits out a short FreshAge
// instead fails on a slow machine, where a session it needs fresh is stale
// before its request arrives.
func presentingStale(t *testing.T, ctx context.Context, ac *core.AuthContext, raw string) context.Context {
	t.Helper()
	session, err := ac.SessionManager.Validate(ctx, raw)
	require.NoError(t, err)
	_, err = ac.Store.UpdateSessionAt(ctx, session.ID, session.Version, behemoth.M{
		models.SessionFreshAt: ac.Store.Now().Add(-core.DefaultFreshAge - time.Minute),
	})
	require.NoError(t, err)
	session, err = ac.SessionManager.Validate(ctx, raw)
	require.NoError(t, err, "the session is still valid")
	require.False(t, ac.SessionManager.IsFresh(session))
	return presenting(ctx, ac, raw)
}
