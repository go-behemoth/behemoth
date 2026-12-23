package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/redis/go-redis/v9"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/messaging"
	"github.com/go-behemoth/behemoth/migration"
	"github.com/go-behemoth/behemoth/schema"
	"github.com/go-behemoth/behemoth/storage/database"
	"github.com/go-behemoth/behemoth/storage/keyvalue"
	"github.com/go-behemoth/behemoth/telemetry"
)

// logRedisFailed is the message of the lines that redisLog writes.
const logRedisFailed = "go-redis reported a problem"

// running is a service that start has started: a booted instance on the
// storages that it opened. The caller closes it with close.
type running struct {
	instance *engine.Instance
	database *database.Opened
	keyValue *keyvalue.Opened // nil when the file has no key_value section
	// flush, when set, sends the traces and metrics that are left. close
	// calls it once the instance has stopped, before the storages close.
	flush func(context.Context)
}

// start opens the storages of a configuration file and boots the service on
// them. cfg and app are the results of prepare for that file and parts. The
// steps:
//
//  1. It opens the database, and then the key-value storage when the file
//     names one (openKeyValue).
//  2. It checks that the database has every declared table and column. A
//     service that started without one would fail at the first request that
//     needs it.
//  3. It builds the mail and SMS senders, and checks that the secrets they
//     sign with can be read.
//  4. It calls engine.Boot, which reads the master secret and the keys of the
//     services that may call.
//
// driver serves the routes. With a nil driver, start only checks whether the
// service can start (engine.BootConfig.CheckOnly): it does the same steps and
// writes nothing to the database. tel receives the logs, the audit events, the
// metrics, and the traces. It is required.
//
// ctx bounds start alone. When a step fails, start closes what it opened
// before it returns.
func start(ctx context.Context, cfg *Config, app *engine.PreparedApp, parts Components, driver httpapi.FrameworkDriver, tel *telemetry.Telemetry) (*running, error) {
	svc := &running{}
	var err error
	if svc.database, err = database.Open(ctx, parts.Databases, cfg.Database, app.Resolver, tel.Logger); err != nil {
		return nil, err
	}
	if svc.keyValue, err = openKeyValue(ctx, parts.KeyValueStorages, cfg.KeyValue, tel.Logger); err != nil {
		return nil, errors.Join(err, svc.closeStorages())
	}
	if svc.instance, err = bootOn(ctx, svc.database, svc.keyValue, cfg, app, driver, tel); err != nil {
		return nil, errors.Join(err, svc.closeStorages())
	}
	return svc, nil
}

// openKeyValue opens the key-value storage that cfg chooses, or returns nil
// when cfg is nil. The messages of go-redis go to logger from then on
// (redisLog).
func openKeyValue(ctx context.Context, openers []keyvalue.Opener, cfg *keyvalue.Config, logger telemetry.Logger) (*keyvalue.Opened, error) {
	if cfg == nil {
		return nil, nil
	}
	redis.SetLogger(redisLog{telemetry.Named(logger, "go-redis")})
	return keyvalue.Open(ctx, openers, *cfg)
}

// redisLog is the logger of go-redis. go-redis reports some problems to it
// besides returning them, such as a connection it couldn't open, and by
// default writes them to standard error as text. redisLog writes them to the
// service's log, so that the log stays one stream of JSON lines. go-redis has
// one logger for the whole process.
type redisLog struct{ logger telemetry.Logger }

// Printf writes a message of go-redis at Warn, since go-redis passes no level.
func (l redisLog) Printf(ctx context.Context, format string, args ...any) {
	l.logger.Warn(ctx, logRedisFailed, behemoth.M{telemetry.FieldError: fmt.Sprintf(format, args...)})
}

// close stops the service, runs flush when it is set, and then closes the
// storages. A purge that is running, or a rotation of the master secret that
// is being recorded, uses the database until the instance has stopped. close
// waits for them and for the queued messages until ctx is done, and closes
// the storages in any case. The caller stops the HTTP server first.
func (r *running) close(ctx context.Context) error {
	err := r.instance.Close(ctx)
	if r.flush != nil {
		r.flush(ctx)
	}
	return errors.Join(err, r.closeStorages())
}

// closeStorages closes the key-value storage, when there is one, and the
// database.
func (r *running) closeStorages() error {
	var found []error
	if r.keyValue != nil {
		if err := r.keyValue.Close(); err != nil {
			found = append(found, fmt.Errorf("close the key-value storage: %w", err))
		}
	}
	if err := r.database.Close(); err != nil {
		found = append(found, fmt.Errorf("close the database: %w", err))
	}
	return errors.Join(found...)
}

// bootOn does the steps of start that follow the opening of the storages. kv
// is nil without a key-value storage. Its other parameters are those of
// start. It leaves the storages open when it fails.
func bootOn(ctx context.Context, opened *database.Opened, kv *keyvalue.Opened, cfg *Config, app *engine.PreparedApp, driver httpapi.FrameworkDriver, tel *telemetry.Telemetry) (*engine.Instance, error) {
	missing, err := migration.MissingTables(ctx, app.Declared(), opened.Migration)
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		return nil, missingTablesError(missing, app.Migration)
	}

	boot := cfg.bootConfig()
	boot.HTTP = driver
	boot.CheckOnly = driver == nil
	boot.Telemetry = tel
	if kv != nil {
		boot.KV = kv.Storage
	}
	if boot.Crypto.Secrets, err = cfg.Secrets.Source(tel); err != nil {
		return nil, fmt.Errorf("secrets: %w", err)
	}
	public := schema.NewPublicView(app.Schemas.All())
	if cfg.Mail != nil {
		poster, err := messaging.NewMailPoster(*cfg.Mail, public, tel)
		if err != nil {
			return nil, fmt.Errorf("mail: %w", err)
		}
		if err := poster.CheckSecret(ctx); err != nil {
			return nil, fmt.Errorf("mail.secret: %w", err)
		}
		boot.Mail = core.MailConfig{Sender: poster}
	}
	if cfg.SMS != nil {
		poster, err := messaging.NewSMSPoster(*cfg.SMS, public, tel)
		if err != nil {
			return nil, fmt.Errorf("sms: %w", err)
		}
		if err := poster.CheckSecret(ctx); err != nil {
			return nil, fmt.Errorf("sms.secret: %w", err)
		}
		boot.SMS = core.SMSConfig{Sender: poster}
	}
	return engine.Boot(ctx, app, opened.Database, boot)
}

// bootConfig returns the part of engine.Boot's settings that c holds as plain
// values. bootOn adds the master secret, the key-value storage, the
// senders, the HTTP driver, and the telemetry.
func (c *Config) bootConfig() engine.BootConfig {
	var boot engine.BootConfig
	boot.Crypto.Password = c.Password
	boot.Crypto.PasswordLimit = c.PasswordLimit
	boot.RateLimit = c.RateLimit
	boot.Services = c.Services
	boot.Session = c.Session
	boot.Token = c.Token
	boot.AllowMissingSecretVersions = c.AllowMissingSecretVersions
	boot.Purge = c.Purge
	boot.Audit = c.Audit
	boot.JWT = c.JWT
	boot.Outbound = c.Outbound
	boot.Router = c.Router
	return boot
}

// missingTablesError returns the error for a database that lacks declared
// tables or columns (missing). It names them, and the command that brings the
// database up to date, which depends on the migration path in cfg.
func missingTablesError(missing []migration.MissingTable, cfg migration.MigrationConfig) error {
	names := make([]string, len(missing))
	for i, m := range missing {
		names[i] = m.String()
	}
	fix := fmt.Sprintf(`Run "%[1]s migrate" to see the migration it needs, and "%[1]s migrate -confirm" to apply it`, program)
	if cfg.Path == migration.PathGenerateOnly {
		fix = fmt.Sprintf(`Run "%s generate -confirm", which writes the migration to %s, and apply it with your own tool`, program, cfg.FolderPath)
	}
	return fmt.Errorf("the database needs a migration. It lacks: %s. %s", strings.Join(names, "; "), fix)
}
