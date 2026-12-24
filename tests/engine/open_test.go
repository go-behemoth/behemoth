package engine_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/migration"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/secretsource"
	"github.com/go-behemoth/behemoth/storage/adapters/mysql"
	"github.com/go-behemoth/behemoth/storage/adapters/postgres"
	"github.com/go-behemoth/behemoth/storage/database"
	"github.com/go-behemoth/behemoth/tests/testutils"
)

// openers is the list a program that ships both dialects builds: the file
// chooses one of them by name.
var openers = []database.Opener{postgres.Opener("pgx"), mysql.Opener("mysql")}

// poolOf returns the connection pool under the adapter that an opener of
// openers built.
func poolOf(t *testing.T, db behemoth.Database) *sql.DB {
	t.Helper()
	switch a := db.(type) {
	case *postgres.PostgresAdapter:
		return a.DB.(*sql.DB)
	case *mysql.MySQLAdapter:
		return a.DB.(*sql.DB)
	}
	t.Fatalf("no pool for a %T", db)
	return nil
}

// TestOpenByNameEndToEnd runs what a program configured by a file does
// with its database, on PostgreSQL and on MySQL. The DSN is in a mounted
// file, which the file's database section names. The program opens the
// database through the opener the section names, applies the managed
// migrations through the opened backend, boots on the opened adapter, and
// serves a sign-up and a sign-in. At the end it closes the instance and
// then the pool.
func TestOpenByNameEndToEnd(t *testing.T) {
	for _, dialect := range []struct {
		adapter string
		start   func(testing.TB, context.Context) (string, func())
	}{
		{"postgres", testutils.StartPostgres},
		{"mysql", testutils.StartMySQL},
	} {
		t.Run(dialect.adapter, func(t *testing.T) {
			ctx := context.Background()
			dsn, stop := dialect.start(t, ctx)
			t.Cleanup(stop)

			// The platform mounts the DSN as a file that only its owner
			// reads, with a line ending.
			dsnPath := filepath.Join(t.TempDir(), "database-dsn")
			require.NoError(t, os.WriteFile(dsnPath, []byte(dsn+"\n"), 0o600))

			var file map[string]any
			require.NoError(t, yaml.Unmarshal(fmt.Appendf(nil, `
database:
  adapter: %s
  dsn: {file: %s}
  pool:
    max_open_conns: 8
`, dialect.adapter, dsnPath), &file))
			var cfg database.Config
			require.NoError(t, config.Decode(file["database"], &cfg, config.With(secretsource.Decode)))

			passwords := emailpassword.New(emailpassword.Options{})
			app, err := engine.Prepare([]core.Plugin{passwords}, engine.PrepareConfig{
				Migration: migration.MigrationConfig{FolderPath: filepath.Join(t.TempDir(), "migrations"), Path: migration.PathManaged},
			})
			require.NoError(t, err)

			opened, err := database.Open(ctx, openers, cfg, app.Resolver, nil)
			require.NoError(t, err)
			pool := poolOf(t, opened.Database)
			t.Cleanup(func() { _ = opened.Close() }) // for a test that fails before the end
			assert.Equal(t, 8, pool.Stats().MaxOpenConnections)

			res, err := migration.Generate(ctx, app.Migration, app.Declared(), opened.Migration, migration.RunOptions{Confirm: true})
			require.NoError(t, err)
			require.Equal(t, migration.StatusGenerated, res.Status, res.Message)
			res, err = migration.Migrate(ctx, app.Migration, app.Declared(), opened.Migration, migration.RunOptions{Confirm: true})
			require.NoError(t, err)
			require.Equal(t, migration.StatusApplied, res.Status, res.Message)

			inst, err := engine.Boot(ctx, app, opened.Database, engine.BootConfig{
				Crypto: crypto.Config{
					Secrets: crypto.StaticSecretSource{Secrets: map[int]string{1: testSecret}, Current: 1},
					// The lowest cost Argon2id takes, since the cost isn't under test.
					Password: &crypto.Params{Memory: 8, Iterations: 1, Parallelism: 1},
				},
				Mail:      core.MailConfig{Sender: core.MailSenderFunc(func(context.Context, core.MailMessage) error { return nil })},
				Telemetry: testutils.Quiet(),
			})
			require.NoError(t, err)
			require.NoError(t, inst.Ready(ctx))

			const password = "correct horse battery"
			user, err := passwords.SignUp(ctx, emailpassword.SignUpRequest{Email: "ada@example.com", Password: password})
			require.NoError(t, err)
			signedIn, err := passwords.SignIn(ctx, emailpassword.EmailAndPasswordCredentials{Email: "ada@example.com", Password: password})
			require.NoError(t, err)
			assert.Equal(t, user.ID, signedIn.User.ID)

			require.NoError(t, inst.Close(ctx))
			require.NoError(t, pool.PingContext(ctx), "closing the instance leaves the pool to its owner")
			require.NoError(t, opened.Close())
			assert.ErrorContains(t, pool.PingContext(ctx), "database is closed")
		})
	}
}
