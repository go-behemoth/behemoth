package service_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/service"
)

// TestConfigKeys compares the keys of the configuration file with the saved
// list. A file that uses a key fails at start once the key is renamed or
// removed, so a change to the list needs a CHANGELOG entry. The keys below
// plugins.* are in the lists of the plugins' own packages.
func TestConfigKeys(t *testing.T) {
	keys, err := config.Keys(service.Config{})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"allow_missing_secret_versions[]",
		"audit.omit_ip_and_agent",
		"database.adapter",
		"database.dsn",
		"database.pool.conn_max_idle_time",
		"database.pool.conn_max_lifetime",
		"database.pool.max_idle_conns",
		"database.pool.max_open_conns",
		"jwt.audiences.*[]",
		"jwt.issuer",
		"jwt.jwks_path",
		"jwt.ttl.*",
		"key_value.adapter",
		"key_value.url",
		"log.level",
		"mail.secret",
		"mail.timeout",
		"mail.url",
		"migration.folder",
		"migration.leave[]",
		"migration.path",
		"outbound.follow_redirects",
		"outbound.timeout",
		"outbound.user_agent",
		"password.iterations",
		"password.key_length",
		"password.memory_kib",
		"password.parallelism",
		"password.salt_length",
		"password_limit.max_concurrent",
		"password_limit.max_wait",
		"plugins.*",
		"purge.interval",
		"purge.keep_audit_events",
		"purge.keep_sessions",
		"purge.keep_tokens",
		"rate_limit.failure_mode",
		"rate_limit.rules.*.disabled",
		"rate_limit.rules.*.failure_mode",
		"rate_limit.rules.*.limit.max",
		"rate_limit.rules.*.limit.window",
		"rate_limit.rules.*.timeout",
		"rate_limit.timeout",
		"router.base_path",
		"router.base_url",
		"router.carrier.cookie_domain",
		"router.carrier.cookie_insecure",
		"router.carrier.cookie_name",
		"router.carrier.cookie_same_site",
		"router.carrier.delivery",
		"router.client_ip_header",
		"router.request_id_header",
		"router.trusted_origins[]",
		"router.trusted_proxies[]",
		"secrets.dir",
		"secrets.env.current",
		"secrets.env.secrets",
		"secrets.interval",
		"server.address",
		"server.idle_timeout",
		"server.max_body_bytes",
		"server.read_header_timeout",
		"server.read_timeout",
		"server.shutdown_delay",
		"server.shutdown_timeout",
		"server.tls.cert_file",
		"server.tls.interval",
		"server.tls.key_file",
		"server.write_timeout",
		"services.*.key",
		"services.*.permissions[]",
		"session.cache_failure_mode",
		"session.cache_timeout",
		"session.capture_ip_and_agent",
		"session.evict_oldest_on_limit",
		"session.expires_in",
		"session.fresh_age",
		"session.max_concurrent",
		"session.pending_expires_in",
		"session.unversioned_cache_ttl",
		"session.update_age",
		"session.versioned_cache_ttl",
		"skip_secret_versions",
		"sms.secret",
		"sms.timeout",
		"sms.url",
		"token.ttl_overrides.*",
		"version",
	}, keys)
}

// Every field of BootConfig and PrepareConfig has a section in the file, or a
// reason here for having none. A field added to either struct fails the test
// until somebody decides which.
func TestEveryLibrarySettingHasAKeyOrAReason(t *testing.T) {
	const noKey = "no key: "
	settings := map[string]string{
		"BootConfig.Crypto":                     "secrets, password, password_limit",
		"BootConfig.KV":                         "key_value",
		"BootConfig.RateLimit":                  "rate_limit",
		"BootConfig.Session":                    "session",
		"BootConfig.Token":                      "token",
		"BootConfig.AllowMissingSecretVersions": "allow_missing_secret_versions",
		"BootConfig.Services":                   "services",
		"BootConfig.Purge":                      "purge",
		"BootConfig.Audit":                      "audit",
		"BootConfig.JWT":                        "jwt",
		"BootConfig.Mail":                       "mail",
		"BootConfig.SMS":                        "sms",
		"BootConfig.Outbound":                   "outbound",
		"BootConfig.Router":                     "router",
		"PrepareConfig.Migration":               "migration",
		"PrepareConfig.SkipSecretVersions":      "skip_secret_versions",

		"BootConfig.CheckOnly":                  noKey + "config validate -database sets it",
		"BootConfig.Telemetry":                  "log",
		"BootConfig.HTTP":                       noKey + "the service builds it",
		"BootConfig.Hooks":                      noKey + "hook handlers are code, which a plugin of a custom build registers",
		"BootConfig.AllowUnenforcedForeignKeys": noKey + "it is for SQLite, which the service has no opener for",
		"PrepareConfig.AppName":                 noKey + "it names the owner of Schema and Hooks, which the service leaves empty, so Prepare uses \"app\"",
		"PrepareConfig.Schema":                  noKey + "tables are code, which a plugin of a custom build declares",
		"PrepareConfig.Migrations":              noKey + "custom migrations are code, and the managed path without a folder refuses them",
	}

	keys := map[string]bool{}
	cfg := reflect.TypeFor[service.Config]()
	for i := range cfg.NumField() {
		keys[cfg.Field(i).Tag.Get("config")] = true
	}
	for _, typ := range []reflect.Type{reflect.TypeFor[engine.BootConfig](), reflect.TypeFor[engine.PrepareConfig]()} {
		for i := range typ.NumField() {
			name := typ.Name() + "." + typ.Field(i).Name
			setting, ok := settings[name]
			delete(settings, name)
			if !ok {
				t.Errorf("%s has no section in service.Config, and no reason in this test", name)
				continue
			}
			if strings.HasPrefix(setting, noKey) {
				continue
			}
			for _, key := range strings.Split(setting, ", ") {
				assert.True(t, keys[key], "%s: service.Config has no key %q", name, key)
			}
		}
	}
	assert.Empty(t, settings, "fields that neither struct has anymore")
}
