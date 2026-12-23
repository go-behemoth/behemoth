package plugins_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/auth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/identity"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/telemetry"
)

// countedSessions is a session manager that counts the lookups by token.
type countedSessions struct {
	core.SessionManager
	lookups int
}

func (s *countedSessions) Get(ctx context.Context, token string) (*models.Session, error) {
	s.lookups++
	return s.SessionManager.Get(ctx, token)
}

// setKeys gives the service called name its permissions and its key.
func setKeys(t *testing.T, keys *auth.ServiceKeys, name string, permissions []core.Permission, held []string) {
	t.Helper()
	_, err := keys.Set(name, permissions, held)
	require.NoError(t, err)
}

// A service is let through the one admin operation whose permission it has,
// and the audit log names it. It is refused every other operation.
func TestServiceRunsItsAdminOperationOnly(t *testing.T) {
	ctx := t.Context()
	ac, p, _ := bootedPlugin(t, nil, nil)
	created, err := p.SignUp(ctx, emailpassword.SignUpRequest{Email: "ada@example.com", Password: "correct horse"})
	require.NoError(t, err)
	userID := created.ID
	_, err = p.SignIn(ctx, emailpassword.EmailAndPasswordCredentials{Email: "ada@example.com", Password: "correct horse"})
	require.NoError(t, err)

	setter, reader := core.ServiceKeyPrefix+strings.Repeat("a", 64), core.ServiceKeyPrefix+strings.Repeat("b", 64)
	keys := auth.NewServiceKeys()
	setKeys(t, keys, "support", []core.Permission{emailpassword.PermissionSetPassword}, []string{setter})
	setKeys(t, keys, "orders", []core.Permission{"session:introspect"}, []string{reader})
	authn := auth.NewAuthenticator(ac.SessionManager, keys, nil)
	as := func(key string) context.Context {
		caller, _ := authn.Authenticate(ctx, &core.Credential{Kind: core.CredentialService, Value: key}, identity.Peer{Transport: "test"})
		return identity.WithCaller(ctx, caller)
	}

	_, err = p.SetPassword(as(setter), userID, "another password")
	require.NoError(t, err)
	page, err := ac.Store.QueryAuditEvents(ctx, telemetry.AuditFilter{ActorID: "support"})
	require.NoError(t, err)
	require.NotEmpty(t, page.Events, "the end of the user's session is recorded under the service's name")
	for _, event := range page.Events {
		assert.Equal(t, telemetry.ActorService, event.ActorType, event.Type)
	}

	_, err = p.SetPassword(as(reader), userID, "a third password")
	assert.True(t, errs.IsCode(err, errs.CodeInsufficientScope), "a service without the permission: %v", err)
	_, err = p.SetPassword(as(core.ServiceKeyPrefix+strings.Repeat("c", 64)), userID, "a third password")
	assert.True(t, errs.IsCode(err, errs.CodeServiceKeyInvalid), "a key of no service: %v", err)

	// Core's self-service flows. A service has no account and no session.
	_, err = ac.CallerSessions.Current(as(setter))
	assert.True(t, errs.IsCode(err, errs.CodeInsufficientScope), "Current: %v", err)
	err = ac.CallerSessions.SignOut(as(setter))
	assert.True(t, errs.IsCode(err, errs.CodeInsufficientScope), "SignOut: %v", err)

	_, err = p.SignIn(ctx, emailpassword.EmailAndPasswordCredentials{Email: "ada@example.com", Password: "another password"})
	require.NoError(t, err, "only the first call set the password")
}

// Over HTTP a service key authenticates its service under every delivery, also
// next to the cookie of a live session. A key of no service gets 401, and
// neither looks up a session or touches the cookie.
func TestServiceKeyOverHTTP(t *testing.T) {
	app := bootSessionApp(t, core.SessionConfig{})
	_, token := app.signIn(models.SessionActive)
	known, unknown := core.ServiceKeyPrefix+strings.Repeat("a", 64), core.ServiceKeyPrefix+strings.Repeat("b", 64)
	keys := auth.NewServiceKeys()
	setKeys(t, keys, "orders", nil, []string{known})

	for _, delivery := range []httpapi.TokenDelivery{httpapi.DeliveryCookie, httpapi.DeliveryHeader, httpapi.DeliveryBody, httpapi.DeliveryBoth} {
		t.Run(string(delivery), func(t *testing.T) {
			sessions := &countedSessions{SessionManager: app.ac.SessionManager}
			carrier := httpapi.NewTokenCarrier(httpapi.TokenCarrierConfig{Delivery: delivery})
			stage := httpapi.AuthenticateRequests(auth.NewAuthenticator(sessions, keys, nil), carrier, nil)
			present := func(key string) (caller identity.Caller, headers http.Header) {
				r := httptest.NewRequest(http.MethodGet, "/", nil)
				r.Header.Set("Authorization", "Bearer "+key)
				r.AddCookie(&http.Cookie{Name: httpapi.DefaultSessionCookieName, Value: token})
				rctx := &httpapi.RequestContext{Ctx: r.Context(), Request: r, Response: httpapi.NewResponseRecorder(), Values: behemoth.M{}}
				require.NoError(t, stage(func(rctx *httpapi.RequestContext) error {
					caller = identity.CallerFrom(rctx.Ctx)
					return nil
				})(rctx))
				return caller, rctx.Response.Headers
			}

			caller, headers := present(known)
			assert.Equal(t, identity.Principal{Type: identity.PrincipalService, ID: "orders"}, caller.Principal())
			assert.Empty(t, headers.Values("Set-Cookie"))

			caller, headers = present(unknown)
			assert.True(t, caller.IsAnonymous())
			assert.True(t, errs.IsCode(caller.AuthError(), errs.CodeServiceKeyInvalid), "%v", caller.AuthError())
			assert.Empty(t, headers.Values("Set-Cookie"))
			assert.Zero(t, sessions.lookups)
		})
	}

	// A booted application, where no service has a key.
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, app.url+"/session", nil)
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+known)
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	assert.Equal(t, http.StatusUnauthorized, response.StatusCode)
	assert.JSONEq(t, `{"error":"invalid service key","code":"service_key_invalid"}`, string(body))
}
