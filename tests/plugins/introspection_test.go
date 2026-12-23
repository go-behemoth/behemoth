package plugins_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/identity"
	"github.com/go-behemoth/behemoth/models"
)

// Tests of introspection: SessionIntrospector.Introspect, and its route.

var (
	ordersKey  = core.ServiceKeyPrefix + strings.Repeat("a", 64) // of the service that may introspect
	billingKey = core.ServiceKeyPrefix + strings.Repeat("b", 64) // of one that may do something else
)

func bootIntrospection(t *testing.T, session core.SessionConfig) *sessionApp {
	t.Helper()
	service := func(key string, permission core.Permission) core.ServiceConfig {
		return core.ServiceConfig{
			Key:         crypto.StaticSecretSource{Secrets: map[int]string{1: key}, Current: 1},
			Permissions: []core.Permission{permission},
		}
	}
	return bootSessionAppFor(t, session, map[string]core.ServiceConfig{
		"orders":  service(ordersKey, core.PermissionSessionIntrospect),
		"billing": service(billingKey, notePermission),
	}, notePlugin{})
}

// notePermission is an admin permission that notePlugin declares.
const notePermission core.Permission = "note:delete"

type notePlugin struct{}

func (notePlugin) Meta() core.PluginMeta            { return core.PluginMeta{Name: "note"} }
func (notePlugin) Version() string                  { return "1.0.0" }
func (notePlugin) Register(core.HookRegistry) error { return nil }
func (notePlugin) Init(*core.AuthContext) error     { return nil }
func (notePlugin) Declare(ic *core.PluginInitContext) error {
	return ic.Permissions.Declare(core.PermissionDef{Name: notePermission, Kind: core.PermissionAdmin, Description: "Delete any note"})
}

// as returns the context of a call that presents value.
func (a *sessionApp) as(kind core.CredentialKind, value string) context.Context {
	caller, _ := a.ac.Authenticator.Authenticate(a.t.Context(), &core.Credential{Kind: kind, Value: value}, identity.Peer{Transport: "test"})
	return identity.WithCaller(a.t.Context(), caller)
}

// An active session is found by its token and by its ID, with its user. A
// system caller may ask as well.
func TestIntrospectAnActiveSession(t *testing.T) {
	app := bootIntrospection(t, core.SessionConfig{})
	session, token := app.signIn(models.SessionActive)

	for name, req := range map[string]core.IntrospectionRequest{"by token": {Token: token}, "by ID": {SessionID: session.ID}} {
		for caller, ctx := range map[string]context.Context{"a service": app.as(core.CredentialService, ordersKey), "the system": asAdmin(t.Context())} {
			found, err := app.ac.SessionIntrospector.Introspect(ctx, req)
			require.NoError(t, err, "%s, %s", name, caller)
			assert.True(t, found.Active, "%s, %s", name, caller)
			assert.True(t, found.Fresh)
			assert.Equal(t, session.ID, found.Session.ID)
			assert.Equal(t, app.user.ID, found.Session.UserID)
			assert.Equal(t, []string{core.FactorEmail}, found.Session.Factors)
			assert.Equal(t, "ada@example.com", found.User.Email)
		}
	}
}

// A session that signs nobody in isn't active, however it is named, and the
// result holds nothing about it.
func TestIntrospectAnInactiveSession(t *testing.T) {
	app := bootIntrospection(t, core.SessionConfig{})
	ctx := app.as(core.CredentialService, ordersKey)
	update := func(session *models.Session, changes map[string]any) {
		t.Helper()
		_, err := app.ac.Store.UpdateSessionAt(t.Context(), session.ID, session.Version, changes)
		require.NoError(t, err)
	}

	revoked, revokedToken := app.signIn(models.SessionActive)
	require.NoError(t, app.ac.SessionManager.Revoke(t.Context(), revoked.ID, "test"))
	expired, expiredToken := app.signIn(models.SessionActive)
	update(expired, map[string]any{models.SessionExpiresAt: app.ac.Store.Now().Add(-time.Minute)})
	pending, pendingToken := app.signIn(models.SessionPending)
	// Its hash was made with a secret that is gone, so its token is refused.
	unknownKey, unknownKeyToken := app.signIn(models.SessionActive)
	update(unknownKey, map[string]any{models.SessionKeyVersion: 9})
	active, activeToken := app.signIn(models.SessionActive)

	for name, req := range map[string]core.IntrospectionRequest{
		"revoked, by token":     {Token: revokedToken},
		"revoked, by ID":        {SessionID: revoked.ID},
		"expired, by token":     {Token: expiredToken},
		"expired, by ID":        {SessionID: expired.ID},
		"pending, by token":     {Token: pendingToken},
		"pending, by ID":        {SessionID: pending.ID},
		"unknown key, by token": {Token: unknownKeyToken},
		"unknown key, by ID":    {SessionID: unknownKey.ID},
		"unknown token":         {Token: "no such token"},
		"unknown ID":            {SessionID: "no such ID"},
		"an ID with a NUL":      {SessionID: active.ID + "\x00"},
		"an ID as a token":      {Token: active.ID},
		"a token as an ID":      {SessionID: activeToken},
		"the service's own key": {Token: ordersKey},
		"invalid UTF-8":         {SessionID: "\xff"},
	} {
		found, err := app.ac.SessionIntrospector.Introspect(ctx, req)
		require.NoError(t, err, name)
		assert.Equal(t, &core.Introspection{}, found, name)
	}

	// The user is gone and the session's row is still there.
	_, err := app.db.Exec("PRAGMA foreign_keys=off; DELETE FROM users")
	require.NoError(t, err)
	for _, req := range []core.IntrospectionRequest{{Token: activeToken}, {SessionID: active.ID}} {
		found, err := app.ac.SessionIntrospector.Introspect(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, &core.Introspection{}, found)
	}
}

// Only a caller that holds the permission gets an answer, whether or not the
// session is active. A user can't ask about a session, not even their own.
func TestIntrospectRefusesOtherCallers(t *testing.T) {
	app := bootIntrospection(t, core.SessionConfig{})
	session, token := app.signIn(models.SessionActive)
	_, pending := app.signIn(models.SessionPending)

	for name, tc := range map[string]struct {
		ctx  context.Context
		code string
	}{
		"no credential":          {t.Context(), errs.CodeServiceKeyMissing},
		"a key of no service":    {app.as(core.CredentialService, core.ServiceKeyPrefix+strings.Repeat("c", 64)), errs.CodeServiceKeyInvalid},
		"another service":        {app.as(core.CredentialService, billingKey), errs.CodeInsufficientScope},
		"the session's user":     {app.as(core.CredentialSession, token), errs.CodeInsufficientScope},
		"a token of no session":  {app.as(core.CredentialSession, "no such token"), errs.CodeSessionInvalid},
		"a pending session":      {app.as(core.CredentialSession, pending), errs.CodeSessionPending},
		"code acting for a user": {actingFor(t.Context(), app.user.ID), errs.CodeInsufficientScope},
		"the key as a session":   {app.as(core.CredentialSession, ordersKey), errs.CodeSessionInvalid},
		"the session as a key":   {app.as(core.CredentialService, token), errs.CodeServiceKeyInvalid},
	} {
		for _, req := range []core.IntrospectionRequest{{Token: token}, {SessionID: session.ID}, {SessionID: "no such ID"}, {}} {
			found, err := app.ac.SessionIntrospector.Introspect(tc.ctx, req)
			assert.True(t, errs.IsCode(err, tc.code), "%s: %v", name, err)
			assert.Nil(t, found, name)
		}
	}
}

// Asking about a session is no use of it, so a rolling session isn't extended.
func TestIntrospectExtendsNoSession(t *testing.T) {
	app := bootIntrospection(t, core.SessionConfig{ExpiresIn: time.Hour, UpdateAge: 59*time.Minute + 59*time.Second})
	session, token := app.signIn(models.SessionActive)
	soon := app.ac.Store.Now().Add(time.Minute)
	_, err := app.ac.Store.UpdateSessionAt(t.Context(), session.ID, session.Version, map[string]any{models.SessionExpiresAt: soon})
	require.NoError(t, err)
	expiry := func() time.Time {
		stored, err := app.ac.Store.FindSessionByID(t.Context(), session.ID)
		require.NoError(t, err)
		return stored.ExpiresAt
	}

	for _, req := range []core.IntrospectionRequest{{Token: token}, {SessionID: session.ID}} {
		found, err := app.ac.SessionIntrospector.Introspect(app.as(core.CredentialService, ordersKey), req)
		require.NoError(t, err)
		require.True(t, found.Active)
		assert.WithinDuration(t, soon, expiry(), time.Second)
	}
	app.as(core.CredentialSession, token)
	assert.Greater(t, expiry().Sub(soon), 30*time.Minute, "a use of the session does extend it")
}

// A database that fails gives an error at each of the flow's reads, and never
// an inactive session.
func TestIntrospectDuringAnOutage(t *testing.T) {
	app := bootFaultApp(t)
	user := app.signUp(t)
	session, token, err := app.ac.SessionManager.Create(t.Context(), user.ID, core.SessionMeta{State: models.SessionActive})
	require.NoError(t, err)

	for name, req := range map[string]core.IntrospectionRequest{"by token": {Token: token}, "by ID": {SessionID: session.ID}} {
		for n := 1; n <= 2; n++ { // the session, and the user
			app.faults.failCall(n)
			found, err := app.ac.SessionIntrospector.Introspect(asAdmin(t.Context()), req)
			assert.Equal(t, n, app.faults.stop(), "%s: calls", name)
			assert.ErrorIs(t, err, errInjected, "%s: call %d fails", name, n)
			assert.Nil(t, found)
		}
	}
}

// The route answers in the form of GET /session, or only that the session
// isn't active.
func TestIntrospectionRoute(t *testing.T) {
	app := bootIntrospection(t, core.SessionConfig{})
	session, token := app.signIn(models.SessionActive)
	post := func(key, body string, cookies ...*http.Cookie) (*http.Response, string) {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, app.url+httpapi.PathSessionIntrospect, strings.NewReader(body))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		if key != "" {
			request.Header.Set("Authorization", "Bearer "+key)
		}
		for _, cookie := range cookies {
			request.AddCookie(cookie)
		}
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		answer, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		return response, string(answer)
	}

	_, current := app.send(http.MethodGet, httpapi.PathSession, token)
	var want map[string]any
	require.NoError(t, json.Unmarshal([]byte(current), &want))
	want["active"] = true
	for _, body := range []string{`{"token": "` + token + `"}`, `{"session_id": "` + session.ID + `", "token": null, "extra": 1}`} {
		response, answer := post(ordersKey, body)
		require.Equal(t, http.StatusOK, response.StatusCode, answer)
		var got map[string]any
		require.NoError(t, json.Unmarshal([]byte(answer), &got))
		assert.Equal(t, want, got)
		assert.Equal(t, "no-store", response.Header.Get("Cache-Control"))
		assert.Empty(t, response.Cookies())
		assert.Empty(t, response.Header.Get(httpapi.AuthUserIDHeader), "the caller is the service")
	}

	for _, tc := range []struct {
		name, key, body string
		status          int
		code            string
	}{
		{"no body", ordersKey, ``, http.StatusBadRequest, "request_validation_error"},
		{"no session named", ordersKey, `{}`, http.StatusBadRequest, "request_invalid_input"},
		{"named twice", ordersKey, `{"token": "a", "session_id": "b"}`, http.StatusBadRequest, "request_invalid_input"},
		{"a number as the ID", ordersKey, `{"session_id": 1}`, http.StatusBadRequest, "session_id_invalid_input"},
		{"a list as the token", ordersKey, `{"token": []}`, http.StatusBadRequest, "token_invalid_input"},
		{"no key", "", `{"token": "a"}`, http.StatusUnauthorized, "service_key_missing"},
	} {
		response, answer := post(tc.key, tc.body)
		assert.Equal(t, tc.status, response.StatusCode, tc.name)
		assert.Contains(t, answer, `"code":"`+tc.code+`"`, tc.name)
	}

	// A user's browser, on its own and next to a service's key.
	cookie := &http.Cookie{Name: httpapi.DefaultSessionCookieName, Value: token}
	response, answer := post("", `{"token": "`+token+`"}`, cookie)
	assert.Equal(t, http.StatusForbidden, response.StatusCode)
	assert.Contains(t, answer, `"code":"insufficient_scope"`)
	response, _ = post(ordersKey, `{"token": "`+token+`"}`, cookie)
	assert.Equal(t, http.StatusOK, response.StatusCode)

	// The next answer after a sign-out.
	response, _ = app.send(http.MethodPost, httpapi.PathSignOut, token)
	require.Equal(t, http.StatusOK, response.StatusCode)
	for _, body := range []string{`{"token": "` + token + `"}`, `{"session_id": "` + session.ID + `"}`} {
		response, answer := post(ordersKey, body)
		assert.Equal(t, http.StatusOK, response.StatusCode)
		assert.JSONEq(t, `{"active": false}`, answer)
		assert.Equal(t, "no-store", response.Header.Get("Cache-Control"))
	}
}

// Without a service, there is no route.
func TestNoIntrospectionRouteWithoutAService(t *testing.T) {
	app := bootSessionApp(t, core.SessionConfig{})
	response, _ := app.send(http.MethodPost, httpapi.PathSessionIntrospect, "")
	assert.Equal(t, http.StatusNotFound, response.StatusCode)
}
