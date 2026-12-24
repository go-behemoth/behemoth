// Package database opens a database chosen by name, as a configuration
// file names it. A storage adapter module that supports this exports an
// [Opener], and a program that reads the file passes a list of openers to
// [Open]. An application that opens its own connection doesn't need this
// package: it builds the adapter of the module it imports.
package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/internal/openbyname"
	"github.com/go-behemoth/behemoth/migration"
	"github.com/go-behemoth/behemoth/telemetry"
)

// Opener opens one kind of database from a DSN. A storage adapter module
// that supports it exports a function that returns its Opener, such as
// postgres.Opener. A program that chooses the database from a
// configuration file builds a list of openers and passes it to [Open],
// which picks one by the file's adapter key.
type Opener struct {
	// Name is the value of the adapter key that selects this opener, such
	// as "postgres". Required.
	Name string

	// Open connects to the database that in.DSN names and checks that it
	// answers within ctx. It returns the adapter and the migration backend,
	// both on one connection pool, and a Close that closes the pool.
	// Required.
	//
	// On an error, Open closes what it opened. [Open] removes the DSN and
	// its password from the text of the error, and can't recognize a piece
	// of the password. A driver can quote one when the DSN isn't well
	// formed, so an implementation returns an error of its own for such a
	// DSN, and may return a driver's error for any other.
	Open func(ctx context.Context, in OpenInput) (*Opened, error)
}

// OpenInput is what an [Opener] gets from [Open], which sets every field
// from its arguments. A new input is added as a field, so an opener written
// in another module keeps compiling.
type OpenInput struct {
	// DSN is the connection string, read from Config.DSN. It holds the
	// database password, so the opener must not log it.
	DSN string

	// Resolver maps the canonical table and column names to physical ones.
	// It is the resolver Prepare built (PreparedApp.Resolver), so that
	// queries and migrations agree on the names. Nil maps every name to
	// itself.
	Resolver behemoth.SchemaResolver

	// Logger receives the text of every statement the adapter runs, at
	// Debug. Nil = none.
	Logger telemetry.Logger

	// Pool holds the settings of the connection pool. The opener applies
	// them with [Pool.Apply].
	Pool Pool
}

// Opened is a database that an [Opener] opened: an adapter and a migration
// backend that share one connection pool.
type Opened struct {
	// Database is the adapter. Pass it to engine.Boot.
	Database behemoth.Database

	// Migration is the backend for migration.Generate, migration.Migrate,
	// and the cli package. [Open] sets its Close to nil, so that a
	// migration run leaves open the pool that Database uses.
	Migration migration.Backend

	// Close closes the connection pool. Call it once, after
	// engine.Instance.Close has returned, since the instance uses Database
	// until then.
	Close func() error
}

// Config is the section of a configuration file that chooses the
// database. config.Decode fills it, and decodes its DSN with
// config.With(secretsource.Decode):
//
//	adapter: postgres
//	dsn: {file: /run/secrets/database-dsn}
//	pool:
//	  max_open_conns: 20
type Config struct {
	// Adapter names the [Opener] to use, such as "postgres". Required.
	Adapter string `config:"adapter"`

	// DSN is the source of the connection string. [Open] reads its current
	// secret once. A DSN holds the database password, so a file names it
	// by reference, such as a mounted file or an environment variable, and
	// doesn't write it out. Required.
	DSN crypto.SecretSource `config:"dsn"`

	// Pool holds the settings of the connection pool. The zero value keeps
	// the defaults of database/sql.
	Pool Pool `config:"pool"`
}

// Validate reports the first problem with c that it can find without I/O:
// a missing adapter name, a missing DSN source, or a negative pool
// setting. It doesn't check that an opener has the adapter's name: [Open]
// does, against its list.
func (c Config) Validate() error {
	const op = "database.Config.Validate"
	if c.Adapter == "" {
		return errs.NewConfigurationError(op, "Config.Adapter is empty: name the database adapter, such as postgres", nil)
	}
	if c.DSN == nil {
		return errs.NewConfigurationError(op, "Config.DSN is nil: name the source of the connection string", nil)
	}
	return c.Pool.Validate()
}

// Pool holds the settings of a connection pool. A zero field keeps the
// default of database/sql. Each process has its own pool, so with several
// replicas the database sees up to MaxOpenConns connections from each.
type Pool struct {
	// MaxOpenConns limits the open connections. Zero = no limit.
	MaxOpenConns int `config:"max_open_conns"`

	// MaxIdleConns limits the idle connections the pool keeps. Zero = the
	// default of database/sql, which is 2.
	MaxIdleConns int `config:"max_idle_conns"`

	// ConnMaxLifetime closes a connection this long after it was opened.
	// Zero = connections are kept for as long as they work.
	ConnMaxLifetime time.Duration `config:"conn_max_lifetime"`

	// ConnMaxIdleTime closes a connection that has been idle this long.
	// Zero = idle connections are kept.
	ConnMaxIdleTime time.Duration `config:"conn_max_idle_time"`
}

// Validate returns a configuration error when a setting of p is negative.
func (p Pool) Validate() error {
	const op = "database.Pool.Validate"
	for _, s := range []struct {
		key      string
		negative bool
		value    any
	}{
		{"max_open_conns", p.MaxOpenConns < 0, p.MaxOpenConns},
		{"max_idle_conns", p.MaxIdleConns < 0, p.MaxIdleConns},
		{"conn_max_lifetime", p.ConnMaxLifetime < 0, p.ConnMaxLifetime},
		{"conn_max_idle_time", p.ConnMaxIdleTime < 0, p.ConnMaxIdleTime},
	} {
		if s.negative {
			return errs.NewConfigurationError(op, fmt.Sprintf("pool.%s is negative: %v", s.key, s.value), nil)
		}
	}
	return nil
}

// Apply sets the non-zero settings of p on db. It leaves the others at
// the defaults of database/sql. A zero MaxIdleConns isn't passed on:
// db.SetMaxIdleConns(0) would keep no idle connection.
func (p Pool) Apply(db *sql.DB) {
	if p.MaxOpenConns > 0 {
		db.SetMaxOpenConns(p.MaxOpenConns)
	}
	if p.MaxIdleConns > 0 {
		db.SetMaxIdleConns(p.MaxIdleConns)
	}
	if p.ConnMaxLifetime > 0 {
		db.SetConnMaxLifetime(p.ConnMaxLifetime)
	}
	if p.ConnMaxIdleTime > 0 {
		db.SetConnMaxIdleTime(p.ConnMaxIdleTime)
	}
}

// Open opens the database that cfg chooses, with the opener in openers
// whose Name is cfg.Adapter:
//
//  1. It checks cfg with [Config.Validate], and checks that every
//     opener in openers has a Name, an Open, and a Name no other has.
//  2. It reads the current secret of cfg.DSN once.
//  3. It calls the opener with the DSN, resolver, logger, and cfg.Pool.
//
// resolver is the resolver Prepare built (PreparedApp.Resolver). logger
// receives the text of every statement the adapter runs, at Debug, and nil
// means none.
//
// The result's Migration.Close is nil, whatever the opener set. The caller
// closes the pool with the result's Close, after engine.Instance.Close.
//
// Open returns a configuration error for a problem with cfg or openers, an
// adapter no opener has, or a DSN that can't be read or is empty. An
// adapter it doesn't know is reported with the names it knows. It makes
// one attempt to connect: when the database doesn't answer within ctx, it
// returns the opener's error. When the text of that error holds the DSN or
// its password, Open returns an error with the text replaced, which doesn't
// wrap the opener's error. For a DSN that isn't well formed, the opener
// leaves out the driver's error, which can quote a piece of the password.
func Open(ctx context.Context, openers []Opener, cfg Config, resolver behemoth.SchemaResolver, logger telemetry.Logger) (*Opened, error) {
	const op = "database.Open"
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	i, err := openbyname.Find(op, cfg.Adapter, len(openers), func(i int) (string, bool) {
		return openers[i].Name, openers[i].Open != nil
	})
	if err != nil {
		return nil, err
	}
	dsn, err := openbyname.Current(ctx, cfg.DSN)
	if err != nil {
		return nil, errs.NewConfigurationError(op, fmt.Sprintf("the %s DSN: %v", cfg.Adapter, err), err)
	}

	opened, err := openers[i].Open(ctx, OpenInput{DSN: dsn, Resolver: resolver, Logger: logger, Pool: cfg.Pool})
	if err != nil {
		return nil, fmt.Errorf("%s: open the %s database: %w", op, cfg.Adapter, openbyname.Redact(err, dsn))
	}
	if opened == nil || opened.Database == nil || opened.Close == nil {
		if opened != nil && opened.Close != nil {
			_ = opened.Close()
		}
		return nil, errs.NewConfigurationError(op,
			fmt.Sprintf("the %s opener returned no Database or no Close", cfg.Adapter), nil)
	}
	opened.Migration.Close = nil
	return opened, nil
}
