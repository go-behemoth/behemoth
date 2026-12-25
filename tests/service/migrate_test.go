// Package service_test runs the program of the standalone service against
// PostgreSQL, MySQL, and Redis containers, and with a receiver of webhooks. The
// tests in the service module use no server.
package service_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/schema"
	"github.com/go-behemoth/behemoth/service"
	"github.com/go-behemoth/behemoth/tests/testutils"
)

// runAsProgram makes the test binary run the service instead of the tests.
const runAsProgram = "BEHEMOTH_TEST_RUN_SERVICE"

// TestMain runs the program when the variable is set: behemothd with the
// plugin notes added, as a custom build adds one.
func TestMain(m *testing.M) {
	if os.Getenv(runAsProgram) != "" {
		parts := service.Builtin()
		parts.Plugins = append(parts.Plugins, notesFactory())
		service.Main(parts)
	}
	os.Exit(m.Run())
}

// notes is a plugin with one table. The file sets the length of a column, so
// that a test can change the declared tables.
type notes struct{ TitleLength int }

type note struct{}

func (note) SchemaName() string     { return "notes" }
func (note) PrimaryKeyName() string { return "id" }
func (note) PrimaryKeyField() any   { return nil }
func (note) New() behemoth.Model    { return note{} }

func (notes) Meta() core.PluginMeta            { return core.PluginMeta{Name: "notes"} }
func (notes) Version() string                  { return "0.0.0" }
func (notes) Init(*core.AuthContext) error     { return nil }
func (notes) Register(core.HookRegistry) error { return nil }
func (n notes) Declare(ic *core.PluginInitContext) error {
	return ic.Schemas.Declare(note{}, schema.Table{Name: "notes", Columns: []schema.Column{
		{Name: "id", Type: schema.ColTypeString, Length: 36, PrimaryKey: true},
		{Name: "title", Type: schema.ColTypeString, Length: n.TitleLength},
	}})
}

func notesFactory() core.PluginFactory {
	return core.PluginFactory{Name: "notes", Build: func(in core.FactoryInput) (core.Plugin, error) {
		var options struct {
			TitleLength int `config:"title_length"`
		}
		if err := in.Decode(&options); err != nil {
			return nil, err
		}
		return notes{TitleLength: options.TitleLength}, nil
	}}
}

// dialect is a database that the service supports.
type dialect struct {
	adapter string
	driver  string // the database/sql driver of the test's own connection
	start   func(testing.TB, context.Context) (string, func())
	// script returns the DSN for a connection that runs several statements
	// at once.
	script func(dsn string) string
	// readOnly is added to a DSN for a connection that can't write.
	readOnly string
}

var dialects = []dialect{
	{"postgres", "postgres", testutils.StartPostgres, func(dsn string) string { return dsn }, "&default_transaction_read_only=on"},
	{"mysql", "mysql", testutils.StartMySQL, func(dsn string) string { return dsn + "&multiStatements=true" }, "&transaction_read_only=1"},
}

// deployment is a directory with a configuration file and the connection
// string it names. The master secret that the file names doesn't exist at
// first, since migrating doesn't need it.
type deployment struct {
	t       *testing.T
	adapter string
	dir     string
}

func newDeployment(t *testing.T, adapter, dsn string) deployment {
	t.Helper()
	d := deployment{t: t, adapter: adapter, dir: t.TempDir()}
	require.NoError(t, os.WriteFile(filepath.Join(d.dir, "dsn"), []byte(dsn+"\n"), 0o600))
	return d
}

// configure writes the file, with the sections of migration and plugins,
// and the lines of more sections (more).
func (d deployment) configure(migration, plugins string, more ...string) {
	d.t.Helper()
	require.NoError(d.t, os.WriteFile(filepath.Join(d.dir, "config.yaml"), []byte(strings.Join(append([]string{
		"version: 1",
		"secrets: {dir: " + d.dir + "/nowhere}",
		"database: {adapter: " + d.adapter + ", dsn: {file: " + d.dir + "/dsn}}",
		"router: {base_url: https://auth.example.com, trusted_origins: [https://app.example.com]}",
		"migration: " + migration,
		"plugins: " + plugins,
	}, more...), "\n")), 0o600))
}

// run runs a command of the program with the file, in a process of its own.
func (d deployment) run(command string, args ...string) (code int, stdout, stderr string) {
	d.t.Helper()
	cmd := exec.CommandContext(d.t.Context(), os.Args[0], append(append(strings.Fields(command), "-config", filepath.Join(d.dir, "config.yaml")), args...)...)
	cmd.Env = append(os.Environ(), runAsProgram+"=1")
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		d.t.Errorf("%s %v: %v", command, args, err)
	}
	return cmd.ProcessState.ExitCode(), out.String(), errOut.String()
}

// succeeds runs a command that has to succeed, and returns its output.
func (d deployment) succeeds(command string, args ...string) string {
	d.t.Helper()
	code, stdout, stderr := d.run(command, args...)
	require.Equal(d.t, 0, code, "%s %v\nstdout: %s\nstderr: %s", command, args, stdout, stderr)
	return stdout
}

func openDatabase(t *testing.T, driver, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open(driver, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func hasTable(ctx context.Context, db *sql.DB, table string) bool {
	var n int
	return db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n) == nil
}

// TestCommands runs the commands of a deployment's life against a database:
// its first migration, an older configuration, a change that can lose data,
// the path on which another tool applies the migrations, the service that
// serves requests, and the traces and metrics it sends.
func TestCommands(t *testing.T) {
	for _, dialect := range dialects {
		t.Run(dialect.adapter, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			dsn, stop := dialect.start(t, ctx)
			t.Cleanup(stop)
			db := openDatabase(t, dialect.driver, dsn)
			for _, name := range []string{"second", "third", "fourth", "fifth"} {
				_, err := db.ExecContext(ctx, "CREATE DATABASE "+name)
				require.NoError(t, err)
			}

			t.Run("Managed", func(t *testing.T) { managed(t, ctx, dialect, dsn, db) })
			t.Run("GenerateOnly", func(t *testing.T) {
				generateOnly(t, ctx, dialect, strings.Replace(dsn, "/testdb", "/second", 1))
			})
			t.Run("ValidateWithTheDatabase", func(t *testing.T) {
				validate(t, ctx, dialect, strings.Replace(dsn, "/testdb", "/third", 1))
			})
			t.Run("Serve", func(t *testing.T) {
				serve(t, dialect, strings.Replace(dsn, "/testdb", "/fourth", 1))
			})
			t.Run("Traces", func(t *testing.T) {
				traces(t, dialect, strings.Replace(dsn, "/testdb", "/fifth", 1))
			})
			t.Run("AWrongPassword", func(t *testing.T) {
				d := newDeployment(t, dialect.adapter, strings.Replace(dsn, "secret", "hunter2", 1))
				d.configure("{}", "{emailpassword: }")
				code, stdout, stderr := d.run("migrate", "-confirm")
				assert.Equal(t, 1, code)
				assert.Empty(t, stdout)
				assert.Contains(t, stderr, "open the "+dialect.adapter+" database")
				assert.NotContains(t, stderr, "hunter2")
			})
		})
	}
}

func managed(t *testing.T, ctx context.Context, dialect dialect, dsn string, db *sql.DB) {
	d := newDeployment(t, dialect.adapter, dsn)
	d.configure("{}", "{emailpassword: , username: , notes: {title_length: 64}}")

	// Without -confirm, the migration is shown and the database stays empty.
	shown := d.succeeds("migrate")
	assert.Contains(t, shown, "create table notes")
	assert.Contains(t, shown, "\nScript:\n\n")
	assert.Contains(t, shown, "CREATE TABLE")
	assert.False(t, hasTable(ctx, db, "users"))

	// Each replica of a deployment can run it. One applies the migration.
	outputs := make([]string, 3)
	var wg sync.WaitGroup
	for i := range outputs {
		wg.Go(func() {
			code, stdout, stderr := d.run("migrate", "-confirm")
			assert.Equal(t, 0, code, stderr)
			outputs[i] = stdout
		})
	}
	wg.Wait()
	all := strings.Join(outputs, "")
	assert.Equal(t, 1, strings.Count(all, "Migration 0001 applied."), all)
	assert.Equal(t, 2, strings.Count(all, "Nothing to apply"), all)
	assert.True(t, hasTable(ctx, db, "users"))

	// The file of an older release doesn't have the plugin. Its columns stay.
	d.configure("{}", "{emailpassword: , notes: {title_length: 64}}")
	older := d.succeeds("migrate", "-confirm")
	assert.Contains(t, older, "Nothing declares these columns anymore")
	assert.Contains(t, older, `users: Column "username"`)

	// A shorter column is a question, and the run changes nothing.
	plugins := "{emailpassword: , username: , notes: {title_length: 32}}"
	d.configure("{}", plugins)
	code, stdout, stderr := d.run("migrate", "-confirm")
	assert.Equal(t, 1, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "behemothd migrate: 1 question has no answer:\n\n  alter_column_notes_title\n")

	// The file can leave it, and each run says so.
	d.configure("{leave: [alter_column_notes_title]}", plugins)
	for range 2 {
		left := d.succeeds("migrate", "-confirm")
		assert.Contains(t, left, "except for 1 column(s) left as they are")
		assert.Contains(t, left, "  alter_column_notes_title: ")
		assert.Contains(t, left, "length 64 -> 32")
	}

	// An answer comes before the file's list.
	applied := d.succeeds("migrate", "-confirm", "-answer", "alter_column_notes_title=Apply alter")
	assert.Contains(t, applied, "Migration 0002 applied.")
	assert.NotContains(t, applied, "stay as they are")
	assert.Equal(t, "Nothing to apply: the snapshot in the database matches the declared schema.\n", d.succeeds("migrate"))

	code, _, stderr = d.run("generate")
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, `migration.path is "managed"`)
}

// validate runs config validate -database on a database without tables, and
// then on a migrated one. The connection of the check is read-only, so the
// check fails if it writes.
func validate(t *testing.T, ctx context.Context, dialect dialect, dsn string) {
	db := openDatabase(t, dialect.driver, dsn)
	d := newDeployment(t, dialect.adapter, dsn)
	d.configure("{}", "{emailpassword: , username: }")
	check := func() (code int, stdout, stderr string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(d.dir, "dsn"), []byte(dsn+dialect.readOnly), 0o600))
		defer func() { require.NoError(t, os.WriteFile(filepath.Join(d.dir, "dsn"), []byte(dsn), 0o600)) }()
		return d.run("config validate", "-database")
	}
	const cantStart = "config.yaml: the file has no problem, and the service can't start with it: "

	code, stdout, stderr := check()
	assert.Equal(t, 1, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, cantStart+"the database needs a migration. It lacks: table ")
	assert.Contains(t, stderr, `"behemothd migrate -confirm"`)
	d.succeeds("migrate", "-confirm")

	code, _, stderr = check()
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, filepath.Join(d.dir, "nowhere"), "the master secret is missing")

	secrets := filepath.Join(d.dir, "nowhere")
	require.NoError(t, os.Mkdir(secrets, 0o700))
	for name, content := range map[string]string{"2": strings.Repeat("ab", 32), "current": "2"} {
		require.NoError(t, os.WriteFile(filepath.Join(secrets, name), []byte(content), 0o600))
	}
	code, stdout, stderr = check()
	require.Equal(t, 0, code, stderr)
	assert.Contains(t, stdout, "config.yaml: no problem found, and the service can start. Plugins: emailpassword, username.")
	var versions int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM secret_versions").Scan(&versions))
	assert.Zero(t, versions, "the check recorded a version")

	// The running service has version 1, which this deployment lacks.
	_, err := db.ExecContext(ctx, "INSERT INTO secret_versions (version, recorded_at) VALUES (1, CURRENT_TIMESTAMP)")
	require.NoError(t, err)
	code, _, stderr = check()
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "that aren't retired: 1.")

	// The running service has a different secret as version 2.
	_, err = db.ExecContext(ctx, "INSERT INTO secret_versions (version, fingerprint, recorded_at) VALUES (2, 'another', CURRENT_TIMESTAMP)")
	require.NoError(t, err)
	code, _, stderr = check()
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "have a different secret than when the table secret_versions recorded them: 2.")

	// The connection is read-only, or the checks above show nothing.
	readOnly := openDatabase(t, dialect.driver, dsn+dialect.readOnly)
	_, err = readOnly.ExecContext(ctx, "DELETE FROM secret_versions")
	require.Error(t, err)
	assert.Contains(t, strings.ToLower(err.Error()), "read")
}

func generateOnly(t *testing.T, ctx context.Context, dialect dialect, dsn string) {
	db := openDatabase(t, dialect.driver, dialect.script(dsn))
	d := newDeployment(t, dialect.adapter, dsn)
	folder := filepath.Join(d.dir, "migrations")
	d.configure("{path: generate_only, folder: "+folder+"}", "{emailpassword: , notes: {title_length: 64}}")

	written := d.succeeds("generate", "-confirm")
	assert.Contains(t, written, "create table notes")
	assert.False(t, hasTable(ctx, db, "users"), "generate changed the database")
	scripts, err := filepath.Glob(filepath.Join(folder, "0001_*.sql"))
	require.NoError(t, err)
	require.Len(t, scripts, 1)

	// Another tool runs the script.
	script, err := os.ReadFile(scripts[0])
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, string(script))
	require.NoError(t, err)
	assert.Contains(t, d.succeeds("generate"), "No schema changes detected.")

	code, _, stderr := d.run("migrate", "-confirm")
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, `migration.path is "generate_only"`)
}
