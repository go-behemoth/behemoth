package service

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/secretsource"
	"github.com/go-behemoth/behemoth/storage/database"
	"github.com/go-behemoth/behemoth/storage/keyvalue"
)

// prepare loads the configuration file at path with the overrides of the
// environment (environ), checks it, and builds its plugins into the app that
// engine.Boot takes. It opens no connection and reads no
// secret, so a file can be checked on a machine that has neither.
//
// parts are the plugins and the storages that the file can name. prepare joins
// every problem it finds in one error, each naming the file or the variable to
// correct.
//
// engine.Boot checks more, such as the mail sender that a plugin needs, and
// a cookie setting that doesn't fit the base URL.
func prepare(path string, environ []string, parts Components) (*Config, *engine.PreparedApp, error) {
	cfg, src, err := load(path, environ)
	if err != nil {
		return nil, nil, err
	}
	found := cfg.check(parts)

	var app *engine.PreparedApp
	plugins, err := engine.BuildPlugins(parts.Plugins, cfg.Plugins, config.With(secretsource.Decode))
	if err != nil {
		found = append(found, pluginProblems(err)...)
	} else {
		app, err = engine.Prepare(plugins, engine.PrepareConfig{
			Migration:          cfg.Migration.migrationConfig(),
			SkipSecretVersions: cfg.SkipSecretVersions,
		})
		if err != nil {
			found = append(found, at("plugins", err))
		} else {
			found = append(found, cfg.checkNames(app)...)
		}
	}
	if len(found) > 0 {
		return nil, nil, errors.Join(src.problems(errors.Join(found...))...)
	}
	return cfg, app, nil
}

// at returns the problem err with the value at the key path, in the form that
// source.problems finds the value's place by. It leaves out the name of the
// Go function that a configuration error starts with.
func at(path string, err error) error {
	var domain *errs.DomainError
	if errors.As(err, &domain) && domain.Op != "" {
		if text, ok := strings.CutPrefix(err.Error(), domain.Op+": "); ok {
			err = errors.New(text)
		}
	}
	return &config.Error{Path: path, Err: err}
}

// atf is at with a message of the service's own.
func atf(path, format string, args ...any) error {
	return &config.Error{Path: path, Err: fmt.Errorf(format, args...)}
}

// pluginProblems returns the problems of engine.BuildPlugins (err), with
// paths from the top of the file: BuildPlugins starts a path with the
// plugin's name.
func pluginProblems(err error) []error {
	list := []error{err}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		list = joined.Unwrap()
	}
	for i, p := range list {
		var key *config.Error
		if errors.As(p, &key) {
			list[i] = &config.Error{Path: "plugins." + key.Path, Err: key.Err}
		} else {
			list[i] = at("plugins", p)
		}
	}
	return list
}

// check returns the problems of c's sections, except the plugins': a missing
// setting that the service needs, and a value that can't work. parts
// holds the storages that c can name.
func (c *Config) check(parts Components) []error {
	var found []error
	section := func(path string, err error) {
		if err != nil {
			found = append(found, at(path, err))
		}
	}

	section("secrets", c.Secrets.Validate())
	for i, v := range c.AllowMissingSecretVersions {
		if v < 1 {
			found = append(found, atf(fmt.Sprintf("allow_missing_secret_versions[%d]", i), "%d is not a version of the master secret: they start at 1", v))
		}
	}
	if c.SkipSecretVersions && len(c.AllowMissingSecretVersions) > 0 {
		found = append(found, atf("allow_missing_secret_versions", "it does nothing while skip_secret_versions is true: remove one of the two"))
	}

	found = append(found, c.checkDatabase(parts.Databases)...)
	found = append(found, c.checkKeyValue(parts.KeyValueStorages)...)
	section("migration", c.Migration.Validate())
	found = append(found, c.checkServer()...)
	if _, ok := c.Log.level(); !ok {
		found = append(found, atf("log.level", "want debug, info, warn, or error, got %q", c.Log.Level))
	}
	found = append(found, c.checkRouter()...)
	section("session", c.Session.Validate())
	jwt := c.JWT.WithDefaults()
	if jwt.Issuer == "" {
		jwt.Issuer = c.Router.BaseURL // as engine.Boot does
	}
	section("jwt", jwt.Validate())
	// The constructor is what checks these two. The hasher isn't used, so it
	// needs no keys.
	_, err := crypto.NewArgon2idHasher(c.Password, crypto.PasswordLimit{}, nil, nil)
	section("password", err)
	_, err = crypto.NewArgon2idHasher(nil, c.PasswordLimit, nil, nil)
	section("password_limit", err)
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		section("services."+name, c.Services[name].Validate(name))
	}
	section("purge", c.Purge.Validate())
	section("outbound", c.Outbound.Validate())
	if c.Mail != nil {
		section("mail", c.Mail.Validate())
	}
	if c.SMS != nil {
		section("sms", c.SMS.Validate())
	}
	return found
}

// checkDatabase returns the problems of the database section. database.Open
// refuses the same ones, after it needs the secret that holds the DSN.
// openers are the databases that c can name.
func (c *Config) checkDatabase(openers []database.Opener) []error {
	names := make([]string, len(openers))
	for i, o := range openers {
		names[i] = o.Name
	}
	found := checkAdapter("database", "database", c.Database.Adapter, names)
	if c.Database.DSN == nil {
		found = append(found, atf("database.dsn", "it is required: name the place of the connection string, such as {file: /run/secrets/database-dsn}"))
	}
	if err := c.Database.Pool.Validate(); err != nil {
		found = append(found, at("database", err))
	}
	return found
}

// checkKeyValue returns the problems of the key_value section, when the file
// has one. keyvalue.Open refuses the same ones, after it needs the secret
// that holds the URL. openers are the storages that c can name.
func (c *Config) checkKeyValue(openers []keyvalue.Opener) []error {
	if c.KeyValue == nil {
		return nil
	}
	names := make([]string, len(openers))
	for i, o := range openers {
		names[i] = o.Name
	}
	found := checkAdapter("key_value", "key-value storage", c.KeyValue.Adapter, names)
	if c.KeyValue.URL == nil {
		found = append(found, atf("key_value.url", "it is required: name the place of the storage's URL, such as {file: /run/secrets/redis-url}"))
	}
	return found
}

// checkAdapter returns the problem of the adapter key in section, whose value
// is adapter, or nothing when adapter is one of names. kind says in the
// message what the key names.
func checkAdapter(section, kind, adapter string, names []string) []error {
	slices.Sort(names)
	switch known := strings.Join(names, ", "); {
	case adapter == "":
		return []error{atf(section+".adapter", "it is required: name the %s (known: %s)", kind, known)}
	case !slices.Contains(names, adapter):
		return []error{atf(section+".adapter", "no %s is named %q (known: %s)", kind, adapter, known)}
	}
	return nil
}

// checkServer returns the problems of the server section: an address without
// a port, a timeout or a body size that isn't positive, and a negative
// shutdown_delay. To net/http, a zero timeout means none, or the value of
// another timeout, and a stop with no time would drop the requests in
// progress and the queued messages. Each timeout has a default, so a 0 is one
// that somebody wrote, and a service needs none of these meanings. A
// shutdown_delay of 0, its default, means no delay. The problems of server.tls
// come last (TLS.check).
func (c *Config) checkServer() []error {
	var found []error
	if _, port, err := net.SplitHostPort(c.Server.Address); err != nil {
		found = append(found, atf("server.address", "want a host and a port, such as :8080 or 127.0.0.1:8080, got %q", c.Server.Address))
	} else if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		found = append(found, atf("server.address", "the port %q isn't a number from 0 to 65535", port))
	}
	for _, d := range []struct {
		key   string
		value time.Duration
		zero  string // what the duration would mean as 0
	}{
		{"read_header_timeout", c.Server.ReadHeaderTimeout, "net/http waits for the headers as long as for the whole request"},
		{"read_timeout", c.Server.ReadTimeout, "a client has no limit on the time it takes to send a request"},
		{"write_timeout", c.Server.WriteTimeout, "a response has no deadline"},
		{"idle_timeout", c.Server.IdleTimeout, "net/http closes an idle connection after read_timeout, sooner than most proxies expect"},
		{"shutdown_timeout", c.Server.ShutdownTimeout, "a stop would drop the requests in progress and the queued messages"},
	} {
		if d.value <= 0 {
			found = append(found, atf("server."+d.key, "it is %s, and has to be positive: with 0, %s", d.value, d.zero))
		}
	}
	if c.Server.MaxBodyBytes <= 0 {
		found = append(found, atf("server.max_body_bytes", "it is %d, and has to be positive: with 0, every request with a body would get 413", c.Server.MaxBodyBytes))
	}
	if c.Server.ShutdownDelay < 0 {
		found = append(found, atf("server.shutdown_delay", "it is %s, and can't be negative", c.Server.ShutdownDelay))
	}
	return append(found, c.Server.TLS.check()...)
}

// check returns the problems of the server.tls section: a file without the
// other, a relative path, and an interval that is negative or has no files
// to read.
func (t TLS) check() []error {
	var found []error
	for _, f := range []struct{ key, path, other string }{
		{"cert_file", t.CertFile, "key_file"},
		{"key_file", t.KeyFile, "cert_file"},
	} {
		switch {
		case f.path == "" && t.on():
			found = append(found, atf("server.tls."+f.key, "it is required with %s: set both files, or neither to serve plain HTTP", f.other))
		case f.path != "" && !rooted(f.path):
			found = append(found, atf("server.tls."+f.key, "want an absolute path, got %q: a relative one would depend on the working directory", f.path))
		}
	}
	switch {
	case t.Interval < 0:
		found = append(found, atf("server.tls.interval", "it is %s, and can't be negative", t.Interval))
	case t.Interval != 0 && !t.on():
		found = append(found, atf("server.tls.interval", "it does nothing without cert_file and key_file: set them, or remove it"))
	}
	return found
}

// rooted reports whether path, which isn't empty, starts at the root: an
// absolute path, or on Windows a path that starts with a slash or a
// backslash, on the current drive. secretsource.Decode has the same rule for
// the paths of the secrets.
func rooted(path string) bool {
	return filepath.IsAbs(path) || os.IsPathSeparator(path[0])
}

// checkRouter returns the problems of the router section. The base URL is
// required here, and not by the library: the service runs behind a proxy,
// where the Host header that the origin check falls back to can be the
// proxy's own.
func (c *Config) checkRouter() []error {
	var found []error
	if c.Router.BaseURL == "" {
		found = append(found, atf("router.base_url", "it is required: set the address that browsers reach the service at, such as https://auth.example.com"))
	} else if _, err := core.ParseOrigin(c.Router.BaseURL); err != nil {
		found = append(found, at("router.base_url", err))
	}
	for i, origin := range c.Router.TrustedOrigins {
		if _, err := core.ParseOrigin(origin); err != nil {
			found = append(found, at(fmt.Sprintf("router.trusted_origins[%d]", i), err))
		}
	}
	if _, err := httpapi.NewClientConfig(c.Router.TrustedProxies, c.Router.ClientIPHeader); err != nil {
		found = append(found, at("router.trusted_proxies", err))
	}
	if err := c.Router.Carrier.Validate(); err != nil {
		found = append(found, at("router.carrier", err))
	}
	return found
}

// checkNames returns the names in c that nothing in app declares: a token
// kind, a rate-limit rule, or a service's permission that is misspelled, or
// whose plugin the file has no section for. The setting would change nothing.
// It also returns the permissions that a service can't have.
func (c *Config) checkNames(app *engine.PreparedApp) []error {
	var found []error
	for _, kind := range slices.Sorted(maps.Keys(c.Token.TTLOverrides)) {
		path := "token.ttl_overrides." + string(kind)
		if _, ok := app.Tokens.Lookup(kind); !ok {
			found = append(found, atf(path, "no plugin in the file has tokens of this kind"))
		} else if ttl := c.Token.TTLOverrides[kind]; ttl < 0 {
			found = append(found, atf(path, "the lifetime is negative: %s", ttl))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.RateLimit.Rules)) {
		if !app.RateLimits.HasRule(name) {
			found = append(found, atf(fmt.Sprintf("rate_limit.rules[%q]", name), "no rule has this name"))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		if err := c.Services[name].CheckPermissions(app.Permissions); err != nil {
			found = append(found, at("services."+name, err))
		}
	}
	return found
}
