package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/messaging"
	"github.com/go-behemoth/behemoth/migration"
	"github.com/go-behemoth/behemoth/schema"
	"github.com/go-behemoth/behemoth/storage/database"
	"github.com/go-behemoth/behemoth/telemetry"
)

// running is a service that start has started: a booted instance on an open
// database. The caller closes it with close.
type running struct {
	instance *engine.Instance
	database *database.Opened
	// flush, when set, sends the traces and metrics that are left. close
	// calls it once the instance has stopped, before the database closes.
	flush func(context.Context)
}

// start opens the database of a configuration file and boots the service on
// it. cfg and app are the results of prepare for that file, and openers are
// the databases it could name. The steps:
//
//  1. It opens the database.
//  2. It checks that the database has every declared table and column. A
//     service that started without one would fail at the first request that
//     needs it.
//  3. It builds the mail and SMS senders, and checks that the secrets they
//     sign with can be read.
//  4. It calls engine.Boot, which reads the master secret.
//
// driver serves the routes. With a nil driver, start only checks whether the
// service can start (engine.BootConfig.CheckOnly): it does the same steps and
// writes nothing to the database. tel receives the logs, the audit events, the
// metrics, and the traces. It is required.
//
// ctx bounds start alone. When a step fails, start closes what it opened
// before it returns.
func start(ctx context.Context, cfg *Config, app *engine.PreparedApp, openers []database.Opener, driver httpapi.FrameworkDriver, tel *telemetry.Telemetry) (*running, error) {
	opened, err := database.Open(ctx, openers, cfg.Database, app.Resolver, tel.Logger)
	if err != nil {
		return nil, err
	}
	instance, err := bootOn(ctx, opened, cfg, app, driver, tel)
	if err != nil {
		return nil, errors.Join(err, closeDatabase(opened))
	}
	return &running{instance: instance, database: opened}, nil
}

// close stops the service, runs flush when it is set, and then closes the
// database. A purge that is running, or a rotation of the master secret that
// is being recorded, uses the database until the instance has stopped. close
// waits for them and for the queued messages until ctx is done, and closes
// the database in any case. The caller stops the HTTP server first.
func (r *running) close(ctx context.Context) error {
	err := r.instance.Close(ctx)
	if r.flush != nil {
		r.flush(ctx)
	}
	return errors.Join(err, closeDatabase(r.database))
}

func closeDatabase(opened *database.Opened) error {
	if err := opened.Close(); err != nil {
		return fmt.Errorf("close the database: %w", err)
	}
	return nil
}

// bootOn does the steps of start that follow the opening of the database
// (opened). Its other parameters are those of start. It leaves the database
// open when it fails.
func bootOn(ctx context.Context, opened *database.Opened, cfg *Config, app *engine.PreparedApp, driver httpapi.FrameworkDriver, tel *telemetry.Telemetry) (*engine.Instance, error) {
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
// values. bootOn adds the master secret, the senders, the HTTP driver, and
// the telemetry.
func (c *Config) bootConfig() engine.BootConfig {
	var boot engine.BootConfig
	boot.Crypto.Password = c.Password
	boot.Crypto.PasswordLimit = c.PasswordLimit
	boot.RateLimit = c.RateLimit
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
