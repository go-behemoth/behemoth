package service

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/messaging"
	"github.com/go-behemoth/behemoth/migration"
	"github.com/go-behemoth/behemoth/outbound"
	"github.com/go-behemoth/behemoth/secretsource"
	"github.com/go-behemoth/behemoth/storage/database"
	"github.com/go-behemoth/behemoth/storage/keyvalue"
)

// Config is the configuration file. Each field is a section of the file, or
// a single key at its top level, under the name in its config tag:
//
//	version: 1
//	secrets:
//	  dir: /run/secrets/behemoth
//	database:
//	  adapter: postgres
//	  dsn: {file: /run/secrets/database-dsn}
//	router:
//	  base_url: https://auth.example.com
//	plugins:
//	  emailpassword:
//
// Most sections decode into the struct that the rest of Behemoth takes for
// the same settings. Its fields document the keys, their defaults, and the
// values that are refused.
type Config struct {
	// Version is the version of the file's format, which is 1. Required.
	Version int `config:"version"`

	// Secrets says where the master secret is. Required.
	Secrets secretsource.Config `config:"secrets"`
	// AllowMissingSecretVersions lists versions of the master secret that the
	// service may start without, such as one whose secret is lost. It is
	// engine.BootConfig.AllowMissingSecretVersions.
	AllowMissingSecretVersions []int `config:"allow_missing_secret_versions"`
	// SkipSecretVersions turns off the secret_versions table, which records
	// the versions of the master secret that the service held. Without it,
	// the service starts even when a version that stored values still depend
	// on is missing, and only logs a warning that the check is off. Leave it
	// false unless the master secret never changes. It is
	// engine.PrepareConfig.SkipSecretVersions.
	SkipSecretVersions bool `config:"skip_secret_versions"`

	// Database chooses the database. Its adapter is the name of an opener,
	// such as "postgres". Required.
	Database database.Config `config:"database"`
	// KeyValue chooses the key-value storage, which then keeps the rate-limit
	// counters and a copy of each session. Its adapter is the name of an
	// opener, such as "redis". Nil means none: the counters are in the
	// database, and each request reads its session there. It is
	// engine.BootConfig.KV.
	KeyValue *keyvalue.Config `config:"key_value"`
	// Migration says how the database gets its tables.
	Migration Migration `config:"migration"`

	// Server configures the listener of the serve command.
	Server Server `config:"server"`
	// Log sets what the serve command writes to its log.
	Log Log `config:"log"`
	// Router configures the routes. Its base_url is required.
	Router httpapi.RouterConfig `config:"router"`
	// Session sets the sessions' lifetimes and limits.
	Session core.SessionConfig `config:"session"`
	// Token changes how long the tokens of a kind are valid.
	Token core.TokenConfig `config:"token"`
	// JWT configures the JWTs that the service issues.
	JWT crypto.JWTConfig `config:"jwt"`
	// RateLimit changes the rate-limit rules.
	RateLimit core.RateLimitConfig `config:"rate_limit"`
	// Services lists the services that may call this one as themselves, each
	// with its key and its permissions, by name. It is
	// engine.BootConfig.Services.
	Services map[string]core.ServiceConfig `config:"services"`
	// Password sets the cost of a password hash. Nil means the defaults.
	Password *crypto.Params `config:"password"`
	// PasswordLimit bounds the password hashes that run at once.
	PasswordLimit crypto.PasswordLimit `config:"password_limit"`
	// Audit says what the audit events hold.
	Audit core.AuditConfig `config:"audit"`
	// Purge sets how often old rows are deleted, and which.
	Purge engine.PurgeConfig `config:"purge"`
	// Outbound configures the client that calls other services.
	Outbound outbound.Options `config:"outbound"`

	// Mail names the URL that each mail is posted to. Nil means no mail
	// sender, which a plugin that sends mail refuses to start without.
	Mail *messaging.PostOptions `config:"mail"`
	// SMS names the URL that each text message is posted to. Nil means no SMS
	// sender, which a plugin that sends text messages refuses to start
	// without.
	SMS *messaging.PostOptions `config:"sms"`

	// Plugins holds a section for each plugin that the service runs, under
	// the plugin's name. A section stays as the YAML library read it, and
	// engine.BuildPlugins decodes it into the plugin's options. An empty
	// section runs the plugin with its defaults.
	Plugins map[string]any `config:"plugins"`
}

// Migration is the section of the configuration file that says how the
// database gets its tables. The zero value means migration.PathManaged.
type Migration struct {
	// Path is one of these:
	//
	//   - "managed", the default: the service plans its migrations and
	//     applies them. Their history is in the database, and there are no
	//     migration files.
	//   - "generate_only": the service writes each migration to Folder as a
	//     script and applies none. Another tool, or a person, runs them.
	Path migration.MigrationPath `config:"path"`

	// Folder is the directory that "generate_only" writes the scripts to,
	// and is required there. It can't be set with "managed".
	Folder string `config:"folder"`

	// Leave lists questions, by ID, that every run of the migrate command
	// settles without losing data, such as alter_column_users_plan for a
	// column that stays longer than the declared one. It never drops,
	// renames, or shortens anything. It is migration.RunOptions.Leave, and
	// can't be set with "generate_only".
	//
	// An ID names a column, so it also settles the question about a later
	// change to that column. Each run prints the columns that differ from
	// what is declared because they were left as they are.
	Leave []string `config:"leave"`
}

// Validate returns a configuration error when Path is unknown, when Folder is
// missing, or when Folder or Leave is set where Path has no use for it.
func (m Migration) Validate() error {
	const op = "service.Migration.Validate"
	switch m.Path {
	case "", migration.PathManaged:
		if m.Folder != "" {
			return errs.NewConfigurationError(op, fmt.Sprintf(
				"folder is set, and the path %q writes no files: remove folder, or set path to %q",
				migration.PathManaged, migration.PathGenerateOnly), nil)
		}
	case migration.PathGenerateOnly:
		if m.Folder == "" {
			return errs.NewConfigurationError(op, fmt.Sprintf(
				"folder is empty: name the directory that the path %q writes the scripts to", m.Path), nil)
		}
		if len(m.Leave) > 0 {
			return errs.NewConfigurationError(op, fmt.Sprintf(
				"leave is set, and the path %q keeps its answers in draft.json in the folder: remove leave", m.Path), nil)
		}
	default:
		return errs.NewConfigurationError(op, fmt.Sprintf(
			"path is %q; use %q or %q", m.Path, migration.PathManaged, migration.PathGenerateOnly), nil)
	}
	return nil
}

// migrationConfig returns the settings that engine.Prepare takes for m,
// which Validate has accepted. The managed path keeps no migration folder: a
// container has no place for one that outlives it. See ADR-0018.
func (m Migration) migrationConfig() migration.MigrationConfig {
	if m.Path == migration.PathGenerateOnly {
		return migration.MigrationConfig{Path: migration.PathGenerateOnly, FolderPath: m.Folder}
	}
	return migration.MigrationConfig{Path: migration.PathManaged, NoFolder: true}
}

// Server is the section of the configuration file for the listener of the
// serve command: where it listens, how long a connection may take, how large
// a request body may be, how long a stop may take, and the certificate it
// serves TLS with. A key that the file leaves out keeps the default that its
// field names. Every duration has to be positive, except ShutdownDelay,
// which can be 0.
type Server struct {
	// Address is the host and the port to listen on, such as ":8080" or
	// "127.0.0.1:8080". Default ":8080". Port 0 picks a free port, and the
	// log names it.
	Address string `config:"address"`

	// ReadHeaderTimeout bounds the time a client takes to send a request's
	// headers. Default 5s.
	ReadHeaderTimeout time.Duration `config:"read_header_timeout"`
	// ReadTimeout bounds the time a client takes to send a whole request,
	// its body included. Default 15s.
	ReadTimeout time.Duration `config:"read_timeout"`
	// WriteTimeout bounds the time from the end of a request's headers to
	// the end of its response, so it includes the time the request is
	// handled. Default 30s. It has to cover the slowest request: a sign-in
	// with a provider calls the provider twice, each call within
	// outbound.timeout (10s by default).
	WriteTimeout time.Duration `config:"write_timeout"`
	// IdleTimeout is how long a connection stays open between two requests.
	// Default 2m. Behind a proxy, make it longer than the proxy's own idle
	// timeout. A proxy that reuses a connection which the service is closing
	// answers its client with an error, often 502.
	IdleTimeout time.Duration `config:"idle_timeout"`

	// MaxBodyBytes is the size of the largest request body, in bytes.
	// Default 1048576 (1 MiB), far above what a route of Behemoth takes. A
	// request whose Content-Length is over it gets 413. A body sent without a
	// Content-Length is cut off after it, and the route answers 400.
	MaxBodyBytes int64 `config:"max_body_bytes"`

	// ShutdownDelay is how long the service goes on taking requests once a
	// stop has begun, while /readyz answers 503. The platform and the load
	// balancers in front then have time to stop sending requests before the
	// listener closes. Default 0. The delay comes before ShutdownTimeout and
	// isn't part of it.
	ShutdownDelay time.Duration `config:"shutdown_delay"`
	// ShutdownTimeout bounds the rest of a stop. Within it, the service
	// finishes the requests in progress, sends the messages that are still
	// queued, and closes the database. Default 8s, under the 10 seconds that
	// Docker waits after a stop request before it kills a container.
	ShutdownTimeout time.Duration `config:"shutdown_timeout"`

	// TLS is the certificate that the service serves TLS with. Without it,
	// the service serves plain HTTP, for a proxy in front that ends TLS.
	TLS TLS `config:"tls"`
}

// TLS is the server.tls section: the files of a certificate and its private
// key, in PEM, as a Kubernetes Secret of type kubernetes.io/tls mounts them
// (tls.crt and tls.key). The two files are set together or not at all, and
// their paths are absolute. The service reads them again at an interval, so
// that a renewed certificate is served without a restart.
//
// TLS takes two paths, and not the forms of the secrets section: a variable
// can't change while the process runs, and a directory of the secrets section
// holds the versions of one secret.
type TLS struct {
	// CertFile is the path of the certificate, followed by the intermediate
	// certificates that a client needs to verify it.
	CertFile string `config:"cert_file"`
	// KeyFile is the path of the certificate's private key. As a file of the
	// secrets section, it is refused when its mode lets other users read it.
	KeyFile string `config:"key_file"`
	// Interval is how often the two files are read again. Zero means
	// defaultTLSInterval (30s), and a negative interval is refused. It goes
	// with CertFile and KeyFile only.
	Interval time.Duration `config:"interval"`
}

// on reports whether the section names a certificate, so that the service
// serves TLS.
func (t TLS) on() bool { return t.CertFile != "" || t.KeyFile != "" }

// interval returns how often the files are read again: Interval, or
// defaultTLSInterval when it is 0.
func (t TLS) interval() time.Duration {
	if t.Interval == 0 {
		return defaultTLSInterval
	}
	return t.Interval
}

// Log is the log section of the configuration file. It applies to the serve
// command, which writes its log to standard output as JSON lines. The other
// commands write their messages to standard error, as text.
type Log struct {
	// Level is the lowest level of the lines that the log keeps. It is one
	// of these:
	//
	//   - "debug": also the requests that the service refused, such as a
	//     sign-in with a wrong password, and the text of each SQL statement,
	//     without its arguments
	//   - "info", the default: also the start, the stop, and the changes of
	//     the service's state, such as a new certificate
	//   - "warn": also what needs a look, such as a readiness probe that
	//     fails
	//   - "error": only what failed
	//
	// The problems of the configuration file are at "error", so they are in
	// the log at every level.
	Level string `config:"level"`
}

// level returns the level of log/slog that l.Level names, and false when it
// names none. An empty Level means "info".
func (l Log) level() (slog.Level, bool) {
	switch l.Level {
	case "debug":
		return slog.LevelDebug, true
	case "", "info":
		return slog.LevelInfo, true
	case "warn":
		return slog.LevelWarn, true
	case "error":
		return slog.LevelError, true
	}
	return 0, false
}
