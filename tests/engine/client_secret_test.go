package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/outbound"
	"github.com/go-behemoth/behemoth/plugins/oauth"
	"github.com/go-behemoth/behemoth/secretsource"
)

// Tests of the OAuth client secrets that a file names, read through
// config.With(secretsource.Decode).

// tokenEndpoints stands in for Google and GitHub over TLS. It serves
// Google's discovery document. At each provider's token endpoint it keeps
// the client secret that the request carries, and refuses the code: the
// secret is sent before the provider answers, so a test of the secret
// needs no sign-in to succeed.
type tokenEndpoints struct {
	srv *httptest.Server

	mu      sync.Mutex
	secrets []string // the client secret of each token request, in order
}

func newTokenEndpoints(t *testing.T) *tokenEndpoints {
	t.Helper()
	e := &tokenEndpoints{}
	e.srv = httptest.NewTLSServer(http.HandlerFunc(e.serve))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *tokenEndpoints) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		const issuer = "https://accounts.google.com"
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer": issuer, "authorization_endpoint": issuer + "/o/oauth2/v2/auth",
			"token_endpoint": "https://oauth2.googleapis.com/token", "jwks_uri": "https://www.googleapis.com/oauth2/v3/certs",
		})
		return
	case "/token": // Google's, which takes the secret in HTTP Basic
		_, secret, _ := r.BasicAuth()
		e.keep(secret)
	case "/login/oauth/access_token": // GitHub's, which takes it in the form
		e.keep(r.PostFormValue("client_secret"))
	default:
		http.NotFound(w, r)
		return
	}
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
}

func (e *tokenEndpoints) keep(secret string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.secrets = append(e.secrets, secret)
}

// received returns the client secret of each token request so far.
func (e *tokenEndpoints) received() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.secrets)
}

// client returns a client for oauth.Options.HTTPClient that sends every
// request to the fake, whichever host it names.
func (e *tokenEndpoints) client() *http.Client {
	target, _ := url.Parse(e.srv.URL)
	base := e.srv.Client().Transport
	return outbound.NewClient(outbound.Options{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		out := req.Clone(req.Context())
		out.URL.Scheme, out.URL.Host = target.Scheme, target.Host
		return base.RoundTrip(out)
	})}, nil)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

// redeem begins a sign-in with the provider and redeems its code, which the
// provider refuses.
func redeem(t *testing.T, signIns *oauth.Plugin, provider string) {
	t.Helper()
	ctx := context.Background()
	begun, err := signIns.Begin(ctx, oauth.BeginRequest{Provider: provider})
	require.NoError(t, err)
	_, err = signIns.Complete(ctx, oauth.CompleteRequest{Provider: provider, Code: "code-1", State: begun.State, Binding: begun.Binding})
	require.Error(t, err, "the provider refuses every code")
}

// TestBuildPluginsReadsTheClientSecrets builds Google and GitHub from a
// configuration file, whose client_secret keys need
// config.With(secretsource.Decode). Google's secret is in a file and
// GitHub's in a variable, and each token request carries what the source
// holds at that moment.
func TestBuildPluginsReadsTheClientSecrets(t *testing.T) {
	endpoints := newTokenEndpoints(t)
	googleSecret := filepath.Join(t.TempDir(), "google-client-secret")
	require.NoError(t, os.WriteFile(googleSecret, []byte("google-secret-1\n"), 0o600))
	t.Setenv("BEHEMOTH_TEST_GITHUB_CLIENT_SECRET", "github-secret-1")

	plugins, err := engine.BuildPlugins(
		[]core.PluginFactory{oauth.Factory(func(o *oauth.Options) { o.HTTPClient = endpoints.client() })},
		sections(t, fmt.Sprintf(`
plugins:
  oauth:
    callback_url: https://app.example.com/auth/oauth/callback
    providers:
      - kind: google
        client_id: google-client
        client_secret:
          file: %q
      - kind: github
        client_id: github-client
        client_secret:
          env: BEHEMOTH_TEST_GITHUB_CLIENT_SECRET
`, googleSecret)),
		config.With(secretsource.Decode))
	require.NoError(t, err)
	bootBuilt(t, plugins)
	signIns := built[*oauth.Plugin](t, plugins)

	redeem(t, signIns, "google")
	redeem(t, signIns, "github")
	assert.Equal(t, []string{"google-secret-1", "github-secret-1"}, endpoints.received())

	// The plugin loads the secret for each token request, so a new one in
	// the file needs no restart.
	require.NoError(t, os.WriteFile(googleSecret, []byte("google-secret-2\n"), 0o600))
	redeem(t, signIns, "google")
	assert.Equal(t, []string{"google-secret-1", "github-secret-1", "google-secret-2"}, endpoints.received())
}

// TestAClientSecretInADirectory reads Google's secret from a directory with
// versions. A provider takes one secret, so each request carries the current
// version, and a staged one waits until current names it.
func TestAClientSecretInADirectory(t *testing.T) {
	endpoints := newTokenEndpoints(t)
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content+"\n"), 0o600))
	}
	write("1", "google-secret-1")
	write("current", "1")

	plugins, err := engine.BuildPlugins(
		[]core.PluginFactory{oauth.Factory(func(o *oauth.Options) { o.HTTPClient = endpoints.client() })},
		sections(t, fmt.Sprintf(`
plugins:
  oauth:
    callback_url: https://app.example.com/auth/oauth/callback
    providers:
      - kind: google
        client_id: google-client
        client_secret: {dir: %q}
`, dir)),
		config.With(secretsource.Decode))
	require.NoError(t, err)
	bootBuilt(t, plugins)
	signIns := built[*oauth.Plugin](t, plugins)

	redeem(t, signIns, "google")
	write("2", "google-secret-2")
	redeem(t, signIns, "google")
	write("current", "2")
	redeem(t, signIns, "google")
	assert.Equal(t, []string{"google-secret-1", "google-secret-1", "google-secret-2"}, endpoints.received())
}

// TestBootRefusesAMissingClientSecret names a file that doesn't exist.
// Decode reads nothing, so BuildPlugins succeeds, and the plugin's first
// load, at Init, stops Boot with an error that names the file.
func TestBootRefusesAMissingClientSecret(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "google-client-secret")
	plugins, err := engine.BuildPlugins(factories(), sections(t, fmt.Sprintf(`
plugins:
  oauth:
    callback_url: https://app.example.com/auth/oauth/callback
    providers:
      - kind: google
        client_id: google-client
        client_secret:
          file: %q
`, missing)), config.With(secretsource.Decode))
	require.NoError(t, err)

	_, err = tryBootBuilt(t, plugins)
	require.Error(t, err)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "a configuration error: %v", err)
	assert.Contains(t, err.Error(), "Options.Providers[0].ClientSecret")
	assert.Contains(t, err.Error(), missing)
}
