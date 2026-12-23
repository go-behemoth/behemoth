// Package gateway_test runs nginx and Traefik in containers, with the
// configurations that docs/api/gateways.md shows, in front of a service that
// has no authentication code. The gateway asks Behemoth's GET /session about
// each request. Behemoth and the service run in the test's own process.
package gateway_test

import (
	"database/sql"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/moby/moby/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/plugins/adapters/nethttp"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	"github.com/go-behemoth/behemoth/tests/testutils"
)

// page is the documentation page whose configurations the gateways run.
const page = "../../docs/api/gateways.md"

// gateway is a program that checks each request with GET /session.
type gateway struct {
	name string
	// request returns the container of the gateway. config is the
	// configuration on the page, with the addresses of the test. The gateway
	// listens on port 8080.
	request func(config string) testcontainers.ContainerRequest
	// language is the one of the configuration's code block on the page.
	language string
	// showsCode says whether a refused client gets Behemoth's answer, with
	// the error code, or a page of the gateway's own.
	showsCode bool
	// passesUnderscores says whether a client's X_Auth_User_Id reaches the
	// service. The page warns about it.
	passesUnderscores bool
}

var gateways = []gateway{
	{
		name:     "nginx",
		language: "nginx",
		request: func(config string) testcontainers.ContainerRequest {
			return testcontainers.ContainerRequest{
				Image: testutils.Image("BEHEMOTH_TEST_NGINX_IMAGE", "nginx:1.31-alpine"),
				Files: []testcontainers.ContainerFile{file("/etc/nginx/conf.d/default.conf", "server {\nlisten 8080;\n"+config+"}\n")},
			}
		},
	},
	{
		name:     "traefik",
		language: "yaml",
		request: func(config string) testcontainers.ContainerRequest {
			return testcontainers.ContainerRequest{
				Image: testutils.Image("BEHEMOTH_TEST_TRAEFIK_IMAGE", "traefik:v3.8"),
				Cmd:   []string{"--entryPoints.web.address=:8080", "--providers.file.filename=/etc/traefik/dynamic.yaml"},
				Files: []testcontainers.ContainerFile{file("/etc/traefik/dynamic.yaml", config)},
			}
		},
		showsCode:         true,
		passesUnderscores: true,
	},
}

func file(path, content string) testcontainers.ContainerFile {
	return testcontainers.ContainerFile{Reader: strings.NewReader(content), ContainerFilePath: path, FileMode: 0o644}
}

// TestGateways sends requests through each gateway. Only those of a
// signed-in user reach the service, and they name that user even when the
// client sent the headers itself.
func TestGateways(t *testing.T) {
	for _, gateway := range gateways {
		t.Run(gateway.name, func(t *testing.T) {
			t.Parallel()
			app := bootApp(t)
			service := newService(t)
			send := start(t, gateway, app, service)
			session, token := app.signIn(t)
			cookie := http.Header{"Cookie": {httpapi.DefaultSessionCookieName + "=" + token}}

			// passes sends a request of the signed-in user, and checks that
			// it reaches the service with the user's and the session's IDs.
			passes := func(t *testing.T, method, path, body string, header http.Header) (*http.Response, received) {
				t.Helper()
				response, _ := send(t, method, path, body, header)
				got, ok := service.take()
				require.True(t, ok, "the request didn't reach the service: %s", response.Status)
				assert.Equal(t, []string{app.user.ID}, got.header.Values(httpapi.AuthUserIDHeader))
				assert.Equal(t, []string{session.ID}, got.header.Values(httpapi.AuthSessionIDHeader))
				return response, got
			}
			// refused sends a request that must not reach the service.
			refused := func(t *testing.T, header http.Header, code string) *http.Response {
				t.Helper()
				response, body := send(t, http.MethodGet, "/orders/7", "", header)
				_, ok := service.take()
				assert.False(t, ok, "the request reached the service")
				assert.Equal(t, http.StatusUnauthorized, response.StatusCode)
				assert.Equal(t, gateway.showsCode, strings.Contains(body, `"code":"`+code+`"`), body)
				return response
			}

			t.Run("a signed-in user passes with the cookie", func(t *testing.T) {
				response, _ := passes(t, http.MethodGet, "/orders/7", "", cookie)
				assert.Equal(t, http.StatusOK, response.StatusCode)
				assert.Empty(t, response.Cookies(), "the session wasn't due for an extension")
			})
			t.Run("a signed-in user passes with a bearer token", func(t *testing.T) {
				passes(t, http.MethodGet, "/orders/7", "", http.Header{"Authorization": {"Bearer " + token}})
			})
			t.Run("the service gets the method and the body", func(t *testing.T) {
				_, got := passes(t, http.MethodPost, "/orders/", `{"item": 7}`, cookie)
				assert.Equal(t, http.MethodPost, got.method)
				assert.Equal(t, `{"item": 7}`, got.body)
			})
			t.Run("a request without a session is refused", func(t *testing.T) {
				refused(t, nil, errs.CodeSessionMissing)
			})
			t.Run("a revoked session is refused", func(t *testing.T) {
				ended, revoked := app.signIn(t)
				require.NoError(t, app.ac.SessionManager.Revoke(t.Context(), ended.ID, "test"))
				refused(t, http.Header{"Authorization": {"Bearer " + revoked}}, errs.CodeSessionRevoked)
			})

			t.Run("a forged header is replaced", func(t *testing.T) {
				forged := cookie.Clone()
				forged.Set(httpapi.AuthUserIDHeader, "admin")
				forged.Set(httpapi.AuthSessionIDHeader, "admin")
				passes(t, http.MethodGet, "/orders/7", "", forged)
			})
			t.Run("a forged header signs nobody in", func(t *testing.T) {
				refused(t, http.Header{httpapi.AuthUserIDHeader: {"admin"}}, errs.CodeSessionMissing)
			})
			// A proxy removes the headers that Connection names. A client
			// must not be able to remove the user's ID that way.
			t.Run("a client can't have the header removed", func(t *testing.T) {
				header := cookie.Clone()
				header.Set("Connection", httpapi.AuthUserIDHeader)
				passes(t, http.MethodGet, "/orders/7", "", header)
			})
			// When this fails, the gateway has changed what it does with
			// such a header. Update the page's warning with passesUnderscores.
			t.Run("the underscore form", func(t *testing.T) {
				header := cookie.Clone()
				header["X_Auth_User_Id"] = []string{"admin"}
				_, got := passes(t, http.MethodGet, "/orders/7", "", header)
				passed := false
				for name := range got.header {
					passed = passed || strings.EqualFold(name, "X_Auth_User_Id")
				}
				assert.Equal(t, gateway.passesUnderscores, passed)
			})

			// The check extends a rolling session. The cookie with the new
			// date has to reach the client, even when the service answers
			// with an error.
			t.Run("the cookie of an extended session reaches the client", func(t *testing.T) {
				stored, err := app.ac.Store.FindSessionByID(t.Context(), session.ID)
				require.NoError(t, err)
				_, err = app.ac.Store.UpdateSessionAt(t.Context(), stored.ID, stored.Version, behemoth.M{
					models.SessionExpiresAt: app.ac.Store.Now().Add(10 * time.Minute),
				})
				require.NoError(t, err)
				response, _ := passes(t, http.MethodGet, missingPath, "", cookie)
				assert.Equal(t, http.StatusNotFound, response.StatusCode)
				require.Len(t, response.Cookies(), 1)
				assert.Equal(t, token, response.Cookies()[0].Value)
				assert.WithinDuration(t, time.Now().Add(time.Hour), response.Cookies()[0].Expires, time.Minute)
			})

			// Last, since it takes the database away. A 401 would tell the
			// client that its user is signed out.
			t.Run("an outage is not a sign-out", func(t *testing.T) {
				require.NoError(t, app.db.Close())
				response, _ := send(t, http.MethodGet, "/orders/7", "", cookie)
				_, ok := service.take()
				assert.False(t, ok, "the request reached the service")
				assert.Equal(t, http.StatusInternalServerError, response.StatusCode)
				assert.Empty(t, response.Cookies())
			})
		})
	}
}

// start runs gateway in front of app and service, with the configuration of
// the page. It returns a function that sends a request to the gateway, and
// returns the answer with its body.
func start(t *testing.T, gateway gateway, app *app, service *service) func(t *testing.T, method, path, body string, header http.Header) (*http.Response, string) {
	t.Helper()
	config := codeBlock(t, gateway.language)
	for host, port := range map[string]string{"behemoth": app.port, "orders": service.port} {
		documented := "http://" + host + ":8080"
		require.Contains(t, config, documented)
		config = strings.ReplaceAll(config, documented, "http://"+host+":"+port)
	}
	request := gateway.request(config)
	request.Image = testutils.PulledImage(t, t.Context(), request.Image)
	request.ExposedPorts = []string{"8080/tcp"}
	// Both names lead to the test's process.
	request.HostConfigModifier = func(host *container.HostConfig) {
		host.ExtraHosts = []string{"behemoth:host-gateway", "orders:host-gateway"}
	}
	// The gateway answers 401 once it has read its configuration and reaches
	// Behemoth. A firewall that blocks containers from the host's ports makes
	// this wait time out.
	request.WaitingFor = wait.ForHTTP("/orders/").WithPort("8080/tcp").WithStartupTimeout(time.Minute).
		WithStatusCodeMatcher(func(status int) bool { return status == http.StatusUnauthorized })
	c, err := testcontainers.GenericContainer(t.Context(), testcontainers.GenericContainerRequest{ContainerRequest: request, Started: true})
	testcontainers.CleanupContainer(t, c)
	require.NoError(t, err)
	endpoint, err := c.PortEndpoint(t.Context(), "8080/tcp", "http")
	require.NoError(t, err)

	return func(t *testing.T, method, path, body string, header http.Header) (*http.Response, string) {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), method, endpoint+path, strings.NewReader(body))
		require.NoError(t, err)
		if header != nil {
			request.Header = header.Clone()
		}
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		answer, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		return response, string(answer)
	}
}

// codeBlock returns the page's one code block in language.
func codeBlock(t *testing.T, language string) string {
	t.Helper()
	content, err := os.ReadFile(page)
	require.NoError(t, err)
	parts := strings.Split(string(content), "\n```"+language+"\n")
	require.Len(t, parts, 2, "%s has to have one %s block", page, language)
	block, _, ok := strings.Cut(parts[1], "\n```")
	require.True(t, ok)
	return block + "\n"
}

// serve serves handler on every address of the host, so that a container
// reaches it, and returns the port.
func serve(t *testing.T, handler http.Handler) (port string) {
	t.Helper()
	listener, err := net.Listen("tcp", ":0")
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(handler)
	require.NoError(t, server.Listener.Close())
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	_, port, err = net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	return port
}

// app is Behemoth over SQLite, with one user. It takes a session token from
// the cookie or as a bearer token, and extends a session that has less than
// half of its hour left.
type app struct {
	db   *sql.DB
	ac   *core.AuthContext
	user *models.User
	port string
}

func bootApp(t *testing.T) *app {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "gateway.db")+"?_foreign_keys=on")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	testutils.MigrateApp(t, db, prepared)

	mux := http.NewServeMux()
	inst, err := testutils.Boot(t, t.Context(), prepared, sqliteAdapter.NewSQLiteAdapter(db, nil), engine.BootConfig{
		Crypto: crypto.Config{
			Secrets: crypto.StaticSecretSource{Secrets: map[int]string{1: strings.Repeat("ab", 32)}, Current: 1},
		},
		Session: core.SessionConfig{ExpiresIn: time.Hour, UpdateAge: 30 * time.Minute},
		Router:  httpapi.RouterConfig{Carrier: httpapi.TokenCarrierConfig{Delivery: httpapi.DeliveryBoth}},
		HTTP:    nethttp.New(mux),
	})
	require.NoError(t, err)
	user := &models.User{Email: "ada@example.com"}
	require.NoError(t, inst.Auth.Store.CreateUser(t.Context(), user))
	return &app{db: db, ac: inst.Auth, user: user, port: serve(t, mux)}
}

// signIn creates a session of the user, and returns it with its token.
func (a *app) signIn(t *testing.T) (*models.Session, string) {
	t.Helper()
	session, token, err := a.ac.SessionManager.Create(t.Context(), a.user.ID, core.SessionMeta{State: models.SessionActive})
	require.NoError(t, err)
	return session, token
}

// missingPath is a path that the service answers with 404.
const missingPath = "/orders/missing"

// service is the service behind the gateway. It keeps the last request.
type service struct {
	port string

	mu   sync.Mutex
	last *received
}

// received is a request as the service got it.
type received struct {
	method, body string
	header       http.Header
}

func newService(t *testing.T) *service {
	t.Helper()
	s := &service{}
	s.port = serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.last = &received{method: r.Method, body: string(body), header: r.Header.Clone()}
		s.mu.Unlock()
		if r.URL.Path == missingPath {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	return s
}

// take returns the request that reached the service since the last take. ok
// is false when none did.
func (s *service) take() (got received, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == nil {
		return received{}, false
	}
	got, s.last = *s.last, nil
	return got, true
}
