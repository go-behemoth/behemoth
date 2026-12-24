package service

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/messaging"
	"github.com/go-behemoth/behemoth/migration"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/outbound"
	"github.com/go-behemoth/behemoth/secretsource"
	"github.com/go-behemoth/behemoth/storage/database"
	"github.com/go-behemoth/behemoth/storage/keyvalue"
)

// writeFile writes a configuration file and returns its path.
func writeFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

// A file with only the sections that every deployment has. Everything else
// keeps its default, and the secrets it names don't exist, since load reads
// none of them.
func TestLoadASmallFile(t *testing.T) {
	cfg, _, err := load(writeFile(t, `
version: 1
secrets:
  dir: /run/secrets/behemoth
database:
  adapter: postgres
  dsn: {file: /run/secrets/database-dsn}
router:
  base_url: https://auth.example.com
plugins:
  emailpassword:
  magiclink:
    link_url: https://app.example.com/auth/magic
`), nil)
	require.NoError(t, err)
	assert.Equal(t, &Config{
		Version:  1,
		Secrets:  secretsource.Config{Dir: "/run/secrets/behemoth"},
		Database: database.Config{Adapter: "postgres", DSN: secretsource.File{Path: "/run/secrets/database-dsn"}},
		Server: Server{
			Address: ":8080", ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
			WriteTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute, MaxBodyBytes: 1 << 20, ShutdownTimeout: 8 * time.Second,
		},
		Router: httpapi.RouterConfig{BaseURL: "https://auth.example.com"},
		Purge:  engine.PurgeConfig{Interval: time.Hour},
		Plugins: map[string]any{
			"emailpassword": nil,
			"magiclink":     map[string]any{"link_url": "https://app.example.com/auth/magic"},
		},
	}, cfg)
}

// fullFile sets every key, and no key to its default, so that a key that
// reaches no field, or the wrong one, shows. Some of its sections hold keys
// that exclude each other, such as secrets.dir and secrets.env: load doesn't
// check that.
const fullFile = `
version: 1
secrets:
  dir: /run/secrets/behemoth
  interval: 30s
  env: {secrets: AUTH_SECRETS, current: AUTH_SECRET_CURRENT}
allow_missing_secret_versions: [1, 3]
skip_secret_versions: true
database:
  adapter: mysql
  dsn: {env: AUTH_DSN}
  pool:
    max_open_conns: 20
    max_idle_conns: 5
    conn_max_lifetime: 30m
    conn_max_idle_time: 5m
key_value:
  adapter: redis
  url: {env: AUTH_REDIS_URL}
migration:
  path: generate_only
  folder: /migrations
  leave: [alter_column_users_plan]
server:
  address: 127.0.0.1:9090
  read_header_timeout: 2s
  read_timeout: 20s
  write_timeout: 45s
  idle_timeout: 11m
  max_body_bytes: 65536
  shutdown_delay: 5s
  shutdown_timeout: 25s
  tls:
    cert_file: /run/tls/tls.crt
    key_file: /run/tls/tls.key
    interval: 1m
log:
  level: warn
router:
  base_path: /auth
  base_url: https://auth.example.com
  trusted_origins: [https://app.example.com]
  trusted_proxies: [10.0.0.0/8]
  client_ip_header: X-Real-IP
  request_id_header: X-Correlation-ID
  carrier:
    delivery: both
    cookie_name: sid
    cookie_domain: example.com
    cookie_same_site: strict
    cookie_insecure: true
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
  ttl_overrides: {password_reset: 10m}
jwt:
  issuer: https://issuer.example.com
  audiences: {external: [https://api.example.com]}
  ttl: {external: 5m}
  jwks_path: /keys.json
rate_limit:
  failure_mode: fail_open
  timeout: 250ms
  rules:
    core.signin.address:
      limit: {max: 7, window: 2m}
      disabled: true
      failure_mode: fail_closed
      timeout: 100ms
services:
  orders:
    key: {dir: /run/secrets/orders}
    permissions: ["user:set_password", "user:set_phone"]
password:
  memory_kib: 65536
  iterations: 2
  parallelism: 3
  salt_length: 17
  key_length: 33
password_limit:
  max_concurrent: 2
  max_wait: 1s
audit:
  omit_ip_and_agent: true
purge:
  interval: 2h
  keep_sessions: 24h
  keep_tokens: 48h
  keep_audit_events: 8760h
outbound:
  timeout: 3s
  follow_redirects: true
  user_agent: shop-auth
mail:
  url: https://messages.example.com/mail
  secret: {dir: /run/secrets/mail}
  timeout: 4s
sms:
  url: https://messages.example.com/sms
  secret: {file: /run/secrets/sms}
  timeout: 6s
plugins:
  username: {min_length: 4}
`

func TestLoadAFileWithEveryKey(t *testing.T) {
	cfg, _, err := load(writeFile(t, fullFile), nil)
	require.NoError(t, err)
	assert.Equal(t, &Config{
		Version: 1,
		Secrets: secretsource.Config{
			Dir: "/run/secrets/behemoth", Interval: 30 * time.Second,
			Env: secretsource.Env{Secrets: "AUTH_SECRETS", Current: "AUTH_SECRET_CURRENT"},
		},
		AllowMissingSecretVersions: []int{1, 3},
		SkipSecretVersions:         true,
		Database: database.Config{
			Adapter: "mysql", DSN: secretsource.Variable{Name: "AUTH_DSN"},
			Pool: database.Pool{MaxOpenConns: 20, MaxIdleConns: 5, ConnMaxLifetime: 30 * time.Minute, ConnMaxIdleTime: 5 * time.Minute},
		},
		KeyValue:  &keyvalue.Config{Adapter: "redis", URL: secretsource.Variable{Name: "AUTH_REDIS_URL"}},
		Migration: Migration{Path: migration.PathGenerateOnly, Folder: "/migrations", Leave: []string{"alter_column_users_plan"}},
		Server: Server{
			Address: "127.0.0.1:9090", ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 20 * time.Second,
			WriteTimeout: 45 * time.Second, IdleTimeout: 11 * time.Minute, MaxBodyBytes: 65536,
			ShutdownDelay: 5 * time.Second, ShutdownTimeout: 25 * time.Second,
			TLS: TLS{CertFile: "/run/tls/tls.crt", KeyFile: "/run/tls/tls.key", Interval: time.Minute},
		},
		Log: Log{Level: "warn"},
		Router: httpapi.RouterConfig{
			BasePath: "/auth", BaseURL: "https://auth.example.com", TrustedOrigins: []string{"https://app.example.com"},
			TrustedProxies: []string{"10.0.0.0/8"}, ClientIPHeader: "X-Real-IP", RequestIDHeader: "X-Correlation-ID",
			Carrier: httpapi.TokenCarrierConfig{
				Delivery: httpapi.DeliveryBoth, CookieName: "sid", CookieDomain: "example.com",
				CookieSameSite: httpapi.SameSiteStrict, CookieInsecure: true,
			},
		},
		Session: core.SessionConfig{
			ExpiresIn: 24 * time.Hour, PendingExpiresIn: 5 * time.Minute, UpdateAge: time.Hour, FreshAge: 3 * time.Minute,
			MaxConcurrent: 4, EvictOldestOnLimit: true, UnversionedCacheTTL: 20 * time.Second, VersionedCacheTTL: 2 * time.Minute,
			CacheFailureMode: core.FailOpen, CacheTimeout: 750 * time.Millisecond, CaptureIPAndAgent: true,
		},
		Token: core.TokenConfig{TTLOverrides: map[models.TokenKind]time.Duration{core.TokenKindPasswordReset: 10 * time.Minute}},
		JWT: crypto.JWTConfig{
			Issuer: "https://issuer.example.com", Audiences: map[crypto.JWTKind][]string{crypto.JWTExternal: {"https://api.example.com"}},
			TTL: map[crypto.JWTKind]time.Duration{crypto.JWTExternal: 5 * time.Minute}, JWKSPath: "/keys.json",
		},
		RateLimit: core.RateLimitConfig{
			FailureMode: core.FailOpen, Timeout: 250 * time.Millisecond,
			Rules: map[string]core.RuleConfig{"core.signin.address": {
				Limit: core.Limit{Max: 7, Window: 2 * time.Minute}, Disabled: true, FailureMode: core.FailClosed, Timeout: 100 * time.Millisecond,
			}},
		},
		Services: map[string]core.ServiceConfig{"orders": {
			Key: secretsource.Dir{Path: "/run/secrets/orders"}, Permissions: []core.Permission{"user:set_password", "user:set_phone"},
		}},
		Password:      &crypto.Params{Memory: 65536, Iterations: 2, Parallelism: 3, SaltLength: 17, KeyLength: 33},
		PasswordLimit: crypto.PasswordLimit{MaxConcurrent: 2, MaxWait: time.Second},
		Audit:         core.AuditConfig{OmitIPAndAgent: true},
		Purge: engine.PurgeConfig{
			Interval: 2 * time.Hour, KeepSessions: 24 * time.Hour, KeepTokens: 48 * time.Hour, KeepAuditEvents: 8760 * time.Hour,
		},
		Outbound: outbound.Options{Timeout: 3 * time.Second, FollowRedirects: true, UserAgent: "shop-auth"},
		Mail:     &messaging.PostOptions{URL: "https://messages.example.com/mail", Secret: secretsource.Dir{Path: "/run/secrets/mail"}, Timeout: 4 * time.Second},
		SMS:      &messaging.PostOptions{URL: "https://messages.example.com/sms", Secret: secretsource.File{Path: "/run/secrets/sms"}, Timeout: 6 * time.Second},
		Plugins:  map[string]any{"username": map[string]any{"min_length": 4}},
	}, cfg)
	assert.Empty(t, unset(reflect.ValueOf(*cfg), ""), "keys that fullFile leaves out")
}

// unset returns the path of each field with a key, at any depth of the
// struct v, that holds its zero value.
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

// The service purges every hour unless the file says otherwise, and a file
// can turn the purges off.
func TestLoadPurgeDefault(t *testing.T) {
	for name, tc := range map[string]struct {
		section string
		want    engine.PurgeConfig
	}{
		"no section":       {"", engine.PurgeConfig{Interval: time.Hour}},
		"an empty section": {"purge:", engine.PurgeConfig{Interval: time.Hour}},
		"another key":      {"purge: {keep_tokens: 24h}", engine.PurgeConfig{Interval: time.Hour, KeepTokens: 24 * time.Hour}},
		"an interval":      {"purge: {interval: 10m}", engine.PurgeConfig{Interval: 10 * time.Minute}},
		"off":              {"purge: {interval: 0s}", engine.PurgeConfig{}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, _, err := load(writeFile(t, "version: 1\n"+tc.section+"\n"), nil)
			require.NoError(t, err)
			assert.Equal(t, tc.want, cfg.Purge)
		})
	}
}

// A key of the server section that the file sets replaces its default
// alone.
func TestLoadServerDefaults(t *testing.T) {
	defaults := defaultConfig().Server
	for name, tc := range map[string]struct {
		section string
		want    func(*Server)
	}{
		"no section":       {"", func(*Server) {}},
		"an empty section": {"server:", func(*Server) {}},
		"one key":          {"server: {idle_timeout: 11m}", func(s *Server) { s.IdleTimeout = 11 * time.Minute }},
		"a duration of 0":  {"server: {write_timeout: 0s}", func(s *Server) { s.WriteTimeout = 0 }},
		"a delay":          {"server: {shutdown_delay: 5s}", func(s *Server) { s.ShutdownDelay = 5 * time.Second }},
		"a body size":      {"server: {max_body_bytes: 4096}", func(s *Server) { s.MaxBodyBytes = 4096 }},
		"a certificate": {"server: {tls: {cert_file: /c, key_file: /k}}", func(s *Server) {
			s.TLS = TLS{CertFile: "/c", KeyFile: "/k"}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, _, err := load(writeFile(t, "version: 1\n"+tc.section+"\n"), nil)
			require.NoError(t, err)
			want := defaults
			tc.want(&want)
			assert.Equal(t, want, cfg.Server)
		})
	}
}

// Nil means no sender, so a section that is there but incomplete must not
// read as none.
func TestLoadTellsAnIncompleteSenderFromNone(t *testing.T) {
	cfg, _, err := load(writeFile(t, "version: 1\nmail: {}\nsms:\n"), nil)
	require.NoError(t, err)
	assert.NotNil(t, cfg.Mail)
	assert.Nil(t, cfg.SMS)
}

// Each problem is a line of its own that starts with the file's path.
func TestLoadReportsEveryProblem(t *testing.T) {
	for name, tc := range map[string]struct {
		file string
		want []string
	}{
		"wrong syntax": {"version: 1\n---\n", []string{`there is a second YAML document: `}},
		"a newer version, with keys it added": {"version: 2\nnew: 1\n", []string{
			"version is 2, and this service reads files of version 1 only"}},
		"several keys": {"version: 1\nsesion: {}\nsession: {expires_in: 24}\npurge: {interval: soon}\n", []string{
			"purge.interval: want a duration",
			"sesion: unknown key (known keys: allow_missing_secret_versions, audit,",
			`session.expires_in: want a duration such as "15m" or "72h", got 24`}},
		"a secret in the file": {"version: 1\ndatabase: {dsn: 'postgres://app:hunter2@db/app'}\n", []string{
			"database.dsn: want {file: <path>}, {dir: <path>} or {env: <variable>}, got a string"}},
	} {
		t.Run(name, func(t *testing.T) {
			path := writeFile(t, tc.file)
			cfg, _, err := load(path, nil)
			require.Error(t, err)
			assert.Nil(t, cfg)
			assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
			assert.NotContains(t, err.Error(), "hunter2")
			lines := strings.Split(err.Error(), "\n")
			require.Len(t, lines, len(tc.want), "%v", err)
			for i, want := range tc.want {
				assert.True(t, strings.HasPrefix(lines[i], path+": "+want), "%s\nwant %s", lines[i], want)
			}
		})
	}
}

// The error keeps the problem it was made from, so that a caller can read the
// key's path from it.
func TestLoadKeepsTheCause(t *testing.T) {
	_, _, err := load(writeFile(t, "version: 1\nsession: {expires_in: 24}\n"), nil)
	var problem *config.Error
	require.ErrorAs(t, err, &problem)
	assert.Equal(t, "session.expires_in", problem.Path)
}

func TestLoadReportsAFileItCannotRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.yaml")
	_, _, err := load(path, nil)
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.Equal(t, 1, strings.Count(err.Error(), path), "the path once: %v", err)
	assert.ErrorContains(t, err, path+": the configuration file can't be read: ")
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))

	_, _, err = load(t.TempDir(), nil)
	assert.ErrorContains(t, err, "the configuration file can't be read: ", "a directory")
}
