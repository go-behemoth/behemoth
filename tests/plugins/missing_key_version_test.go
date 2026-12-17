package plugins_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/plugins/adapters/nethttp"
	"github.com/go-behemoth/behemoth/plugins/twofactor"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/go-behemoth/behemoth/tests/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// restartingServer serves core over net/http, with the session in a cookie,
// at one address across restarts. Each boot mounts its routes on a mux of
// its own, and the server answers with the latest one.
type restartingServer struct {
	srv      *httptest.Server
	mux      atomic.Pointer[http.ServeMux]
	db       *sql.DB
	prepared *engine.PreparedApp
}

func newRestartingServer(t *testing.T) *restartingServer {
	t.Helper()
	s := &restartingServer{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mux.Load().ServeHTTP(w, r)
	}))
	t.Cleanup(s.srv.Close)
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "restarts.db")+"?_foreign_keys=on")
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	s.db = db
	s.prepared, err = engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	testutils.MigrateApp(t, db, s.prepared)
	return s
}

// boot starts the app with a source that holds versions, current being the
// current version, and serves it from then on. Boot may start without any
// version recorded earlier (BootConfig.AllowMissingSecretVersions), as when
// its secret is lost. It returns the instance and what its telemetry
// recorded.
func (s *restartingServer) boot(t *testing.T, current int, versions ...int) (*engine.Instance, *telemetrytest.Recorder) {
	t.Helper()
	secrets := map[int]string{}
	for _, v := range versions {
		secrets[v] = versionSecrets[v]
	}
	mux := http.NewServeMux()
	tel, rec := telemetrytest.New()
	inst, err := testutils.Boot(t, context.Background(), s.prepared, sqliteAdapter.NewSQLiteAdapter(s.db, s.prepared.Resolver), engine.BootConfig{
		Crypto:                     crypto.Config{Secrets: crypto.StaticSecretSource{Secrets: secrets, Current: current}},
		AllowMissingSecretVersions: []int{1, 2},
		Session:                    core.SessionConfig{ExpiresIn: time.Hour},
		Router: httpapi.RouterConfig{
			BaseURL: s.srv.URL,
			Carrier: httpapi.TokenCarrierConfig{Delivery: httpapi.DeliveryCookie, CookieInsecure: true},
		},
		JWT:       sessionTokenConfig(),
		HTTP:      nethttp.New(mux),
		Telemetry: tel,
	})
	require.NoError(t, err)
	s.mux.Store(mux)
	return inst, rec
}

// post sends path a request from the app's own origin, with raw in the
// session cookie, and returns the response and its JSON body.
func (s *restartingServer) post(t *testing.T, path, raw string) (*http.Response, behemoth.M) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, s.srv.URL+path, strings.NewReader("{}"))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", s.srv.URL)
	req.AddCookie(&http.Cookie{Name: httpapi.DefaultSessionCookieName, Value: raw})
	resp, err := s.srv.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var body behemoth.M
	require.NoError(t, json.Unmarshal(data, &body), "the body is JSON: %s", data)
	return resp, body
}

// A session made under a version the process no longer holds can't be
// checked, and reads as unknown whether it is live or revoked. A protected
// route answers 401 with session_invalid and clears the cookie, since
// nothing can accept the session without the version. The session metric
// gives unknown_key_version as the reason, and the session manager's
// refusal keeps the key manager's error as its cause.
func TestSessionUnderAMissingKeyVersionIsInvalid(t *testing.T) {
	for _, revoked := range []bool{false, true} {
		t.Run(map[bool]string{false: "live", true: "revoked"}[revoked], func(t *testing.T) {
			ctx := context.Background()
			server := newRestartingServer(t)
			first, _ := server.boot(t, 1, 1)
			user := &models.User{Email: "ada@example.com"}
			require.NoError(t, first.Auth.Store.CreateUser(ctx, user))
			session, raw, err := first.Auth.SessionManager.Create(ctx, user.ID, core.SessionMeta{State: models.SessionActive})
			require.NoError(t, err)
			if revoked {
				require.NoError(t, first.Auth.SessionManager.Revoke(ctx, session.ID, "user_logout"))
			}

			second, rec := server.boot(t, 2, 2) // a restart without version 1
			resp, body := server.post(t, "/api/auth"+httpapi.PathSessionToken, raw)
			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "%v", body)
			assert.Equal(t, errs.CodeSessionInvalid, body["code"])
			var cleared *http.Cookie
			for _, c := range resp.Cookies() {
				if c.Name == httpapi.DefaultSessionCookieName {
					cleared = c
				}
			}
			if assert.NotNil(t, cleared, "the session cookie is cleared: %v", resp.Header.Values("Set-Cookie")) {
				assert.Negative(t, cleared.MaxAge)
			}
			assert.EqualValues(t, 1, rec.Metrics.Count(telemetry.MetricSessionValidated, behemoth.M{
				telemetry.AttrOutcome: "failure", telemetry.AttrReason: errs.CodeUnknownKeyVersion,
			}), "the metric names the reason")

			_, err = second.Auth.SessionManager.Get(ctx, raw)
			assert.True(t, errs.IsNotFound(err), "refused as a token of no session: %v", err)
			assert.True(t, testutils.HoldsCode(err, errs.CodeUnknownKeyVersion), "with the key manager's error as the cause: %v", err)
		})
	}
}

// A recovery code made under a version the process no longer holds can't
// match: the second step answers that the code is wrong, as for any code
// that doesn't match. The failure event has the key manager's error as its
// cause.
func TestRecoveryCodeUnderAMissingKeyVersionIsWrong(t *testing.T) {
	ctx := context.Background()
	opts := twofactor.Options{Issuer: "Example"}
	first := bootTwoFactor(t, opts, secretsAt(1, 1))
	ada, adaCtx, _ := first.signedIn(t, "ada@example.com")
	_, confirmed := first.enableTOTP(t, adaCtx)

	second, err := bootTwoFactorOn(t, first.db, false, opts, secretsLosing([]int{1}, 2, 2)) // a restart without version 1
	require.NoError(t, err)
	// The password hash is under version 1 too, so the pending session is
	// made here, as if the password had matched.
	_, raw, err := second.ac.SessionManager.Create(ctx, ada.ID, core.SessionMeta{State: models.SessionPending, Factor: core.FactorPassword})
	require.NoError(t, err)
	_, err = second.plugin.Verify(presenting(ctx, second.ac, raw), twofactor.VerifyRequest{Method: twofactor.MethodRecoveryCode, Code: confirmed.RecoveryCodes[0]})
	assert.True(t, invalidTwoFactorCode(err), "the code is wrong: %v", err)
	failures := second.rec.Audit.OfType(string(twofactor.HookVerifyFailed))
	if assert.Len(t, failures, 1) {
		assert.Equal(t, "invalid_code", failures[0].Metadata["code"])
		assert.Equal(t, errs.CodeUnknownKeyVersion, failures[0].Metadata["causeCode"], "the event names the reason")
	}
}

// A recovery code under a version the process doesn't hold is passed over,
// and the user's other codes still match.
func TestRecoveryCodeMatchesPastOneUnderAMissingKeyVersion(t *testing.T) {
	app := bootTwoFactor(t, twofactor.Options{Issuer: "Example"}, secretsAt(1, 1))
	ada, adaCtx, _ := app.signedIn(t, "ada@example.com")
	_, confirmed := app.enableTOTP(t, adaCtx)
	_, err := app.db.Exec(`INSERT INTO `+twofactor.RecoveryCodeTable+` (id, user_id, code_hash, key_version, created_at)
		VALUES ('made-under-2', ?, 'a hash under version 2', 2, ?)`, ada.ID, time.Now())
	require.NoError(t, err)

	_, pendingCtx := app.pendingSignIn(t, "ada@example.com")
	_, err = app.plugin.Verify(pendingCtx, twofactor.VerifyRequest{Method: twofactor.MethodRecoveryCode, Code: confirmed.RecoveryCodes[0]})
	assert.NoError(t, err)
	assert.Empty(t, app.rec.Audit.OfType(string(twofactor.HookVerifyFailed)))
}
