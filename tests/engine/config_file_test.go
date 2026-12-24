package engine_test

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/outbound"
	"github.com/go-behemoth/behemoth/plugins/adapters/nethttp"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/secretsource"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/go-behemoth/behemoth/tests/testutils"
)

// bootFile sets every key of every section, and no key to its default, so
// that a key that reaches no field, or the wrong one, shows.
const bootFile = `
session:
  expires_in: 24h
  pending_expires_in: 5m
  update_age: 1h
  fresh_age: 3m
  max_concurrent: 4
  evict_oldest_on_limit: true
  unversioned_cache_ttl: 20s
  versioned_cache_ttl: 2m
  cache_failure_mode: fail_open
  cache_timeout: 750ms
  capture_ip_and_agent: true
token:
  ttl_overrides:
    password_reset: 10m
rate_limit:
  failure_mode: fail_open
  timeout: 250ms
  rules:
    core.signin.address:
      limit: {max: 7, window: 2m}
      disabled: true
      failure_mode: fail_closed
      timeout: 100ms
audit:
  omit_ip_and_agent: true
router:
  base_path: /auth
  base_url: http://localhost:8080
  trusted_origins: [http://localhost:5173]
  trusted_proxies: [10.0.0.0/8]
  client_ip_header: X-Real-IP
  request_id_header: X-Correlation-ID
  carrier:
    delivery: both
    cookie_name: sid
    cookie_domain: localhost
    cookie_same_site: strict
    cookie_insecure: true
jwt:
  issuer: https://auth.example.com
  audiences:
    external: [https://api.example.com]
  ttl:
    external: 5m
  jwks_path: /keys.json
password:
  memory_kib: 64
  iterations: 1
  parallelism: 2
  salt_length: 17
  key_length: 33
password_limit:
  max_concurrent: 2
  max_wait: 1s
outbound:
  timeout: 3s
  follow_redirects: true
  user_agent: shop-auth
`

// bootSections holds the sections of bootFile.
type bootSections struct {
	Session       core.SessionConfig   `config:"session"`
	Token         core.TokenConfig     `config:"token"`
	RateLimit     core.RateLimitConfig `config:"rate_limit"`
	Audit         core.AuditConfig     `config:"audit"`
	Router        httpapi.RouterConfig `config:"router"`
	JWT           crypto.JWTConfig     `config:"jwt"`
	Password      *crypto.Params       `config:"password"`
	PasswordLimit crypto.PasswordLimit `config:"password_limit"`
	Outbound      outbound.Options     `config:"outbound"`
}

// readSections decodes a YAML file into the sections.
func readSections(t *testing.T, file string) (bootSections, error) {
	t.Helper()
	var raw map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(file), &raw))
	var s bootSections
	err := config.Decode(raw, &s)
	return s, err
}

// Each key of a file sets the field it is named after.
func TestBootSettingsFromAFile(t *testing.T) {
	got, err := readSections(t, bootFile)
	require.NoError(t, err)
	want := bootSections{
		Session: core.SessionConfig{
			ExpiresIn: 24 * time.Hour, PendingExpiresIn: 5 * time.Minute, UpdateAge: time.Hour, FreshAge: 3 * time.Minute,
			MaxConcurrent: 4, EvictOldestOnLimit: true, UnversionedCacheTTL: 20 * time.Second, VersionedCacheTTL: 2 * time.Minute,
			CacheFailureMode: core.FailOpen, CacheTimeout: 750 * time.Millisecond, CaptureIPAndAgent: true,
		},
		Token: core.TokenConfig{TTLOverrides: map[models.TokenKind]time.Duration{core.TokenKindPasswordReset: 10 * time.Minute}},
		RateLimit: core.RateLimitConfig{
			FailureMode: core.FailOpen, Timeout: 250 * time.Millisecond,
			Rules: map[string]core.RuleConfig{"core.signin.address": {
				Limit: core.Limit{Max: 7, Window: 2 * time.Minute}, Disabled: true, FailureMode: core.FailClosed, Timeout: 100 * time.Millisecond,
			}},
		},
		Audit: core.AuditConfig{OmitIPAndAgent: true},
		Router: httpapi.RouterConfig{
			BasePath: "/auth", BaseURL: "http://localhost:8080", TrustedOrigins: []string{"http://localhost:5173"},
			TrustedProxies: []string{"10.0.0.0/8"}, ClientIPHeader: "X-Real-IP", RequestIDHeader: "X-Correlation-ID",
			Carrier: httpapi.TokenCarrierConfig{
				Delivery: httpapi.DeliveryBoth, CookieName: "sid", CookieDomain: "localhost", CookieSameSite: httpapi.SameSiteStrict, CookieInsecure: true,
			},
		},
		JWT: crypto.JWTConfig{
			Issuer: "https://auth.example.com", Audiences: map[crypto.JWTKind][]string{crypto.JWTExternal: {"https://api.example.com"}},
			TTL: map[crypto.JWTKind]time.Duration{crypto.JWTExternal: 5 * time.Minute}, JWKSPath: "/keys.json",
		},
		Password:      &crypto.Params{Memory: 64, Iterations: 1, Parallelism: 2, SaltLength: 17, KeyLength: 33},
		PasswordLimit: crypto.PasswordLimit{MaxConcurrent: 2, MaxWait: time.Second},
		Outbound:      outbound.Options{Timeout: 3 * time.Second, FollowRedirects: true, UserAgent: "shop-auth"},
	}
	assert.Equal(t, want, got)
	for _, path := range unset(reflect.ValueOf(got), "") {
		t.Errorf("bootFile leaves %s unset", path)
	}
}

// unset returns the path of each field with a key, at any depth of the
// struct v, that still holds its zero value.
func unset(v reflect.Value, path string) []string {
	var paths []string
	for i := range v.NumField() {
		f, field := v.Type().Field(i), v.Field(i)
		if f.Tag.Get("config") == "-" {
			continue
		}
		if field.Kind() == reflect.Pointer && !field.IsNil() {
			field = field.Elem()
		}
		switch {
		case field.Kind() == reflect.Struct:
			paths = append(paths, unset(field, path+f.Name+".")...)
		case field.IsZero():
			paths = append(paths, path+f.Name)
		}
	}
	return paths
}

// An instance booted from the file's sections runs with them.
func TestBootFromAFile(t *testing.T) {
	s, err := readSections(t, bootFile)
	require.NoError(t, err)
	mux := http.NewServeMux()
	bootWith(t, s, mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/keys.json", nil))
	assert.Equal(t, http.StatusOK, rec.Code, "jwt.jwks_path")

	body := `{"email": "ada@example.com", "password": "correct horse battery"}`
	for _, route := range []string{"/auth/sign-up/email", "/auth/sign-in/email"} {
		req := httptest.NewRequest(http.MethodPost, route, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://localhost:5173")
		req.Header.Set("X-Correlation-ID", "abc-123")
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		require.Less(t, rec.Code, 300, "%s: %s", route, rec.Body)
	}
	assert.Equal(t, "abc-123", rec.Header().Get("X-Correlation-ID"))
	assert.NotEmpty(t, rec.Header().Get(httpapi.SessionTokenHeader), "delivery both sends the header")
	cookies := rec.Result().Cookies()
	require.Len(t, cookies, 1)
	assert.Equal(t, "sid", cookies[0].Name)
	assert.Equal(t, http.SameSiteStrictMode, cookies[0].SameSite)
	assert.False(t, cookies[0].Secure)
	assert.WithinDuration(t, time.Now().Add(24*time.Hour), cookies[0].Expires, time.Minute, "session.expires_in")
}

// A name in a file that nothing has fails the start. Without the checks, the
// setting would do nothing, and nobody would know.
func TestBootRefusesUnknownNamesFromAFile(t *testing.T) {
	for name, tc := range map[string]struct{ file, want string }{
		"a token kind":          {"token: {ttl_overrides: {pasword_reset: 10m}}", `TokenConfig.TTLOverrides names the kind "pasword_reset", which no plugin in use declares`},
		"a negative lifetime":   {"token: {ttl_overrides: {password_reset: -10m}}", `TokenConfig.TTLOverrides["password_reset"] is negative: -10m0s`},
		"a rate-limit rule":     {"rate_limit: {rules: {core.signin.adress: {disabled: true}}}", `"core.signin.adress", which no rule has`},
		"an audience's kind":    {"jwt: {audiences: {externl: [https://api.example.com]}}", `JWTConfig.Audiences names the kind "externl"`},
		"a JWT lifetime's kind": {"jwt: {ttl: {externl: 5m}}", `JWTConfig.TTL names the kind "externl"`},
		"a delivery":            {"router: {carrier: {delivery: cookies}}", `"cookies" is not a known delivery`},
		"a failure mode":        {"session: {cache_failure_mode: open}", `SessionConfig.CacheFailureMode is "open"`},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := readSections(t, tc.file)
			require.NoError(t, err, "the decoder doesn't know the names")
			_, err = tryBoot(t, s, nil)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

// A lifetime of zero means no expiry, so it stays allowed.
func TestBootTakesAZeroTokenLifetime(t *testing.T) {
	s, err := readSections(t, "token: {ttl_overrides: {password_reset: 0s}}")
	require.NoError(t, err)
	bootWith(t, s, nil)
}

func bootWith(t *testing.T, s bootSections, mux *http.ServeMux) {
	t.Helper()
	_, err := tryBoot(t, s, mux)
	require.NoError(t, err)
}

// tryBoot boots the emailpassword plugin, with its password reset, on SQLite
// with the sections. A nil
// mux mounts no routes. Password hashes take the least work unless the
// sections say otherwise.
func tryBoot(t *testing.T, s bootSections, mux *http.ServeMux) (*engine.Instance, error) {
	t.Helper()
	// The password reset declares the token kind that the files name.
	passwords := emailpassword.New(emailpassword.Options{Reset: emailpassword.ResetOptions{LinkURL: "https://app.example.com/reset"}})
	app, err := engine.Prepare([]core.Plugin{passwords}, engine.PrepareConfig{})
	require.NoError(t, err)
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "app.db")+"?_foreign_keys=on")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	testutils.MigrateApp(t, db, app)

	if s.Password == nil {
		s.Password = &crypto.Params{Memory: 8, Iterations: 1, Parallelism: 1}
	}
	cfg := engine.BootConfig{
		Crypto: crypto.Config{
			Secrets:  crypto.StaticSecretSource{Secrets: map[int]string{1: testSecret}, Current: 1},
			Password: s.Password, PasswordLimit: s.PasswordLimit,
		},
		Mail:    core.MailConfig{Sender: core.MailSenderFunc(func(context.Context, core.MailMessage) error { return nil })},
		Session: s.Session, Token: s.Token, RateLimit: s.RateLimit, Audit: s.Audit,
		Router: s.Router, JWT: s.JWT, Outbound: s.Outbound,
	}
	if mux != nil {
		cfg.HTTP = nethttp.New(mux)
	}
	return testutils.Boot(t, t.Context(), app, sqliteAdapter.NewSQLiteAdapter(db, app.Resolver), cfg)
}

// A secrets section gives the master secret to Boot, and a rotation in the
// directory it names reaches the running instance.
func TestBootReadsTheMasterSecretFromAFile(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "."+name), []byte(content+"\n"), 0o600))
		require.NoError(t, os.Rename(filepath.Join(dir, "."+name), filepath.Join(dir, name)))
	}
	write("1", testSecret)
	write("current", "1")

	var file struct {
		Secrets secretsource.Config `config:"secrets"`
	}
	var raw map[string]any
	require.NoError(t, yaml.Unmarshal(fmt.Appendf(nil, "secrets: {dir: %q, interval: 5ms}", dir), &raw))
	require.NoError(t, config.Decode(raw, &file))

	tel, rec := telemetrytest.New()
	source, err := file.Secrets.Source(tel)
	require.NoError(t, err)
	app, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "app.db")+"?_foreign_keys=on")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	testutils.MigrateApp(t, db, app)
	_, err = testutils.Boot(t, t.Context(), app, sqliteAdapter.NewSQLiteAdapter(db, app.Resolver), engine.BootConfig{
		Crypto:    crypto.Config{Secrets: source, Password: &crypto.Params{Memory: 8, Iterations: 1, Parallelism: 1}},
		Telemetry: tel,
	})
	require.NoError(t, err)

	// applied reports whether a rotation with current as its current version
	// is in the log.
	applied := func(current int) func() bool {
		return func() bool {
			for _, line := range rec.Logger.At(slog.LevelInfo) {
				if line.Message == "secret rotation applied" && line.Fields["newCurrent"] == current {
					return true
				}
			}
			return false
		}
	}
	write("2", strings.Repeat("5c", 32))
	require.Eventually(t, applied(1), 5*time.Second, 5*time.Millisecond, "version 2 is staged")
	write("current", "2")
	require.Eventually(t, applied(2), 5*time.Second, 5*time.Millisecond, "version 2 is current")

	// The section's Source gave the directory Boot's telemetry, so a read
	// that fails shows in the log.
	write("notes", "not a version")
	require.Eventually(t, func() bool {
		for _, line := range rec.Logger.At(slog.LevelWarn) {
			if strings.HasPrefix(line.Message, "secret source load failed") {
				return true
			}
		}
		return false
	}, 5*time.Second, 5*time.Millisecond)
}
