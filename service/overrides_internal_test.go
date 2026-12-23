package service

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/secretsource"
)

// overriddenFile is the file that the variables of the tests change.
const overriddenFile = `
version: 1
database:
  adapter: postgres
  dsn: {file: /run/secrets/database-dsn}
  pool: {max_open_conns: 20}
router:
  trusted_origins: [https://app.example.com]
session: {expires_in: 24h}
plugins:
  magiclink: {ttl: 10m}
  username:
`

func TestLoadOverrides(t *testing.T) {
	for name, tc := range map[string]struct {
		environ []string
		check   func(t *testing.T, cfg *Config)
	}{
		"one key, and not its neighbors": {[]string{"BEHEMOTH_CONFIG__DATABASE__ADAPTER=mysql"}, func(t *testing.T, cfg *Config) {
			assert.Equal(t, "mysql", cfg.Database.Adapter)
			assert.Equal(t, secretsource.File{Path: "/run/secrets/database-dsn"}, cfg.Database.DSN)
			assert.Equal(t, 20, cfg.Database.Pool.MaxOpenConns)
		}},
		"a key with an underscore, two levels down": {[]string{"BEHEMOTH_CONFIG__DATABASE__POOL__MAX_OPEN_CONNS=7"}, func(t *testing.T, cfg *Config) {
			assert.Equal(t, 7, cfg.Database.Pool.MaxOpenConns)
		}},
		"a list replaces the file's": {[]string{"BEHEMOTH_CONFIG__ROUTER__TRUSTED_ORIGINS=[https://a.example.com, https://b.example.com]"}, func(t *testing.T, cfg *Config) {
			assert.Equal(t, []string{"https://a.example.com", "https://b.example.com"}, cfg.Router.TrustedOrigins)
		}},
		"a map replaces the file's": {[]string{"BEHEMOTH_CONFIG__DATABASE={adapter: mysql}"}, func(t *testing.T, cfg *Config) {
			assert.Equal(t, "mysql", cfg.Database.Adapter)
			assert.Nil(t, cfg.Database.DSN)
		}},
		"a secret's reference": {[]string{"BEHEMOTH_CONFIG__DATABASE__DSN={env: AUTH_DSN}"}, func(t *testing.T, cfg *Config) {
			assert.Equal(t, secretsource.Variable{Name: "AUTH_DSN"}, cfg.Database.DSN)
		}},
		"a section that the file lacks": {[]string{"BEHEMOTH_CONFIG__PURGE__INTERVAL=10m"}, func(t *testing.T, cfg *Config) {
			assert.Equal(t, 10*time.Minute, cfg.Purge.Interval)
		}},
		"a service of its own, in parts": {[]string{"BEHEMOTH_CONFIG__SERVICES__ORDERS__KEY={env: ORDERS_KEY}", "BEHEMOTH_CONFIG__SERVICES__ORDERS__PERMISSIONS=['user:set_password']"}, func(t *testing.T, cfg *Config) {
			assert.Equal(t, map[string]core.ServiceConfig{"orders": {
				Key: secretsource.Variable{Name: "ORDERS_KEY"}, Permissions: []core.Permission{"user:set_password"},
			}}, cfg.Services)
		}},
		"a top-level key": {[]string{"BEHEMOTH_CONFIG__SKIP_SECRET_VERSIONS=true"}, func(t *testing.T, cfg *Config) {
			assert.True(t, cfg.SkipSecretVersions)
		}},
		"an option of a plugin": {[]string{"BEHEMOTH_CONFIG__PLUGINS__MAGICLINK__TTL=5m"}, func(t *testing.T, cfg *Config) {
			assert.Equal(t, map[string]any{"magiclink": map[string]any{"ttl": "5m"}, "username": nil}, cfg.Plugins)
		}},
		"an option of a plugin that a variable turns on": {[]string{"BEHEMOTH_CONFIG__PLUGINS__TWOFACTOR__ISSUER=Example", "BEHEMOTH_CONFIG__PLUGINS__TWOFACTOR="}, func(t *testing.T, cfg *Config) {
			assert.Equal(t, map[string]any{"issuer": "Example"}, cfg.Plugins["twofactor"])
		}},
		"an option of a plugin in a variable's list of plugins": {[]string{"BEHEMOTH_CONFIG__PLUGINS={twofactor: }", "BEHEMOTH_CONFIG__PLUGINS__TWOFACTOR__ISSUER=Example"}, func(t *testing.T, cfg *Config) {
			assert.Equal(t, map[string]any{"twofactor": map[string]any{"issuer": "Example"}}, cfg.Plugins)
		}},
		"an option of a plugin whose section is empty": {[]string{"BEHEMOTH_CONFIG__PLUGINS__USERNAME__MIN_LENGTH=4"}, func(t *testing.T, cfg *Config) {
			assert.Equal(t, map[string]any{"min_length": 4}, cfg.Plugins["username"])
		}},
		"an empty value is an empty key": {[]string{"BEHEMOTH_CONFIG__SESSION__EXPIRES_IN=", "BEHEMOTH_CONFIG__PLUGINS__TWOFACTOR="}, func(t *testing.T, cfg *Config) {
			assert.Zero(t, cfg.Session.ExpiresIn)
			assert.Equal(t, map[string]any{"magiclink": map[string]any{"ttl": "10m"}, "username": nil, "twofactor": nil}, cfg.Plugins)
		}},
		"a value with an equals sign": {[]string{"BEHEMOTH_CONFIG__MAIL__URL=https://mail.example.com/?a=b"}, func(t *testing.T, cfg *Config) {
			assert.Equal(t, "https://mail.example.com/?a=b", cfg.Mail.URL)
		}},
		"a key wins over its section, in any order": {[]string{
			"BEHEMOTH_CONFIG__DATABASE__ADAPTER=sqlite", "BEHEMOTH_CONFIG__DATABASE={adapter: mysql, pool: {max_open_conns: 3}}",
		}, func(t *testing.T, cfg *Config) {
			assert.Equal(t, "sqlite", cfg.Database.Adapter)
			assert.Equal(t, 3, cfg.Database.Pool.MaxOpenConns)
		}},
		"variables without the prefix": {[]string{"BEHEMOTH_PORT=tcp://10.0.0.1:80", "BEHEMOTH_CONFIG_PORT=1", "BEHEMOTH_CONFIG=x", "PATH=/bin"}, func(t *testing.T, cfg *Config) {
			want, _, err := load(writeFile(t, overriddenFile), nil)
			require.NoError(t, err)
			assert.Equal(t, want, cfg)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, _, err := load(writeFile(t, overriddenFile), tc.environ)
			require.NoError(t, err)
			tc.check(t, cfg)
		})
	}
}

// An error about a value that a variable set starts with the variable, and
// FILE stands for the file's path. No error shows the value of hunter2.
func TestLoadReportsOverrides(t *testing.T) {
	for name, tc := range map[string]struct {
		environ []string
		want    []string
	}{
		"a wrong value": {[]string{"BEHEMOTH_CONFIG__SESSION__EXPIRES_IN=24"}, []string{
			`BEHEMOTH_CONFIG__SESSION__EXPIRES_IN: session.expires_in: want a duration such as "15m" or "72h", got 24`}},
		"a wrong value in a list": {[]string{"BEHEMOTH_CONFIG__ROUTER__TRUSTED_ORIGINS=[https://a.example.com, 1]"}, []string{
			"BEHEMOTH_CONFIG__ROUTER__TRUSTED_ORIGINS: router.trusted_origins[1]: want a string"}},
		"a wrong value in a section": {[]string{"BEHEMOTH_CONFIG__SESSION={expires_in: 24}"}, []string{
			"BEHEMOTH_CONFIG__SESSION: session.expires_in: want a duration"}},
		"a wrong value under a rule's name": {[]string{"BEHEMOTH_CONFIG__RATE_LIMIT__RULES={core.signin.address: {timeout: 1}}"}, []string{
			`BEHEMOTH_CONFIG__RATE_LIMIT__RULES: rate_limit.rules["core.signin.address"].timeout: want a duration`}},
		"the closest of two variables": {[]string{"BEHEMOTH_CONFIG__SESSION={fresh_age: 1m}", "BEHEMOTH_CONFIG__SESSION__EXPIRES_IN=24"}, []string{
			"BEHEMOTH_CONFIG__SESSION__EXPIRES_IN: session.expires_in: want a duration"}},
		"a path that names no key": {[]string{"BEHEMOTH_CONFIG__DATABASE__ADAPTOR=mysql"}, []string{
			"BEHEMOTH_CONFIG__DATABASE__ADAPTOR: database.adaptor: unknown key (known keys: adapter, dsn, pool)"}},
		"one underscore between the parts": {[]string{"BEHEMOTH_CONFIG__DATABASE_ADAPTER=mysql"}, []string{
			"BEHEMOTH_CONFIG__DATABASE_ADAPTER: database_adapter: unknown key"}},
		"a key below a key": {[]string{"BEHEMOTH_CONFIG__DATABASE__ADAPTER__NAME=mysql"}, []string{
			"BEHEMOTH_CONFIG__DATABASE__ADAPTER__NAME: database.adapter is not a map of keys, so the variable can't set a key in it"}},
		"an option of a plugin without a section": {[]string{"BEHEMOTH_CONFIG__PLUGINS__TWOFACTOR__ISSUER=Example"}, []string{
			`BEHEMOTH_CONFIG__PLUGINS__TWOFACTOR__ISSUER: the plugin "twofactor" has no section, and an option alone doesn't turn a plugin on: add the section to the file, or set BEHEMOTH_CONFIG__PLUGINS__TWOFACTOR too`}},
		"a secret's second place": {[]string{"BEHEMOTH_CONFIG__DATABASE__DSN__ENV=AUTH_DSN"}, []string{
			"FILE: database.dsn: want {file: <path>}, {dir: <path>} or {env: <variable>}, got more than one key (the environment sets a part of it: BEHEMOTH_CONFIG__DATABASE__DSN__ENV)"}},
		"the version": {[]string{"BEHEMOTH_CONFIG__VERSION=2"}, []string{
			"BEHEMOTH_CONFIG__VERSION: a variable can't set version, which says how the file is written"}},
		"a lowercase name": {[]string{"BEHEMOTH_CONFIG__database__adapter=mysql"}, []string{
			"BEHEMOTH_CONFIG__database__adapter: the name of an override holds only uppercase letters, digits, and underscores"}},
		"a rule's name in the variable's": {[]string{"BEHEMOTH_CONFIG__RATE_LIMIT__RULES__CORE.SIGNIN.ADDRESS={}"}, []string{
			"BEHEMOTH_CONFIG__RATE_LIMIT__RULES__CORE.SIGNIN.ADDRESS: the name of an override holds only uppercase letters"}},
		"the prefix alone": {[]string{"BEHEMOTH_CONFIG__=x"}, []string{"BEHEMOTH_CONFIG__: the name has an empty part"}},
		"an empty part":    {[]string{"BEHEMOTH_CONFIG__DATABASE____ADAPTER=x"}, []string{"BEHEMOTH_CONFIG__DATABASE____ADAPTER: the name has an empty part"}},
		"a value that is not YAML": {[]string{"BEHEMOTH_CONFIG__DATABASE__DSN=*hunter2"}, []string{
			"BEHEMOTH_CONFIG__DATABASE__DSN: the value is not valid YAML: put a string that holds YAML's own characters in quotes"}},
		"a value with two documents": {[]string{"BEHEMOTH_CONFIG__DATABASE__ADAPTER=mysql\n---\npostgres"}, []string{
			"BEHEMOTH_CONFIG__DATABASE__ADAPTER: there is a second YAML document"}},
		"a secret instead of its place": {[]string{"BEHEMOTH_CONFIG__DATABASE__DSN=postgres://app:hunter2@db/app"}, []string{
			"BEHEMOTH_CONFIG__DATABASE__DSN: database.dsn: want {file: <path>}"}},
		"several, next to one of the file": {[]string{"BEHEMOTH_CONFIG__SESSION__FRESH_AGE=1", "BEHEMOTH_CONFIG__VERSION=2", "BEHEMOTH_CONFIG__EXTRA={}"}, []string{
			"BEHEMOTH_CONFIG__VERSION: ", "BEHEMOTH_CONFIG__EXTRA: extra: unknown key", "BEHEMOTH_CONFIG__SESSION__FRESH_AGE: session.fresh_age: "}},
	} {
		t.Run(name, func(t *testing.T) {
			path := writeFile(t, overriddenFile)
			cfg, _, err := load(path, tc.environ)
			require.Error(t, err)
			assert.Nil(t, cfg)
			assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
			assert.NotContains(t, err.Error(), "hunter2")
			lines := strings.Split(strings.ReplaceAll(err.Error(), path, "FILE"), "\n")
			require.Len(t, lines, len(tc.want), "%v", err)
			for i, want := range tc.want {
				assert.True(t, strings.HasPrefix(lines[i], want), "%s\nwant %s", lines[i], want)
			}
		})
	}
}

// The same rule without a plugins section, and with one that isn't a map.
func TestLoadNeedsThePluginsSectionForAnOption(t *testing.T) {
	environ := []string{"BEHEMOTH_CONFIG__PLUGINS__TWOFACTOR__ISSUER=Example"}
	for _, file := range []string{"version: 1\n", "version: 1\nplugins:\n"} {
		_, _, err := load(writeFile(t, file), environ)
		assert.ErrorContains(t, err, `the plugin "twofactor" has no section`, file)
	}
	_, _, err := load(writeFile(t, "version: 1\nplugins: [twofactor]\n"), environ)
	assert.ErrorContains(t, err, "plugins is not a map of keys, so the variable can't set a key in it")
}

// A problem of the file stays the file's when a variable sets a key whose
// name only starts the same.
func TestLoadKeepsAFileProblemApartFromAnOverride(t *testing.T) {
	path := writeFile(t, "version: 1\npassword_limit: {max_wait: 1}\n")
	_, _, err := load(path, []string{"BEHEMOTH_CONFIG__PASSWORD={iterations: 2}"})
	assert.ErrorContains(t, err, path+": password_limit.max_wait: want a duration")
	assert.NotContains(t, err.Error(), "BEHEMOTH_CONFIG__")
}

// A variable that can't be applied leaves the file's value in place, so a
// problem with that value is the file's.
func TestLoadBlamesTheFileWhenTheOverrideIsSkipped(t *testing.T) {
	path := writeFile(t, "version: 1\nsession: {expires_in: 24}\n")
	_, _, err := load(path, []string{"BEHEMOTH_CONFIG__SESSION__EXPIRES_IN=[1h"})
	require.Error(t, err)
	lines := strings.Split(err.Error(), "\n")
	require.Len(t, lines, 2, "%v", err)
	assert.True(t, strings.HasPrefix(lines[0], "BEHEMOTH_CONFIG__SESSION__EXPIRES_IN: the value is not valid YAML"), lines[0])
	assert.True(t, strings.HasPrefix(lines[1], path+": session.expires_in: want a duration"), lines[1])
}

// The source also places the problems of a later check, which gives the
// key's path the same way.
func TestSourceNamesThePlaceOfALaterProblem(t *testing.T) {
	path := writeFile(t, overriddenFile)
	_, src, err := load(path, []string{"BEHEMOTH_CONFIG__PLUGINS__MAGICLINK__TTL=0s"})
	require.NoError(t, err)
	at := func(key string) string {
		return src.problems(&config.Error{Path: key, Err: assert.AnError})[0].Error()
	}
	assert.Equal(t, "BEHEMOTH_CONFIG__PLUGINS__MAGICLINK__TTL: plugins.magiclink.ttl: "+assert.AnError.Error(), at("plugins.magiclink.ttl"))
	assert.Equal(t, path+": plugins.magiclink.link_url: "+assert.AnError.Error(), at("plugins.magiclink.link_url"))
}
