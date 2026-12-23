package plugins_test

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/identity"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/plugins/adapters/nethttp"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/tests/testutils"
)

// sessionApp is behemoth served over HTTP without the email/password plugin,
// with one user and the default delivery, the cookie.
type sessionApp struct {
	t    *testing.T
	db   *sql.DB
	ac   *core.AuthContext
	url  string // of the base path
	user *models.User
}

func bootSessionApp(t *testing.T, session core.SessionConfig, plugins ...core.Plugin) *sessionApp {
	t.Helper()
	return bootSessionAppFor(t, session, nil, plugins...)
}

// bootSessionAppFor is bootSessionApp with services that may call.
func bootSessionAppFor(t *testing.T, session core.SessionConfig, services map[string]core.ServiceConfig, plugins ...core.Plugin) *sessionApp {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "sessions.db")+"?_foreign_keys=on")
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec(magicLinkSchema)
	require.NoError(t, err)

	mux := http.NewServeMux()
	app, err := engine.Prepare(plugins, engine.PrepareConfig{})
	require.NoError(t, err)
	inst, err := testutils.Boot(t, t.Context(), app, sqliteAdapter.NewSQLiteAdapter(db, nil), engine.BootConfig{
		Crypto: crypto.Config{
			Secrets: crypto.StaticSecretSource{Secrets: map[int]string{1: strings.Repeat("ef", 32)}, Current: 1},
		},
		Session:  session,
		Services: services,
		HTTP:     nethttp.New(mux),
	})
	require.NoError(t, err)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	user := &models.User{Email: "ada@example.com", Firstname: "Ada"}
	require.NoError(t, inst.Auth.Store.CreateUser(t.Context(), user))
	return &sessionApp{t: t, db: db, ac: inst.Auth, url: server.URL + "/api/auth", user: user}
}

// signIn creates a session of the user, and returns it with its token.
func (a *sessionApp) signIn(state models.SessionState) (*models.Session, string) {
	a.t.Helper()
	session, token, err := a.ac.SessionManager.Create(a.t.Context(), a.user.ID, core.SessionMeta{State: state, Factor: core.FactorEmail})
	require.NoError(a.t, err)
	return session, token
}

// send sends a request with the token in the session cookie, and returns the
// answer with its body.
func (a *sessionApp) send(method, path, token string) (*http.Response, string) {
	a.t.Helper()
	request, err := http.NewRequestWithContext(a.t.Context(), method, a.url+path, nil)
	require.NoError(a.t, err)
	if token != "" {
		request.AddCookie(&http.Cookie{Name: "session_token", Value: token})
	}
	response, err := http.DefaultClient.Do(request)
	require.NoError(a.t, err)
	body, err := io.ReadAll(response.Body)
	require.NoError(a.t, err)
	require.NoError(a.t, response.Body.Close())
	return response, string(body)
}

// GET /session needs no plugin. It answers with the session and the user's
// public columns, names both IDs in headers for a gateway, and never has the
// token.
func TestSessionRoute(t *testing.T) {
	app := bootSessionApp(t, core.SessionConfig{})
	session, token := app.signIn(models.SessionActive)

	response, body := app.send(http.MethodGet, httpapi.PathSession, token)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	stored, err := app.ac.Store.FindUserByID(t.Context(), app.user.ID)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"session": {
			"id": "`+session.ID+`",
			"expires_at": "`+session.ExpiresAt.UTC().Format(time.RFC3339)+`",
			"fresh": true,
			"factors": ["email"]
		},
		"user": {
			"id": "`+app.user.ID+`", "email": "ada@example.com", "firstname": "Ada", "lastname": "",
			"email_verified": false, "image_url": "",
			"created_at": "`+stored.CreatedAt.Format(time.RFC3339Nano)+`",
			"updated_at": "`+stored.UpdatedAt.Format(time.RFC3339Nano)+`"
		}
	}`, body)
	assert.Equal(t, "no-store", response.Header.Get("Cache-Control"))
	assert.Equal(t, []string{app.user.ID}, response.Header.Values("X-Auth-User-Id"))
	assert.Equal(t, []string{session.ID}, response.Header.Values("X-Auth-Session-Id"))
	assert.Empty(t, response.Cookies(), "the session wasn't due for an extension")

	// A session that recorded no factor has an empty list.
	_, bare, err := app.ac.SessionManager.Create(t.Context(), app.user.ID, core.SessionMeta{State: models.SessionActive})
	require.NoError(t, err)
	_, body = app.send(http.MethodGet, httpapi.PathSession, bare)
	assert.Contains(t, body, `"factors":[]`)

	response, _ = app.send(http.MethodPost, httpapi.PathSession, token)
	assert.Equal(t, http.StatusMethodNotAllowed, response.StatusCode)
}

// Without a usable session, the answer is 401 with the reason in its code.
// The cookie of a session that has ended is removed, and the cookie of one
// that waits for a second factor stays. A failed lookup is not a 401: the
// client would take it for a session that is gone.
func TestSessionRouteWithoutASession(t *testing.T) {
	app := bootSessionApp(t, core.SessionConfig{})
	ended, revoked := app.signIn(models.SessionActive)
	require.NoError(t, app.ac.SessionManager.Revoke(t.Context(), ended.ID, "test"))
	old, expired := app.signIn(models.SessionActive)
	_, err := app.ac.Store.UpdateSessionAt(t.Context(), old.ID, old.Version, map[string]any{
		models.SessionExpiresAt: app.ac.Store.Now().Add(-time.Minute),
	})
	require.NoError(t, err)
	_, pending := app.signIn(models.SessionPending)

	for _, tc := range []struct {
		token, code string
		removed     bool
	}{
		{"", errs.CodeSessionMissing, false},
		{"r8_unknown", errs.CodeSessionInvalid, true},
		{revoked, errs.CodeSessionRevoked, true},
		{expired, errs.CodeSessionExpired, true},
		{pending, errs.CodeSessionPending, false},
	} {
		t.Run(tc.code, func(t *testing.T) {
			response, body := app.send(http.MethodGet, httpapi.PathSession, tc.token)
			assert.Equal(t, http.StatusUnauthorized, response.StatusCode)
			assert.Contains(t, body, `"code":"`+tc.code+`"`)
			assert.NotContains(t, body, "ada@example.com")
			assertNamesNobody(t, response)
			if !tc.removed {
				assert.Empty(t, response.Cookies())
				return
			}
			require.Len(t, response.Cookies(), 1)
			assert.Negative(t, response.Cookies()[0].MaxAge)
		})
	}

	_, token := app.signIn(models.SessionActive)
	require.NoError(t, app.db.Close())
	response, body := app.send(http.MethodGet, httpapi.PathSession, token)
	assert.Equal(t, http.StatusInternalServerError, response.StatusCode, body)
	assert.Empty(t, response.Cookies())
	assertNamesNobody(t, response)
}

// assertNamesNobody checks that response has neither of the headers that a
// gateway takes the user from.
func assertNamesNobody(t *testing.T, response *http.Response) {
	t.Helper()
	assert.Empty(t, response.Header.Values(httpapi.AuthUserIDHeader))
	assert.Empty(t, response.Header.Values(httpapi.AuthSessionIDHeader))
}

// Reading the session counts as using it: a rolling session that is due is
// extended, and the answer has the new expiry.
func TestSessionRouteExtendsARollingSession(t *testing.T) {
	app := bootSessionApp(t, core.SessionConfig{ExpiresIn: time.Hour, UpdateAge: 30 * time.Minute})
	session, token := app.signIn(models.SessionActive)
	_, err := app.ac.Store.UpdateSessionAt(t.Context(), session.ID, session.Version, map[string]any{
		models.SessionExpiresAt: app.ac.Store.Now().Add(10 * time.Minute),
	})
	require.NoError(t, err)

	response, body := app.send(http.MethodGet, httpapi.PathSession, token)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	extended, err := app.ac.SessionManager.Validate(t.Context(), token)
	require.NoError(t, err)
	assert.WithinDuration(t, app.ac.Store.Now().Add(time.Hour), extended.ExpiresAt, 20*time.Second)
	assert.Contains(t, body, `"expires_at":"`+extended.ExpiresAt.UTC().Format(time.RFC3339)+`"`)
	require.Len(t, response.Cookies(), 1, "the cookie gets the new date")
	assert.Equal(t, token, response.Cookies()[0].Value)
}

// Current reads the caller from the context, whatever reached it. It needs a
// session, which a job acting for a user doesn't have.
func TestCurrentSessionReadsTheCaller(t *testing.T) {
	ctx := context.Background()
	app := bootSessionApp(t, core.SessionConfig{})
	session, token := app.signIn(models.SessionActive)
	flows := app.ac.CallerSessions

	_, err := flows.Current(ctx)
	assert.True(t, errs.IsCode(err, errs.CodeSessionMissing), "an anonymous caller: %v", err)
	_, err = flows.Current(actingFor(ctx, app.user.ID))
	assert.True(t, errs.IsCode(err, errs.CodeSessionMissing), "a job acting for the user: %v", err)
	_, err = flows.Current(identity.WithCaller(ctx, identity.System("job")))
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "a system caller for nobody: %v", err)

	current, err := flows.Current(presenting(ctx, app.ac, token))
	require.NoError(t, err)
	assert.Equal(t, session.ID, current.Session.ID)
	assert.Equal(t, app.user.ID, current.User.ID)
	assert.True(t, current.Fresh)

	stale := presentingStale(t, ctx, app.ac, token)
	current, err = flows.Current(stale)
	require.NoError(t, err)
	assert.False(t, current.Fresh)

	// The user is deleted after the caller was resolved.
	require.NoError(t, app.ac.Store.DeleteUser(ctx, app.user.ID))
	_, err = flows.Current(stale)
	assert.True(t, errs.IsCode(err, errs.CodeSessionInvalid), "%v", err)
}

// SignOut ends the session of the caller on the context, whatever reached
// it. A caller without a session has nothing to end, and a system caller
// that names no user is a mistake in the code that calls the flow.
func TestSignOutEndsTheCallersSession(t *testing.T) {
	ctx := context.Background()
	app := bootSessionApp(t, core.SessionConfig{})
	session, token := app.signIn(models.SessionActive)
	_, other := app.signIn(models.SessionActive)
	flows := app.ac.CallerSessions

	err := flows.SignOut(ctx)
	assert.True(t, errs.IsCode(err, errs.CodeSessionMissing), "an anonymous caller: %v", err)
	err = flows.SignOut(actingFor(ctx, app.user.ID))
	assert.True(t, errs.IsCode(err, errs.CodeSessionMissing), "a job acting for the user has no session: %v", err)
	err = flows.SignOut(identity.WithCaller(ctx, identity.System("job")))
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "a system caller for nobody: %v", err)
	_, err = app.ac.SessionManager.Validate(ctx, token)
	require.NoError(t, err, "no refused sign-out ended the session")

	require.NoError(t, flows.SignOut(presenting(ctx, app.ac, token)))
	_, err = app.ac.SessionManager.Validate(ctx, token)
	assert.True(t, errs.IsCode(err, errs.CodeSessionRevoked), "the caller's session is gone: %v", err)
	stored, err := app.ac.Store.FindSessionByID(ctx, session.ID)
	require.NoError(t, err)
	assert.Equal(t, core.SessionRevokedSignOut, stored.RevokedReason)
	err = flows.SignOut(presenting(ctx, app.ac, token))
	assert.True(t, errs.IsCode(err, errs.CodeSessionRevoked), "signing out again gets the reason: %v", err)
	_, err = app.ac.SessionManager.Validate(ctx, other)
	assert.NoError(t, err, "the user's other session goes on")
}

// POST /sign-out needs no plugin. It ends the session and removes the
// cookie. A session that waits for its second factor can be ended the same
// way, which cancels the sign-in, and its audit event names the user.
func TestSignOutRoute(t *testing.T) {
	for _, state := range []models.SessionState{models.SessionActive, models.SessionPending} {
		t.Run(string(state), func(t *testing.T) {
			app := bootSessionApp(t, core.SessionConfig{})
			session, token := app.signIn(state)

			response, body := app.send(http.MethodPost, httpapi.PathSignOut, token)
			assert.Equal(t, http.StatusOK, response.StatusCode, body)
			assert.JSONEq(t, `{"status": "signed_out"}`, body)
			require.Len(t, response.Cookies(), 1)
			assert.Negative(t, response.Cookies()[0].MaxAge, "the cookie is removed")
			_, err := app.ac.SessionManager.Get(t.Context(), token)
			assert.True(t, errs.IsCode(err, errs.CodeSessionRevoked), "%v", err)

			page, err := app.ac.Store.QueryAuditEvents(t.Context(), telemetry.AuditFilter{Types: []string{string(hooks.HookSignOutAfter)}})
			require.NoError(t, err)
			require.Len(t, page.Events, 1)
			event := page.Events[0]
			assert.Equal(t, session.ID, event.SessionID)
			assert.Equal(t, models.UserTable, event.SubjectType)
			assert.Equal(t, app.user.ID, event.SubjectID)
			assert.Equal(t, telemetry.ActorUser, event.ActorType)
			assert.Equal(t, app.user.ID, event.ActorID)
		})
	}
}

// Without a session, the sign-out answers 401 with the reason, as GET
// /session does.
func TestSignOutRouteWithoutASession(t *testing.T) {
	app := bootSessionApp(t, core.SessionConfig{})
	_, token := app.signIn(models.SessionActive)
	response, _ := app.send(http.MethodPost, httpapi.PathSignOut, token)
	require.Equal(t, http.StatusOK, response.StatusCode)

	for code, token := range map[string]string{errs.CodeSessionMissing: "", errs.CodeSessionInvalid: "r8_unknown", errs.CodeSessionRevoked: token} {
		response, body := app.send(http.MethodPost, httpapi.PathSignOut, token)
		assert.Equal(t, http.StatusUnauthorized, response.StatusCode, code)
		assert.Contains(t, body, `"code":"`+code+`"`)
	}
}

// sessionRoutePlugin is an application's plugin with the session routes of core.
type sessionRoutePlugin struct{ limitsPlugin }

func (sessionRoutePlugin) Meta() core.PluginMeta { return core.PluginMeta{Name: "shop"} }
func (sessionRoutePlugin) Routes() []httpapi.Route {
	handler := func(*httpapi.RequestContext) error { return nil }
	return []httpapi.Route{
		{Method: http.MethodGet, Path: httpapi.PathSession, Handler: handler},
		{Method: http.MethodPost, Path: httpapi.PathSignOut, Handler: handler},
	}
}

// A plugin that mounts core's routes fails Boot with the routes and both
// owners.
func TestAPluginCannotMountTheSessionRoutes(t *testing.T) {
	app, err := engine.Prepare([]core.Plugin{sessionRoutePlugin{}}, engine.PrepareConfig{})
	require.NoError(t, err)
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "conflict.db")+"?_foreign_keys=on")
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec(magicLinkSchema)
	require.NoError(t, err)
	_, err = testutils.Boot(t, t.Context(), app, sqliteAdapter.NewSQLiteAdapter(db, nil), engine.BootConfig{
		Crypto: crypto.Config{
			Secrets: crypto.StaticSecretSource{Secrets: map[int]string{1: strings.Repeat("ef", 32)}, Current: 1},
		},
	})
	require.Error(t, err)
	for _, part := range []string{"GET /api/auth/session", "POST /api/auth/sign-out", `"shop"`, `"core"`} {
		assert.ErrorContains(t, err, part)
	}
}
