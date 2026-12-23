package service

import (
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/migration"
)

// fileWith returns a configuration file that passes every check, with the
// sections in changes in place of its own. An empty section is left out.
func fileWith(changes map[string]string) string {
	sections := map[string]string{
		"version":  "1",
		"secrets":  "{dir: /run/secrets/behemoth}",
		"database": "{adapter: postgres, dsn: {file: /run/secrets/database-dsn}}",
		"router":   "{base_url: https://auth.example.com}",
		"plugins":  "{emailpassword: {reset: {link_url: https://app.example.com/reset}}}",
	}
	maps.Copy(sections, changes)
	var b strings.Builder
	for _, key := range slices.Sorted(maps.Keys(sections)) {
		if sections[key] != "" {
			b.WriteString(key)
			b.WriteString(": ")
			b.WriteString(sections[key])
			b.WriteString("\n")
		}
	}
	return b.String()
}

func TestPrepare(t *testing.T) {
	cfg, app, err := prepare(writeFile(t, fileWith(nil)), []string{"BEHEMOTH_CONFIG__PLUGINS__USERNAME="}, Builtin())
	require.NoError(t, err)
	assert.Equal(t, "https://auth.example.com", cfg.Router.BaseURL)
	assert.Equal(t, []string{"emailpassword", "username"}, app.Order)
	assert.Equal(t, migration.PathManaged, app.Migration.Path)
	assert.True(t, app.Migration.NoFolder)
	assert.False(t, app.SkipSecretVersions)
}

func TestPreparePassesItsSettingsToTheLibrary(t *testing.T) {
	_, app, err := prepare(writeFile(t, fileWith(map[string]string{
		"skip_secret_versions": "true",
		"migration":            "{path: generate_only, folder: /migrations}",
	})), nil, Builtin())
	require.NoError(t, err)
	assert.True(t, app.SkipSecretVersions)
	assert.Equal(t, migration.PathGenerateOnly, app.Migration.Path)
	assert.Equal(t, "/migrations", app.Migration.FolderPath)
}

// Settings that could look wrong and are not.
func TestPrepareAccepts(t *testing.T) {
	for name, changes := range map[string]map[string]string{
		"no plugins":                       {"plugins": ""},
		"a secret in a plugin's section":   {"plugins": "{oauth: {callback_url: https://auth.example.com/oauth/callback, providers: [{kind: github, client_id: id, client_secret: {env: GITHUB_SECRET}}]}}"},
		"the other database":               {"database": "{adapter: mysql, dsn: {env: AUTH_DSN}}"},
		"a secret version that is missing": {"allow_missing_secret_versions": "[1]"},
		"a token kind and a rule that a plugin declares": {
			"token":      "{ttl_overrides: {password_reset: 10m}}",
			"rate_limit": "{rules: {core.signin.address: {disabled: true}}}",
		},
		"a token that never expires":                {"token": "{ttl_overrides: {password_reset: 0s}}"},
		"an issuer taken from the base URL":         {"jwt": "{audiences: {external: [https://api.example.com]}}"},
		"a mail and an SMS sender":                  {"mail": "{url: https://m.example.com/mail, secret: {env: MAIL}}", "sms": "{url: https://m.example.com/sms, secret: {env: SMS}}"},
		"a base URL on the developer's own machine": {"router": "{base_url: http://localhost:8080, carrier: {cookie_insecure: true}}"},
		"a host and a port to listen on":            {"server": "{address: 'localhost:443'}"},
		"a free port":                               {"server": "{address: '[::1]:0'}"},
		"a delay before the stop":                   {"server": "{shutdown_delay: 5s}"},
		"a smaller body":                            {"server": "{max_body_bytes: 4096}"},
		"no delay before the stop":                  {"server": "{shutdown_delay: 0s}"},
		"a certificate":                             {"server": "{tls: {cert_file: /run/tls/tls.crt, key_file: /run/tls/tls.key}}"},
		"a certificate read every minute":           {"server": "{tls: {cert_file: /run/tls/tls.crt, key_file: /run/tls/tls.key, interval: 1m}}"},
		"an interval of 0":                          {"server": "{tls: {interval: 0s}}"},
		"the debug lines":                           {"log": "{level: debug}"},
		"no level":                                  {"log": "{level: ''}"},
		"a key-value storage":                       {"key_value": "{adapter: redis, url: {file: /run/secrets/redis-url}}"},
		"an empty key-value section":                {"key_value": "null"},
		"a service that may call":                   {"services": "{orders: {key: {dir: /run/secrets/orders}, permissions: ['user:set_password']}}"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := prepare(writeFile(t, fileWith(changes)), nil, Builtin())
			assert.NoError(t, err)
		})
	}
}

// Every problem is a line that starts with the file, which FILE stands for,
// and the key.
func TestPrepareRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		changes map[string]string
		want    []string
	}{
		"no secrets": {map[string]string{"secrets": ""}, []string{"FILE: secrets: it names no source"}},
		"a version of the secret below 1": {map[string]string{"allow_missing_secret_versions": "[2, 0]"}, []string{
			"FILE: allow_missing_secret_versions[1]: 0 is not a version of the master secret: they start at 1"}},
		"missing versions allowed, and not recorded": {map[string]string{"allow_missing_secret_versions": "[2]", "skip_secret_versions": "true"}, []string{
			"FILE: allow_missing_secret_versions: it does nothing while skip_secret_versions is true: remove one of the two"}},
		"no database": {map[string]string{"database": ""}, []string{
			"FILE: database.adapter: it is required: name the database (known: mysql, postgres)",
			"FILE: database.dsn: it is required: name the place of the connection string"}},
		"an unknown database": {map[string]string{"database": "{adapter: postgresql, dsn: {env: AUTH_DSN}}"}, []string{
			`FILE: database.adapter: no database is named "postgresql" (known: mysql, postgres)`}},
		"a negative pool setting": {map[string]string{"database": "{adapter: mysql, dsn: {env: AUTH_DSN}, pool: {max_open_conns: -1}}"}, []string{
			"FILE: database: pool.max_open_conns is negative: -1"}},
		"a key-value section without a key": {map[string]string{"key_value": "{}"}, []string{
			"FILE: key_value.adapter: it is required: name the key-value storage (known: redis)",
			"FILE: key_value.url: it is required: name the place of the storage's URL, such as {file: /run/secrets/redis-url}"}},
		"an unknown key-value storage": {map[string]string{"key_value": "{adapter: memcached, url: {env: KV_URL}}"}, []string{
			`FILE: key_value.adapter: no key-value storage is named "memcached" (known: redis)`}},
		"a key-value URL in the file": {map[string]string{"key_value": "{adapter: redis, url: 'redis://:hunter2@cache'}"}, []string{
			"FILE: key_value.url: "}},
		"a migration folder that nothing uses": {map[string]string{"migration": "{folder: /migrations}"}, []string{
			`FILE: migration: folder is set, and the path "managed" writes no files`}},
		"an address without a port": {map[string]string{"server": "{address: localhost}"}, []string{
			`FILE: server.address: want a host and a port, such as :8080 or 127.0.0.1:8080, got "localhost"`}},
		"no address": {map[string]string{"server": "{address: ''}"}, []string{
			`FILE: server.address: want a host and a port, such as :8080 or 127.0.0.1:8080, got ""`}},
		"a port out of range": {map[string]string{"server": "{address: ':80800'}"}, []string{
			`FILE: server.address: the port "80800" isn't a number from 0 to 65535`}},
		"a port by its name": {map[string]string{"server": "{address: ':http'}"}, []string{
			`FILE: server.address: the port "http" isn't a number from 0 to 65535`}},
		"durations that aren't positive": {map[string]string{"server": "{read_header_timeout: 0s, read_timeout: 0s, write_timeout: 0s, idle_timeout: 0s, shutdown_timeout: -1s}"}, []string{
			"FILE: server.read_header_timeout: it is 0s, and has to be positive: with 0, net/http waits for the headers as long as for the whole request",
			"FILE: server.read_timeout: it is 0s, and has to be positive: with 0, a client has no limit on the time it takes to send a request",
			"FILE: server.write_timeout: it is 0s, and has to be positive: with 0, a response has no deadline",
			"FILE: server.idle_timeout: it is 0s, and has to be positive: with 0, net/http closes an idle connection after read_timeout",
			"FILE: server.shutdown_timeout: it is -1s, and has to be positive: with 0, a stop would drop the requests in progress"}},
		"a negative delay": {map[string]string{"server": "{shutdown_delay: -1s}"}, []string{
			"FILE: server.shutdown_delay: it is -1s, and can't be negative"}},
		"no body": {map[string]string{"server": "{max_body_bytes: 0}"}, []string{
			"FILE: server.max_body_bytes: it is 0, and has to be positive: with 0, every request with a body would get 413"}},
		"a negative body size": {map[string]string{"server": "{max_body_bytes: -1}"}, []string{
			"FILE: server.max_body_bytes: it is -1, and has to be positive"}},
		"a certificate without its key": {map[string]string{"server": "{tls: {cert_file: /run/tls/tls.crt}}"}, []string{
			"FILE: server.tls.key_file: it is required with cert_file: set both files, or neither to serve plain HTTP"}},
		"a key without its certificate": {map[string]string{"server": "{tls: {key_file: /run/tls/tls.key}}"}, []string{
			"FILE: server.tls.cert_file: it is required with key_file"}},
		"relative paths": {map[string]string{"server": "{tls: {cert_file: tls.crt, key_file: ./tls.key}}"}, []string{
			`FILE: server.tls.cert_file: want an absolute path, got "tls.crt": a relative one would depend on the working directory`,
			`FILE: server.tls.key_file: want an absolute path, got "./tls.key"`}},
		"a negative interval": {map[string]string{"server": "{tls: {cert_file: /c, key_file: /k, interval: -1s}}"}, []string{
			"FILE: server.tls.interval: it is -1s, and can't be negative"}},
		"an interval without files": {map[string]string{"server": "{tls: {interval: 1m}}"}, []string{
			"FILE: server.tls.interval: it does nothing without cert_file and key_file: set them, or remove it"}},
		"a negative interval without files": {map[string]string{"server": "{tls: {interval: -1s}}"}, []string{
			"FILE: server.tls.interval: it is -1s, and can't be negative"}},
		"a level in capitals": {map[string]string{"log": "{level: DEBUG}"}, []string{
			`FILE: log.level: want debug, info, warn, or error, got "DEBUG"`}},
		"no base URL": {map[string]string{"router": ""}, []string{
			"FILE: router.base_url: it is required: set the address that browsers reach the service at"}},
		"a base URL with a path": {map[string]string{"router": "{base_url: https://example.com/auth}"}, []string{
			`FILE: router.base_url: "https://example.com/auth": want a scheme and a host`}},
		"an origin without a scheme": {map[string]string{"router": "{base_url: https://auth.example.com, trusted_origins: [https://app.example.com, app.example.com]}"}, []string{
			`FILE: router.trusted_origins[1]: "app.example.com": want a scheme and a host`}},
		"a proxy that is not a block": {map[string]string{"router": "{base_url: https://auth.example.com, trusted_proxies: [10.0.0.1]}"}, []string{
			`FILE: router.trusted_proxies: invalid trusted proxy CIDR "10.0.0.1"`}},
		"an unknown delivery": {map[string]string{"router": "{base_url: https://auth.example.com, carrier: {delivery: cookies}}"}, []string{
			`FILE: router.carrier: RouterConfig.Carrier.Delivery "cookies" is not a known delivery`}},
		"a negative session age":    {map[string]string{"session": "{fresh_age: -1s}"}, []string{"FILE: session: SessionConfig.FreshAge is negative: -1s"}},
		"an unknown kind of JWT":    {map[string]string{"jwt": "{ttl: {externl: 5m}}"}, []string{`FILE: jwt: JWTConfig.TTL names the kind "externl"`}},
		"a short salt":              {map[string]string{"password": "{salt_length: 2}"}, []string{"FILE: password: the password hash params are invalid: SaltLength 2 is under 16 bytes"}},
		"a negative password limit": {map[string]string{"password_limit": "{max_concurrent: -1}"}, []string{"FILE: password_limit: the password limit is invalid: MaxConcurrent -1"}},
		"retention without a purge": {map[string]string{"purge": "{interval: 0s, keep_tokens: 24h}"}, []string{"FILE: purge: PurgeConfig sets how long rows are kept and no Interval"}},
		"a negative timeout":        {map[string]string{"outbound": "{timeout: -1s}"}, []string{"FILE: outbound: outbound.Options.Timeout is negative: -1s"}},
		"a mail section without a URL": {map[string]string{"mail": "{secret: {env: MAIL}}"}, []string{
			"FILE: mail: PostOptions.URL is empty"}},
		"an SMS section without a secret": {map[string]string{"sms": "{url: https://m.example.com/sms}"}, []string{
			"FILE: sms: PostOptions.Secret is nil"}},
		"a token kind that nothing declares": {map[string]string{"token": "{ttl_overrides: {magic_lnk: 1m, pasword_reset: 1m}}"}, []string{
			"FILE: token.ttl_overrides.magic_lnk: no plugin in the file has tokens of this kind",
			"FILE: token.ttl_overrides.pasword_reset: no plugin in the file has tokens of this kind"}},
		"a negative token lifetime": {map[string]string{"token": "{ttl_overrides: {password_reset: -1m}}"}, []string{
			"FILE: token.ttl_overrides.password_reset: the lifetime is negative: -1m0s"}},
		"a rule that nothing declares": {map[string]string{"rate_limit": "{rules: {core.signin.adress: {disabled: true}}}"}, []string{
			`FILE: rate_limit.rules["core.signin.adress"]: no rule has this name`}},
		"services that can't call": {map[string]string{"services": "{Orders: {key: {env: K}, permissions: ['user:set_password']}, billing: , reports: {key: {env: K}}}"}, []string{
			"FILE: services.Orders: a service's name is lowercase snake case of at most 64 characters",
			"FILE: services.billing: Key is not set",
			"FILE: services.reports: Permissions is empty"}},
		"a service's permissions that don't exist": {map[string]string{"services": "{orders: {key: {env: K}, permissions: ['user:set_pasword']}, reports: {key: {env: K}, permissions: ['session:read']}}"}, []string{
			`FILE: services.orders: Permissions names "user:set_pasword", which no plugin in use declares`,
			`FILE: services.reports: Permissions names "session:read", a self-service permission`}},
		"a service's key in the file": {map[string]string{"services": "{orders: {key: bhsvc_hunter2, permissions: ['user:set_password']}}"}, []string{
			"FILE: services.orders.key: want {file: <path>}, {dir: <path>} or {env: <variable>}, got a string"}},
		"a plugin that doesn't exist": {map[string]string{"plugins": "{magiclnk: }"}, []string{
			`FILE: plugins: no plugin is named "magiclnk"; the plugins are: emailpassword,`}},
		"a plugin whose needs the file lacks": {map[string]string{"plugins": "{username: }"}, []string{
			`FILE: plugins: username needs the plugin "emailpassword", and the file has no section for it`}},
		"a wrong value in a plugin's section": {map[string]string{"plugins": "{magiclink: {ttl: 5, link: x}}"}, []string{
			"FILE: plugins.magiclink.link: unknown key",
			"FILE: plugins.magiclink.ttl: want a duration"}},
		"an option that a plugin refuses": {map[string]string{"plugins": "{magiclink: {link_url: /magic}}"}, []string{
			`FILE: plugins: magiclink.Options.Validate: Options.LinkURL "/magic" is not an absolute`}},
		"problems of the sections and the plugins": {map[string]string{"session": "{fresh_age: -1s}", "plugins": "{magiclnk: }"}, []string{
			"FILE: session: ", "FILE: plugins: no plugin is named"}},
	} {
		t.Run(name, func(t *testing.T) {
			path := writeFile(t, fileWith(tc.changes))
			cfg, app, err := prepare(path, nil, Builtin())
			require.Error(t, err)
			assert.Nil(t, cfg)
			assert.Nil(t, app)
			assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
			lines := strings.Split(strings.ReplaceAll(err.Error(), path, "FILE"), "\n")
			require.Len(t, lines, len(tc.want), "%v", err)
			for i, want := range tc.want {
				assert.True(t, strings.HasPrefix(lines[i], want), "%s\nwant %s", lines[i], want)
			}
		})
	}
}

// A file that can't be loaded is the only problem: there is nothing to check.
func TestPrepareStopsAtAFileItCannotLoad(t *testing.T) {
	path := writeFile(t, "version: 2\n")
	cfg, app, err := prepare(path, nil, Builtin())
	assert.Nil(t, cfg)
	assert.Nil(t, app)
	assert.ErrorContains(t, err, path+": version is 2, and this service reads files of version 1 only")
	assert.NotContains(t, err.Error(), "database")
}

// A problem that a variable caused names the variable, for a plugin's option
// too, whose path BuildPlugins gives without "plugins.".
func TestPrepareNamesTheVariable(t *testing.T) {
	path := writeFile(t, fileWith(nil))
	_, _, err := prepare(path, []string{
		"BEHEMOTH_CONFIG__DATABASE__ADAPTER=oracle",
		"BEHEMOTH_CONFIG__PLUGINS__EMAILPASSWORD__MIN_PASSWORD_LENGTH=long",
		"BEHEMOTH_CONFIG__SESSION__FRESH_AGE=-1s",
		"BEHEMOTH_CONFIG__SERVER__IDLE_TIMEOUT=0s",
		"BEHEMOTH_CONFIG__SERVICES__ORDERS={key: {env: ORDERS_KEY}}",
	}, Builtin())
	require.Error(t, err)
	lines := strings.Split(err.Error(), "\n")
	require.Len(t, lines, 5, "%v", err)
	assert.True(t, strings.HasPrefix(lines[0], `BEHEMOTH_CONFIG__DATABASE__ADAPTER: database.adapter: no database is named "oracle"`), lines[0])
	assert.True(t, strings.HasPrefix(lines[1], "BEHEMOTH_CONFIG__SERVER__IDLE_TIMEOUT: server.idle_timeout: it is 0s"), lines[1])
	assert.Equal(t, path+": session: SessionConfig.FreshAge is negative: -1s (the environment sets a part of it: BEHEMOTH_CONFIG__SESSION__FRESH_AGE)", lines[2])
	assert.True(t, strings.HasPrefix(lines[3], "BEHEMOTH_CONFIG__SERVICES__ORDERS: services.orders: Permissions is empty"), lines[3])
	assert.True(t, strings.HasPrefix(lines[4], "BEHEMOTH_CONFIG__PLUGINS__EMAILPASSWORD__MIN_PASSWORD_LENGTH: plugins.emailpassword.min_password_length: want a whole number"), lines[4])
}

// reservedPlugin has the name that Prepare keeps for the application.
type reservedPlugin struct{ core.Plugin }

func (reservedPlugin) Meta() core.PluginMeta { return core.PluginMeta{Name: "app"} }

// A conflict that only Prepare sees, here in a plugin of a custom build.
func TestPrepareReportsAConflictBetweenPlugins(t *testing.T) {
	parts := Builtin()
	parts.Plugins = append(parts.Plugins, core.PluginFactory{
		Name:  "app",
		Build: func(core.FactoryInput) (core.Plugin, error) { return reservedPlugin{}, nil },
	})
	path := writeFile(t, fileWith(map[string]string{"plugins": "{app: }"}))
	_, _, err := prepare(path, nil, parts)
	assert.ErrorContains(t, err, path+`: plugins: plugin name "app" is the application's name`)
}

// Each value of log.level is a level of log/slog.
func TestLogLevel(t *testing.T) {
	for value, want := range map[string]slog.Level{
		"debug": slog.LevelDebug, "info": slog.LevelInfo, "": slog.LevelInfo,
		"warn": slog.LevelWarn, "error": slog.LevelError,
	} {
		level, ok := Log{Level: value}.level()
		assert.True(t, ok, value)
		assert.Equal(t, want, level, value)
	}
	_, ok := Log{Level: "warning"}.level()
	assert.False(t, ok)
}
