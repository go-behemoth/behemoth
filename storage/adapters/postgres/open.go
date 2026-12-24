package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/storage/database"
)

// OpenerName is the name of the opener that [Opener] returns: the value of
// a configuration file's adapter key that selects PostgreSQL.
const OpenerName = "postgres"

// Opener returns the opener of PostgreSQL databases, named [OpenerName],
// for database.Open. sqlDriver names the database/sql driver it opens the
// connection pool with, such as "pgx" for github.com/jackc/pgx/v5/stdlib or
// "postgres" for github.com/lib/pq. This module imports no driver, so the
// program imports the one it names, and that import registers it.
//
// The opener opens one pool and applies the pool settings to it. It pings
// the database once, within the context database.Open gets, and closes
// the pool when the ping fails. The result holds:
//
//   - Database: a [PostgresAdapter] with the resolver and the logger of the
//     input
//   - Migration: the backend that [MigrationBackend] returns, on the same
//     pool, with a nil Close
//   - Close: the pool's Close
//
// It returns a configuration error, before it opens anything, when
// sqlDriver is empty or names no registered driver.
//
// When the connection fails and the DSN isn't well formed, it returns a
// configuration error that says how to write the DSN, without the driver's
// error, which can quote a piece of the password.
func Opener(sqlDriver string) database.Opener {
	return database.Opener{
		Name: OpenerName,
		Open: func(ctx context.Context, in database.OpenInput) (*database.Opened, error) {
			return open(ctx, sqlDriver, in)
		},
	}
}

// open opens the pool that the opener of [Opener] returns, with the
// database/sql driver that sqlDriver names.
func open(ctx context.Context, sqlDriver string, in database.OpenInput) (*database.Opened, error) {
	const op = "postgres.Opener"
	if sqlDriver == "" {
		return nil, errs.NewConfigurationError(op, "the SQL driver's name is empty: name the database/sql driver, such as pgx", nil)
	}
	if !slices.Contains(sql.Drivers(), sqlDriver) {
		return nil, errs.NewConfigurationError(op, fmt.Sprintf(
			"no database/sql driver is registered as %q: import the package that registers it, such as github.com/jackc/pgx/v5/stdlib for pgx", sqlDriver), nil)
	}

	db, err := sql.Open(sqlDriver, in.DSN)
	if err != nil {
		return nil, openError(in.DSN, err)
	}
	in.Pool.Apply(db)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, openError(in.DSN, fmt.Errorf("the database didn't answer: %w", err))
	}

	backend := MigrationBackend(db, in.Resolver)
	backend.Close = nil
	return &database.Opened{
		Database:  NewPostgresAdapter(db, in.Resolver).WithLogger(in.Logger),
		Migration: backend,
		Close:     db.Close,
	}, nil
}

// openError returns the opener's error when the connection to dsn failed with
// err. It returns err itself or, when dsn isn't well formed (see wellFormed),
// a configuration error without the driver's text.
func openError(dsn string, err error) error {
	if wellFormed(dsn) {
		return err
	}
	return errs.NewConfigurationError("postgres.Opener", malformedDSN, nil)
}
