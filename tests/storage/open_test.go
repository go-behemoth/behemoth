package models

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/secretsource"
	"github.com/go-behemoth/behemoth/storage/adapters/mysql"
	"github.com/go-behemoth/behemoth/storage/adapters/postgres"
	"github.com/go-behemoth/behemoth/storage/database"
	"github.com/go-behemoth/behemoth/tests/testutils"
)

// dsnFrom returns a secret source whose secret is dsn, as a variable that
// only the opener reads.
func dsnFrom(dsn string) secretsource.Variable {
	return secretsource.Variable{
		Name:   "DATABASE_DSN",
		Lookup: func(string) (string, bool) { return dsn, true },
	}
}

// keyValueDSN returns the DSN of the URL dsn in key-value form, with
// password as its password.
func keyValueDSN(t *testing.T, dsn, password string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	return fmt.Sprintf("host=%s port=%s user=postgres password=%s dbname=testdb sslmode=disable", u.Hostname(), u.Port(), password)
}

// withPassword returns the URL dsn with password as its password.
func withPassword(t *testing.T, dsn, password string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	u.User = url.UserPassword(u.User.Username(), password)
	return u.String()
}

// TestPostgresOpener opens a PostgreSQL database through database.Open,
// with each of the two common drivers: lib/pq, registered as "postgres",
// and pgx, registered as "pgx".
func TestPostgresOpener(t *testing.T) {
	ctx := context.Background()
	dsn, stop := testutils.StartPostgres(t, ctx)
	t.Cleanup(stop)

	for _, sqlDriver := range []string{"postgres", "pgx"} {
		openers := []database.Opener{postgres.Opener(sqlDriver)}

		t.Run(sqlDriver+": opens a pool that answers, and closes it", func(t *testing.T) {
			cfg := database.Config{Adapter: "postgres", DSN: dsnFrom(dsn), Pool: database.Pool{MaxOpenConns: 4}}
			opened, err := database.Open(ctx, openers, cfg, nil, nil)
			require.NoError(t, err)

			db := opened.Database.(*postgres.PostgresAdapter).DB.(*sql.DB)
			var one int
			require.NoError(t, db.QueryRowContext(ctx, "SELECT 1").Scan(&one))
			assert.Equal(t, 1, one)
			assert.Equal(t, 4, db.Stats().MaxOpenConnections)
			exists, err := opened.Migration.Introspector.TableExists(ctx, "users")
			require.NoError(t, err, "the migration backend reads the live schema")
			assert.False(t, exists)

			require.NoError(t, opened.Close())
			assert.ErrorContains(t, db.PingContext(ctx), "database is closed")
		})

		// A failed login is the error a wrong DSN gives most often. The
		// driver's reason stays in the error, and the DSN and the password
		// don't, in either form of DSN.
		for form, bad := range map[string]string{
			"a URL":           withPassword(t, dsn, "wrong-hunter2"),
			"key-value pairs": keyValueDSN(t, dsn, "wrong-hunter2"),
		} {
			t.Run(sqlDriver+": a wrong password, as "+form, func(t *testing.T) {
				cfg := database.Config{Adapter: "postgres", DSN: dsnFrom(bad)}
				opened, err := database.Open(ctx, openers, cfg, nil, nil)
				require.Error(t, err)
				assert.Nil(t, opened)
				assert.ErrorContains(t, err, "open the postgres database: the database didn't answer")
				assert.ErrorContains(t, err, "password authentication failed")
				assert.NotContains(t, err.Error(), "wrong-hunter2")
				assert.NotContains(t, err.Error(), bad)
			})
		}

		// lib/pq quotes the whole URL, password included, when it can't
		// parse it. pgx masks the password itself.
		t.Run(sqlDriver+": a DSN the driver can't parse", func(t *testing.T) {
			bad := "postgres://postgres:wrong-hunter2@db:not-a-port/testdb"
			cfg := database.Config{Adapter: "postgres", DSN: dsnFrom(bad)}
			_, err := database.Open(ctx, openers, cfg, nil, nil)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "wrong-hunter2")
			assert.NotContains(t, err.Error(), bad)
		})
	}
}

// TestMySQLOpener opens a MySQL database through database.Open, with
// github.com/go-sql-driver/mysql, which the mysql module registers as
// "mysql".
func TestMySQLOpener(t *testing.T) {
	ctx := context.Background()
	dsn, stop := testutils.StartMySQL(t, ctx)
	t.Cleanup(stop)
	openers := []database.Opener{mysql.Opener("mysql")}

	t.Run("opens a pool that answers, and closes it", func(t *testing.T) {
		cfg := database.Config{Adapter: "mysql", DSN: dsnFrom(dsn), Pool: database.Pool{MaxOpenConns: 4}}
		opened, err := database.Open(ctx, openers, cfg, nil, nil)
		require.NoError(t, err)

		db := opened.Database.(*mysql.MySQLAdapter).DB.(*sql.DB)
		var one int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT 1").Scan(&one))
		assert.Equal(t, 1, one)
		assert.Equal(t, 4, db.Stats().MaxOpenConnections)
		exists, err := opened.Migration.Introspector.TableExists(ctx, "users")
		require.NoError(t, err, "the migration backend reads the live schema")
		assert.False(t, exists)

		require.NoError(t, opened.Close())
		assert.ErrorContains(t, db.PingContext(ctx), "database is closed")
	})

	t.Run("a wrong password", func(t *testing.T) {
		bad := strings.Replace(dsn, "root:secret@", "root:wrong-hunter2@", 1)
		require.NotEqual(t, dsn, bad)
		cfg := database.Config{Adapter: "mysql", DSN: dsnFrom(bad)}
		opened, err := database.Open(ctx, openers, cfg, nil, nil)
		require.Error(t, err)
		assert.Nil(t, opened)
		assert.ErrorContains(t, err, "open the mysql database: the database didn't answer")
		assert.ErrorContains(t, err, "Access denied")
		assert.NotContains(t, err.Error(), "wrong-hunter2")
		assert.NotContains(t, err.Error(), bad)
	})

	t.Run("a DSN the driver can't parse", func(t *testing.T) {
		bad := "root:wrong-hunter2@tcp(db:not-a-port"
		cfg := database.Config{Adapter: "mysql", DSN: dsnFrom(bad)}
		_, err := database.Open(ctx, openers, cfg, nil, nil)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "wrong-hunter2")
		assert.NotContains(t, err.Error(), bad)
	})
}
