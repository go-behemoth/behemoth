package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/storage/database"
	"github.com/go-behemoth/behemoth/telemetry"
)

// fakeDriverName is the name the fake driver is registered under. A DSN of
// with "refuse" in it makes its ping fail.
const fakeDriverName = "postgres-open-test"

// fakeClosed counts the connections of the fake driver that were closed.
var fakeClosed atomic.Int64

func init() { sql.Register(fakeDriverName, fakeDriver{}) }

// fakeDriver opens fakeConns. It runs no statement.
type fakeDriver struct{}

func (fakeDriver) Open(dsn string) (driver.Conn, error) {
	return &fakeConn{refuse: strings.Contains(dsn, "refuse")}, nil
}

// errRefused is the error of a ping that fails.
var errRefused = errors.New("connection refused")

// fakeConn is a connection whose ping fails when refuse is set.
type fakeConn struct{ refuse bool }

func (c *fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (c *fakeConn) Close() error                        { fakeClosed.Add(1); return nil }
func (c *fakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("not supported") }
func (c *fakeConn) Ping(context.Context) error {
	if c.refuse {
		return errRefused
	}
	return nil
}

// fakeResolver stands in for the resolver Prepare builds.
type fakeResolver struct{ behemoth.SchemaResolver }

func openFake(t *testing.T, in database.OpenInput) *database.Opened {
	t.Helper()
	opened, err := Opener(fakeDriverName).Open(t.Context(), in)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	return opened
}

func TestOpenerIsNamedPostgres(t *testing.T) {
	if got := Opener("pgx").Name; got != "postgres" {
		t.Fatalf("Name = %q, want postgres", got)
	}
}

func TestOpenerBuildsTheAdapterAndTheBackendOnOnePool(t *testing.T) {
	resolver := fakeResolver{}
	logger := telemetry.NoOpLogger{}
	opened := openFake(t, database.OpenInput{DSN: "ok", Resolver: resolver, Logger: logger})

	adapter, ok := opened.Database.(*PostgresAdapter)
	if !ok {
		t.Fatalf("Database is a %T, want *PostgresAdapter", opened.Database)
	}
	if adapter.Resolver != resolver || adapter.Logger != logger {
		t.Errorf("the adapter has resolver %v and logger %v, want the input's", adapter.Resolver, adapter.Logger)
	}
	backendDB, ok := opened.Migration.DB.(*PostgresAdapter)
	if !ok {
		t.Fatalf("Migration.DB is a %T, want *PostgresAdapter", opened.Migration.DB)
	}
	if backendDB.DB != adapter.DB {
		t.Error("the backend and the adapter are on different pools")
	}
	if backendDB.Resolver != resolver {
		t.Errorf("the backend's adapter has resolver %v, want the input's", backendDB.Resolver)
	}
	schemaDriver, ok := opened.Migration.Driver.(*PostgreSQLDriver)
	if !ok || schemaDriver.db != adapter.DB || schemaDriver.resolver != resolver {
		t.Error("the backend's schema driver isn't on the adapter's pool, or has another resolver")
	}
	if opened.Migration.Introspector == nil || opened.Migration.Renderer == nil {
		t.Error("the backend has no introspector or no renderer")
	}
	if opened.Migration.Close != nil {
		t.Error("the backend's Close is set: a migration run would close the pool the instance uses")
	}
}

func TestOpenerAppliesThePoolSettings(t *testing.T) {
	opened := openFake(t, database.OpenInput{DSN: "ok", Pool: database.Pool{MaxOpenConns: 7}})

	db := opened.Database.(*PostgresAdapter).DB.(*sql.DB)
	if got := db.Stats().MaxOpenConnections; got != 7 {
		t.Fatalf("MaxOpenConnections = %d, want 7", got)
	}
}

func TestOpenerCloseClosesThePool(t *testing.T) {
	opened, err := Opener(fakeDriverName).Open(t.Context(), database.OpenInput{DSN: "ok"})
	if err != nil {
		t.Fatal(err)
	}
	db := opened.Database.(*PostgresAdapter).DB.(*sql.DB)

	if err := opened.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.PingContext(t.Context()); err == nil || !strings.Contains(err.Error(), "database is closed") {
		t.Fatalf("a ping after Close returned %v, want the closed pool's error", err)
	}
}

func TestOpenerClosesThePoolWhenThePingFails(t *testing.T) {
	before := fakeClosed.Load()
	opened, err := Opener(fakeDriverName).Open(t.Context(), database.OpenInput{DSN: "dbname=refuse"})
	if err == nil {
		_ = opened.Close()
		t.Fatal("Open succeeded on a database that refuses")
	}
	if !strings.Contains(err.Error(), "the database didn't answer: connection refused") {
		t.Errorf("err = %v, want the ping's error", err)
	}
	if got := fakeClosed.Load() - before; got != 1 {
		t.Errorf("%d connections were closed, want the one the ping opened", got)
	}
}

// The driver's error for a DSN that isn't well formed can quote a piece of
// the password, so the opener returns its own error, which doesn't wrap the
// driver's.
func TestOpenerLeavesOutTheDriversErrorForAMalformedDSN(t *testing.T) {
	_, err := Opener(fakeDriverName).Open(t.Context(), database.OpenInput{DSN: "dbname=refuse"})
	if !errors.Is(err, errRefused) {
		t.Errorf("err = %v, want the driver's error for a well-formed DSN", err)
	}

	_, err = Opener(fakeDriverName).Open(t.Context(), database.OpenInput{DSN: "postgres://app:hun/ter2@refuse/app"})
	if !errs.IsCategory(err, errs.CategoryConfiguration) {
		t.Fatalf("err = %v, want a configuration error", err)
	}
	if !strings.Contains(err.Error(), "the DSN isn't well formed") {
		t.Errorf("err = %v, want it to say that the DSN isn't well formed", err)
	}
	if errors.Is(err, errRefused) || strings.Contains(err.Error(), errRefused.Error()) {
		t.Errorf("err = %v, which has the driver's error", err)
	}

	// A driver may accept such a DSN, and then nothing is wrong.
	opened, err := Opener(fakeDriverName).Open(t.Context(), database.OpenInput{DSN: "postgres://app:hun/ter2@db/app"})
	if err != nil {
		t.Fatalf("Open: %v, want no error for a DSN the driver accepts", err)
	}
	_ = opened.Close()
}

func TestOpenerRefusesADriverItCannotUse(t *testing.T) {
	cases := map[string]struct {
		sqlDriver string
		want      string
	}{
		"no name":         {"", "the SQL driver's name is empty"},
		"an unregistered": {"no-such-driver", `no database/sql driver is registered as "no-such-driver": import the package that registers it`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Opener(tc.sqlDriver).Open(t.Context(), database.OpenInput{DSN: "ok"})
			if !errs.IsCategory(err, errs.CategoryConfiguration) {
				t.Fatalf("err = %v, want a configuration error", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to say %q", err, tc.want)
			}
		})
	}
}
