package migrations

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/cli"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/migration"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/plugins/twofactor"
	"github.com/go-behemoth/behemoth/plugins/username"
	"github.com/go-behemoth/behemoth/plugins/webhooks"
	"github.com/go-behemoth/behemoth/schema"
	"github.com/go-behemoth/behemoth/storage/adapters/mysql"
	"github.com/go-behemoth/behemoth/storage/adapters/postgres"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// backendDialect is what the backend tests need to know about one database:
// its MigrationBackend, how its script quotes a name, and how an
// application's own tool runs a script.
type backendDialect struct {
	newBackend func(db *sql.DB, resolver behemoth.SchemaResolver) migration.Backend
	quote      func(name string) string
	apply      func(ctx context.Context, db *sql.DB, script string) error
}

var postgresDialect = backendDialect{
	newBackend: postgres.MigrationBackend,
	quote:      func(name string) string { return `"` + name + `"` },
	apply: func(ctx context.Context, db *sql.DB, script string) error {
		_, err := db.ExecContext(ctx, script) // lib/pq runs several statements in one call
		return err
	},
}

var mysqlDialect = backendDialect{
	newBackend: mysql.MigrationBackend,
	quote:      func(name string) string { return "`" + name + "`" },
	apply:      execStatements,
}

// execStatements runs a MySQL script one statement at a time, as the mysql
// client does. The test's connection has no multiStatements, which one call
// for the whole script would need. The scripts here have no semicolon at the
// end of a line inside a statement.
func execStatements(ctx context.Context, db *sql.DB, script string) error {
	var body strings.Builder
	for _, line := range strings.Split(script, "\n") {
		if !strings.HasPrefix(line, "--") {
			body.WriteString(line + "\n")
		}
	}
	for _, stmt := range strings.Split(body.String(), ";\n") {
		if stmt = strings.TrimSpace(stmt); stmt != "" {
			if _, err := db.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("%s: %w", stmt, err)
			}
		}
	}
	return nil
}

// ownBackend is d's backend for app, with Close left unset: db belongs to
// the test.
func ownBackend(d backendDialect, db *sql.DB, resolver behemoth.SchemaResolver) migration.Backend {
	backend := d.newBackend(db, resolver)
	backend.Close = nil
	return backend
}

// scriptOf returns the script generate wrote next to m.
func scriptOf(t *testing.T, cfg migration.MigrationConfig, m *migration.Migration) string {
	t.Helper()
	require.NotNil(t, m)
	b, err := os.ReadFile(filepath.Join(cfg.FolderPath, m.ID+"_"+m.Name+".sql"))
	require.NoError(t, err, "the backend's renderer writes the script")
	return string(b)
}

func operations(m *migration.Migration) string {
	if m == nil {
		return "no migration"
	}
	ids := make([]string, len(m.Up))
	for i, op := range m.Up {
		ids[i] = op.ID
	}
	return strings.Join(ids, ", ")
}

// migrationBackend drives a dialect's MigrationBackend the way the behemoth
// command line does, through migration.Generate, and then checks the two
// halves of it that only the managed path uses.
//
// The table has a physical name of its own and a renamed column. Rendering,
// introspection and the ledger all go through the resolver the backend was
// given, so a backend that dropped it would fail here.
func migrationBackend(t *testing.T, db *sql.DB, d backendDialect) {
	ctx := context.Background()

	members := schema.Table{
		Name: "members", PhysicalName: "app_members",
		Columns: []schema.Column{
			{Name: "id", Type: schema.ColTypeString, Length: 36, PrimaryKey: true},
			{Name: "email", PhysicalName: "email_address", Type: schema.ColTypeString, Length: 255},
		},
	}
	registry := schema.NewRegistry()
	require.NoError(t, registry.Declare(tableModel{name: members.Name}, members))
	require.NoError(t, registry.Freeze())

	cfg := migration.NewMigrationConfig(migration.MigrationConfig{FolderPath: filepath.Join(t.TempDir(), "migrations")})
	resolver := migration.NewSchemaResolver()
	resolver.Freeze(migration.BuildSchemaResolverTable(registry, cfg))

	backend := ownBackend(d, db, resolver)
	declared := migration.Declared{Schemas: registry}

	requireMissing(t, ctx, declared, backend, "table app_members")

	// Without Confirm the migration is reported and nothing is written.
	res, err := migration.Generate(ctx, cfg, declared, backend, migration.RunOptions{})
	require.NoError(t, err)
	require.Equal(t, migration.StatusAwaitingConfirmation, res.Status)
	require.NoFileExists(t, filepath.Join(cfg.FolderPath, "0001_create_members.json"))

	res, err = migration.Generate(ctx, cfg, declared, backend, migration.RunOptions{Confirm: true})
	require.NoError(t, err)
	require.Equal(t, migration.StatusGenerated, res.Status)
	require.FileExists(t, filepath.Join(cfg.FolderPath, "0001_create_members.json"))

	script := scriptOf(t, cfg, res.Migration)
	assert.Contains(t, script, d.quote("app_members"))
	assert.Contains(t, script, d.quote("email_address"))

	// The application's own tool applies the script.
	require.NoError(t, d.apply(ctx, db, script))

	// The introspector reads the physical names back as the declared ones,
	// so the database now matches.
	res, err = migration.Generate(ctx, cfg, declared, backend, migration.RunOptions{Confirm: true})
	require.NoError(t, err)
	assert.Equal(t, migration.StatusNoChanges, res.Status, res.Message)

	requireMissing(t, ctx, declared, backend)

	// The managed path's halves: what Driver records, DB reads back.
	runner := migration.NewMigrationRunner(backend.DB, backend.Driver, cfg, nil)
	next := migration.Migration{ID: "0002", Up: []migration.SchemaOperation{
		addColumnOp(members.Name, schema.Column{Name: "nickname", Type: schema.ColTypeString, Length: 64, Nullable: true}),
	}}
	pending, err := runner.Pending(ctx, []migration.Migration{next})
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.NoError(t, runner.Apply(ctx, pending))

	pending, err = runner.Pending(ctx, []migration.Migration{next})
	require.NoError(t, err)
	assert.Empty(t, pending, "the adapter reads the ledger the driver wrote")
	snapshot, err := runner.LoadSnapshot(ctx)
	require.NoError(t, err)
	assert.Equal(t, next.ID, snapshot.Version)
}

// notesTable is an application table next to core's: it references users,
// has an index, and a title of the given length, which a later version
// narrows. extra are columns a later version adds.
func notesTable(titleLength int, extra ...schema.Column) schema.Table {
	notes := schema.Table{
		Name: "notes",
		Columns: []schema.Column{
			{Name: "id", Type: schema.ColTypeString, Length: 36, PrimaryKey: true},
			{Name: "user_id", Type: schema.ColTypeString, Length: 36},
			{Name: "title", Type: schema.ColTypeString, Length: titleLength},
			{Name: "body", Type: schema.ColTypeText},
			{Name: "created_at", Type: schema.ColTypeTimestamp},
		},
		Indexes: []schema.Index{{Name: "idx_notes_user_id", Columns: []string{"user_id"}}},
		ForeignKeys: []schema.ForeignKey{{
			Name: "fk_notes_user", Columns: []string{"user_id"},
			RefTable: "users", RefColumns: []string{"id"}, OnDelete: schema.FKCascade,
		}},
	}
	notes.Columns = append(notes.Columns, extra...)
	return notes
}

var pinned = schema.Column{Name: "pinned", Type: schema.ColTypeBoolean, Default: false}

// prepareNotesApp prepares an application with the email/password plugin,
// so every core table is declared, and notes.
func prepareNotesApp(t *testing.T, dir string, path migration.MigrationPath, notes schema.Table) *engine.PreparedApp {
	t.Helper()
	return prepareApp(t, migration.MigrationConfig{FolderPath: dir, Path: path}, notes, emailpassword.New(emailpassword.Options{}))
}

func prepareApp(t *testing.T, cfg migration.MigrationConfig, notes schema.Table, plugins ...core.Plugin) *engine.PreparedApp {
	t.Helper()
	app, err := engine.Prepare(plugins, engine.PrepareConfig{
		Migration: cfg,
		Schema:    func(reg schema.Registry) error { return reg.Declare(tableModel{name: notes.Name}, notes) },
	})
	require.NoError(t, err)
	return app
}

// requireLiveMatches compares app's declarations with the live database, as
// the generate-only path does, and fails unless they match: the introspector
// reads back what the driver created.
func requireLiveMatches(t *testing.T, ctx context.Context, app *engine.PreparedApp, backend migration.Backend) {
	t.Helper()
	cfg := app.Migration
	cfg.Path, cfg.NoFolder = migration.PathGenerateOnly, false
	cfg.FolderPath = t.TempDir()
	res, err := migration.Generate(ctx, cfg, app.Declared(), backend, migration.RunOptions{})
	require.NoError(t, err)
	require.Equal(t, migration.StatusNoChanges, res.Status, "%s\noperations: %s", res.Message, operations(res.Migration))
}

// requireMissing compares what the database lacks of the declared tables with
// want, one description for each table.
func requireMissing(t *testing.T, ctx context.Context, declared migration.Declared, backend migration.Backend, want ...string) {
	t.Helper()
	missing, err := migration.MissingTables(ctx, declared, backend)
	require.NoError(t, err)
	got := make([]string, len(missing))
	for i, m := range missing {
		got[i] = m.String()
	}
	require.ElementsMatch(t, want, got)
}

// requireColumnLength reads table.column's length back from the database.
func requireColumnLength(t *testing.T, ctx context.Context, backend migration.Backend, table, column string, want int) {
	t.Helper()
	live, err := backend.Introspector.Introspect(ctx, table)
	require.NoError(t, err)
	for _, col := range live.Schema.Columns {
		if col.Name == column {
			assert.Equal(t, want, col.Length, "%s.%s", table, column)
			return
		}
	}
	t.Errorf("%s has no column %s", table, column)
}

// applyAlter answers the question narrowing notes.title raises, before the
// run, as -answer does.
func applyAlter(app *engine.PreparedApp) *migration.FilePresenter {
	file := migration.NewFilePresenter(migration.DraftPath(app.Migration))
	file.Given = map[string]string{"alter_column_notes_title": "Apply alter"}
	return file
}

// migrationPipeline runs the pipeline the command line drives over every
// table core declares, and one of the application's own: on the generate-only
// path, on the managed path, from a baseline, and through the command line
// itself. On each path a later version narrows a column, which raises a
// question, and adds one. After each migration, the declarations are compared
// with the live database, which checks that the introspector reads back
// what the driver created.
func migrationPipeline(t *testing.T, db *sql.DB, d backendDialect, dropAll func(context.Context) error) {
	ctx := context.Background()

	t.Run("GenerateOnly", func(t *testing.T) {
		require.NoError(t, dropAll(ctx))
		dir := filepath.Join(t.TempDir(), "migrations")
		app := prepareNotesApp(t, dir, migration.PathGenerateOnly, notesTable(64))
		backend := ownBackend(d, db, app.Resolver)

		res, err := migration.Generate(ctx, app.Migration, app.Declared(), backend, migration.RunOptions{Confirm: true})
		require.NoError(t, err)
		require.Equal(t, migration.StatusGenerated, res.Status, res.Message)
		require.NoError(t, d.apply(ctx, db, scriptOf(t, app.Migration, res.Migration)))
		requireLiveMatches(t, ctx, app, backend)

		// A later version narrows title and adds pinned. The run stops on
		// the question, and an answer given before the run settles it.
		app = prepareNotesApp(t, dir, migration.PathGenerateOnly, notesTable(32, pinned))
		backend = ownBackend(d, db, app.Resolver)
		_, err = migration.Generate(ctx, app.Migration, app.Declared(), backend, migration.RunOptions{Confirm: true})
		require.True(t, errs.IsCode(err, errs.CodeMigrationUnresolvedIssues), "%v", err)
		res, err = migration.Generate(ctx, app.Migration, app.Declared(), backend, migration.RunOptions{Confirm: true, Presenter: applyAlter(app)})
		require.NoError(t, err)
		require.Equal(t, migration.StatusGenerated, res.Status, res.Message)
		require.NoError(t, d.apply(ctx, db, scriptOf(t, app.Migration, res.Migration)))
		requireLiveMatches(t, ctx, app, backend)
		requireColumnLength(t, ctx, backend, "notes", "title", 32)
	})

	t.Run("Managed", func(t *testing.T) {
		require.NoError(t, dropAll(ctx))
		dir := filepath.Join(t.TempDir(), "migrations")
		app := prepareNotesApp(t, dir, migration.PathManaged, notesTable(64))
		backend := ownBackend(d, db, app.Resolver)
		generate := func(opts migration.RunOptions) *migration.RunResult {
			t.Helper()
			res, err := migration.Generate(ctx, app.Migration, app.Declared(), backend, opts)
			require.NoError(t, err)
			return res
		}
		migrate := func() *migration.RunResult {
			t.Helper()
			res, err := migration.Migrate(ctx, app.Migration, app.Declared(), backend, migration.RunOptions{Confirm: true})
			require.NoError(t, err)
			return res
		}

		res := generate(migration.RunOptions{Confirm: true})
		require.Equal(t, migration.StatusGenerated, res.Status, res.Message)
		res = migrate()
		require.Equal(t, migration.StatusApplied, res.Status, res.Message)
		res = generate(migration.RunOptions{})
		require.Equal(t, migration.StatusNoChanges, res.Status, res.Message)
		requireLiveMatches(t, ctx, app, backend)

		app = prepareNotesApp(t, dir, migration.PathManaged, notesTable(32, pinned))
		backend = ownBackend(d, db, app.Resolver)
		_, err := migration.Generate(ctx, app.Migration, app.Declared(), backend, migration.RunOptions{Confirm: true})
		require.True(t, errs.IsCode(err, errs.CodeMigrationUnresolvedIssues), "%v", err)
		res = generate(migration.RunOptions{Confirm: true, Presenter: applyAlter(app)})
		require.Equal(t, migration.StatusGenerated, res.Status, res.Message)
		require.Equal(t, "0002", res.Migration.ID)
		res = migrate()
		require.Equal(t, migration.StatusApplied, res.Status, res.Message)
		res = generate(migration.RunOptions{})
		require.Equal(t, migration.StatusNoChanges, res.Status, res.Message)
		requireLiveMatches(t, ctx, app, backend)
		requireColumnLength(t, ctx, backend, "notes", "title", 32)
	})

	// A column with an index is renamed, which keeps its data, and dropped.
	// The index is changed under the same name along the way.
	t.Run("RenamedAndDroppedColumn", func(t *testing.T) {
		require.NoError(t, dropAll(ctx))
		dir := filepath.Join(t.TempDir(), "migrations")
		nick := schema.Column{Name: "nick", Type: schema.ColTypeString, Length: 40, Nullable: true}
		run := func(answers map[string]string, columns ...schema.Column) *engine.PreparedApp {
			t.Helper()
			notes := notesTable(64, columns...)
			for _, column := range columns {
				notes.Indexes = append(notes.Indexes, schema.Index{Name: "idx_notes_extra", Columns: []string{column.Name, "title"}})
			}
			app := prepareNotesApp(t, dir, migration.PathManaged, notes)
			file := migration.NewFilePresenter(migration.DraftPath(app.Migration))
			file.Given = answers
			res, err := migration.Generate(ctx, app.Migration, app.Declared(), ownBackend(d, db, app.Resolver), migration.RunOptions{Confirm: true, Presenter: file})
			require.NoError(t, err)
			require.Equal(t, migration.StatusGenerated, res.Status, res.Message)
			res, err = migration.Migrate(ctx, app.Migration, app.Declared(), ownBackend(d, db, app.Resolver), migration.RunOptions{Confirm: true})
			require.NoError(t, err)
			require.Equal(t, migration.StatusApplied, res.Status, res.Message)
			return app
		}
		run(nil, nick)
		insertNote(t, ctx, db, d, "nick", "ada")

		renamed := nick
		renamed.Name = "handle"
		app := run(map[string]string{"rename_column_notes_nick_to_handle": "Rename nick -> handle"}, renamed)
		requireLiveMatches(t, ctx, app, ownBackend(d, db, app.Resolver))
		requireNoteValue(t, ctx, db, d, "handle", "ada")

		app = run(map[string]string{"drop_column_notes_handle": "Drop column handle"})
		requireLiveMatches(t, ctx, app, ownBackend(d, db, app.Resolver))
	})

	t.Run("Baseline", func(t *testing.T) {
		require.NoError(t, dropAll(ctx))
		// The tables exist already: the application applied them with its
		// own tool before it moved to the managed path.
		own := prepareNotesApp(t, filepath.Join(t.TempDir(), "own"), migration.PathGenerateOnly, notesTable(64))
		res, err := migration.Generate(ctx, own.Migration, own.Declared(), ownBackend(d, db, own.Resolver), migration.RunOptions{Confirm: true})
		require.NoError(t, err)
		require.NoError(t, d.apply(ctx, db, scriptOf(t, own.Migration, res.Migration)))

		app := prepareNotesApp(t, filepath.Join(t.TempDir(), "migrations"), migration.PathManaged, notesTable(64))
		backend := ownBackend(d, db, app.Resolver)
		res, err = migration.Generate(ctx, app.Migration, app.Declared(), backend, migration.RunOptions{Confirm: true})
		require.NoError(t, err)
		require.Equal(t, migration.StatusGenerated, res.Status, res.Message)
		require.True(t, res.Migration.IsBaseline, "the first migration of a database that holds the tables is a baseline")

		// migrate generates the baseline again and records it only if it
		// still matches: introspection has to read the same tables twice.
		res, err = migration.Migrate(ctx, app.Migration, app.Declared(), backend, migration.RunOptions{Confirm: true})
		require.NoError(t, err)
		require.Equal(t, migration.StatusApplied, res.Status, res.Message)
		res, err = migration.Generate(ctx, app.Migration, app.Declared(), backend, migration.RunOptions{})
		require.NoError(t, err)
		require.Equal(t, migration.StatusNoChanges, res.Status, "%s\noperations: %s", res.Message, operations(res.Migration))
	})

	t.Run("CommandLine", func(t *testing.T) {
		require.NoError(t, dropAll(ctx))
		dir := filepath.Join(t.TempDir(), "migrations")
		var app *engine.PreparedApp
		prepare := func() (*engine.PreparedApp, error) {
			app = prepareNotesApp(t, dir, migration.PathGenerateOnly, notesTable(64))
			return app, nil
		}
		backendFunc := func(_ context.Context, app *engine.PreparedApp) (migration.Backend, error) {
			return ownBackend(d, db, app.Resolver), nil
		}
		run := func(args ...string) (int, string, string) {
			var stdout, stderr bytes.Buffer
			code := cli.Run(ctx, args, nil, &stdout, &stderr, prepare, backendFunc)
			return code, stdout.String(), stderr.String()
		}

		code, stdout, stderr := run("generate", "-confirm")
		require.Equal(t, cli.ExitOK, code, "stdout: %s\nstderr: %s", stdout, stderr)
		require.Contains(t, stdout, "create table users")
		scripts, err := filepath.Glob(filepath.Join(dir, "0001_*.sql"))
		require.NoError(t, err)
		require.Len(t, scripts, 1)
		script, err := os.ReadFile(scripts[0])
		require.NoError(t, err)
		require.NoError(t, d.apply(ctx, db, string(script)))

		code, stdout, stderr = run("generate")
		require.Equal(t, cli.ExitOK, code, "stdout: %s\nstderr: %s", stdout, stderr)
		assert.Contains(t, stdout, "No schema changes detected.")
	})
}

// insertNote inserts a user and one of their notes, with value in column.
func insertNote(t *testing.T, ctx context.Context, db *sql.DB, d backendDialect, column, value string) {
	t.Helper()
	exec := func(query string) {
		_, err := db.ExecContext(ctx, query)
		require.NoError(t, err, query)
	}
	exec(fmt.Sprintf("INSERT INTO %s (id, email, email_verified, created_at, updated_at) VALUES ('u1', 'ada@example.com', false, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)", d.quote("users")))
	exec(fmt.Sprintf("INSERT INTO %s (id, user_id, title, body, created_at, %s) VALUES ('n1', 'u1', 't', 'b', CURRENT_TIMESTAMP, '%s')", d.quote("notes"), d.quote(column), value))
}

// requireNoteValue reads column back from the note insertNote inserted.
func requireNoteValue(t *testing.T, ctx context.Context, db *sql.DB, d backendDialect, column, want string) {
	t.Helper()
	var got sql.NullString
	query := fmt.Sprintf("SELECT %s FROM %s WHERE id = 'n1'", d.quote(column), d.quote("notes"))
	require.NoError(t, db.QueryRowContext(ctx, query).Scan(&got))
	require.Equal(t, want, got.String, column)
}

// migrationWithoutFolder runs the managed path without a migrations folder
// over every table core declares, and one of the application's own.
func migrationWithoutFolder(t *testing.T, db *sql.DB, d backendDialect, dropAll func(context.Context) error) {
	ctx := context.Background()
	noFolder := migration.MigrationConfig{Path: migration.PathManaged, NoFolder: true}
	migrate := func(t *testing.T, app *engine.PreparedApp, confirm bool) (*migration.RunResult, error) {
		t.Helper()
		return migration.Migrate(ctx, app.Migration, app.Declared(), ownBackend(d, db, app.Resolver), migration.RunOptions{Confirm: confirm})
	}
	requireStatus := func(t *testing.T, app *engine.PreparedApp, want migration.RunStatus) *migration.RunResult {
		t.Helper()
		res, err := migrate(t, app, true)
		require.NoError(t, err)
		require.Equal(t, want, res.Status, "%s\noperations: %s", res.Message, operations(res.Migration))
		return res
	}

	t.Run("EmptyDatabaseThenAnAddedPlugin", func(t *testing.T) {
		require.NoError(t, dropAll(ctx))
		password := emailpassword.New(emailpassword.Options{})
		app := prepareApp(t, noFolder, notesTable(64), password)

		// The script is the SQL that the confirmed run executes.
		res, err := migrate(t, app, false)
		require.NoError(t, err)
		require.Equal(t, migration.StatusAwaitingConfirmation, res.Status)
		assert.Contains(t, res.Script, "CREATE TABLE "+d.quote("notes"))
		exists, err := ownBackend(d, db, app.Resolver).Introspector.TableExists(ctx, "notes")
		require.NoError(t, err)
		require.False(t, exists, "a run without Confirm created a table")
		missing, err := migration.MissingTables(ctx, app.Declared(), ownBackend(d, db, app.Resolver))
		require.NoError(t, err)
		require.Len(t, missing, len(app.Schemas.All()), "every declared table is missing")

		require.Equal(t, "0001", requireStatus(t, app, migration.StatusApplied).Migration.ID)
		requireLiveMatches(t, ctx, app, ownBackend(d, db, app.Resolver))
		requireMissing(t, ctx, app.Declared(), ownBackend(d, db, app.Resolver))
		requireStatus(t, app, migration.StatusNoChanges)

		// A plugin that adds columns to users, and two that add tables.
		older := app
		app = prepareApp(t, noFolder, notesTable(64, pinned), password, username.New(password, username.Options{}), twofactor.New(twofactor.Options{Issuer: "test"}), webhooks.New(webhooks.Options{}))
		requireMissing(t, ctx, app.Declared(), ownBackend(d, db, app.Resolver),
			"columns users.username, users.display_username", "column notes.pinned",
			"table two_factor_failures", "table two_factor_methods", "table two_factor_recovery_codes", "table webhook_outbox")
		res = requireStatus(t, app, migration.StatusApplied)
		require.Equal(t, "0002", res.Migration.ID)
		assert.Contains(t, res.Script, d.quote("display_username"))
		requireLiveMatches(t, ctx, app, ownBackend(d, db, app.Resolver))
		requireStatus(t, app, migration.StatusNoChanges)
		requireMissing(t, ctx, app.Declared(), ownBackend(d, db, app.Resolver))
		// During a rolling upgrade, the older version starts on this database.
		requireMissing(t, ctx, older.Declared(), ownBackend(d, db, older.Resolver))

		// A view is no table to write to.
		for _, statement := range []string{"DROP TABLE " + d.quote("notes"), "CREATE VIEW " + d.quote("notes") + " AS SELECT * FROM " + d.quote("users")} {
			_, err = db.ExecContext(ctx, statement)
			require.NoError(t, err)
		}
		requireMissing(t, ctx, older.Declared(), ownBackend(d, db, older.Resolver), "table notes (the database has a view with this name)")
		_, err = db.ExecContext(ctx, "DROP VIEW "+d.quote("notes"))
		require.NoError(t, err)
	})

	t.Run("ANarrowingChangeNeedsAnAnswer", func(t *testing.T) {
		require.NoError(t, dropAll(ctx))
		password := emailpassword.New(emailpassword.Options{})
		app := prepareApp(t, noFolder, notesTable(64, pinned), password, username.New(password, username.Options{}), twofactor.New(twofactor.Options{Issuer: "test"}))
		requireStatus(t, app, migration.StatusApplied)

		// A change that can lose data has no answer.
		app = prepareApp(t, noFolder, notesTable(32, pinned), password, username.New(password, username.Options{}), twofactor.New(twofactor.Options{Issuer: "test"}))
		_, err := migrate(t, app, true)
		require.True(t, errs.IsCode(err, errs.CodeMigrationUnresolvedIssues), "%v", err)
		requireColumnLength(t, ctx, ownBackend(d, db, app.Resolver), "notes", "title", 64)

		// Left as it is, it stays in the database, and each run says so. An
		// answer changes it after all.
		leave := migration.RunOptions{Confirm: true, Leave: []string{"alter_column_notes_title"}}
		for range 2 {
			res, err := migration.Migrate(ctx, app.Migration, app.Declared(), ownBackend(d, db, app.Resolver), leave)
			require.NoError(t, err)
			require.Equal(t, migration.StatusNoChanges, res.Status, res.Message)
			require.Len(t, res.Left, 1)
			require.Contains(t, res.Left[0].Description, "length 64 -> 32")
			requireColumnLength(t, ctx, ownBackend(d, db, app.Resolver), "notes", "title", 64)
		}
		leave.Answers = map[string]string{"alter_column_notes_title": "Apply alter"}
		res, err := migration.Migrate(ctx, app.Migration, app.Declared(), ownBackend(d, db, app.Resolver), leave)
		require.NoError(t, err)
		require.Equal(t, migration.StatusApplied, res.Status, res.Message)
		require.Empty(t, res.Left)
		requireColumnLength(t, ctx, ownBackend(d, db, app.Resolver), "notes", "title", 32)
	})

	// A rollback to a setup without a plugin leaves the plugin's columns and
	// their data, and the upgrade after it finds them. Dropping them, and a
	// column that blocks inserts, takes an answer.
	t.Run("RollbackAndUpgrade", func(t *testing.T) {
		require.NoError(t, dropAll(ctx))
		password := emailpassword.New(emailpassword.Options{})
		badge := schema.Column{Name: "badge", Type: schema.ColTypeInteger}
		older := prepareApp(t, noFolder, notesTable(64), password)
		newer := prepareApp(t, noFolder, notesTable(64, pinned), password, username.New(password, username.Options{}), twofactor.New(twofactor.Options{Issuer: "test"}))
		answer := func(app *engine.PreparedApp, answers map[string]string) (*migration.RunResult, error) {
			return migration.Migrate(ctx, app.Migration, app.Declared(), ownBackend(d, db, app.Resolver), migration.RunOptions{Confirm: true, Answers: answers})
		}
		undeclared := func(res *migration.RunResult) []string {
			ids := []string{}
			for _, q := range res.Undeclared {
				ids = append(ids, q.ID)
			}
			return ids
		}
		left := []string{"drop_column_notes_pinned", "drop_column_users_display_username", "drop_column_users_username"}

		requireStatus(t, newer, migration.StatusApplied)
		insertNote(t, ctx, db, d, "pinned", "1")
		_, err := db.ExecContext(ctx, "UPDATE "+d.quote("users")+" SET username = 'ada'")
		require.NoError(t, err)

		res, err := migrate(t, older, true)
		require.NoError(t, err)
		require.Equal(t, left, undeclared(res))
		res = requireStatus(t, newer, migration.StatusNoChanges)
		require.Empty(t, undeclared(res))
		var name string
		require.NoError(t, db.QueryRowContext(ctx, "SELECT username FROM "+d.quote("users")).Scan(&name))
		require.Equal(t, "ada", name, "the rollback lost a username")
		requireLiveMatches(t, ctx, newer, ownBackend(d, db, newer.Resolver))

		// The answer drops the column in the database too.
		res, err = answer(older, map[string]string{left[1]: "Drop column display_username", left[2]: "Drop column username"})
		require.NoError(t, err)
		require.Equal(t, left[:1], undeclared(res))
		require.Error(t, db.QueryRowContext(ctx, "SELECT username FROM "+d.quote("users")).Scan(&name))
		// The plugin comes back: its columns are added again, without data.
		requireStatus(t, newer, migration.StatusApplied)
		requireLiveMatches(t, ctx, newer, ownBackend(d, db, newer.Resolver))

		// A column that blocks inserts stops the run, and the database agrees.
		require.NoError(t, dropAll(ctx))
		requireStatus(t, prepareApp(t, noFolder, notesTable(64, badge, pinned), password), migration.StatusApplied)
		blocked := prepareApp(t, noFolder, notesTable(64, pinned), password)
		res, err = answer(blocked, nil)
		require.True(t, errs.IsCode(err, errs.CodeMigrationUnresolvedIssues), "%v", err)
		require.Len(t, res.Questions, 1)
		require.Equal(t, "drop_column_notes_badge", res.Questions[0].ID)
		_, err = answer(blocked, map[string]string{"drop_column_notes_badge": "Drop column badge"})
		require.NoError(t, err)
		insertNote(t, ctx, db, d, "pinned", "1")
		requireLiveMatches(t, ctx, blocked, ownBackend(d, db, blocked.Resolver))
	})

	// A column that stays can look like the old name of a new one. Both are
	// kept, also when the new one has an index.
	t.Run("KeepAnOldColumnNextToANewOne", func(t *testing.T) {
		require.NoError(t, dropAll(ctx))
		password := emailpassword.New(emailpassword.Options{})
		nick := schema.Column{Name: "nick", Type: schema.ColTypeString, Length: 40, Nullable: true}
		handle := nick
		handle.Name = "handle"
		requireStatus(t, prepareApp(t, noFolder, notesTable(64, nick), password), migration.StatusApplied)
		insertNote(t, ctx, db, d, "nick", "ada")

		notes := notesTable(64, handle)
		notes.Indexes = append(notes.Indexes, schema.Index{Name: "idx_notes_handle", Columns: []string{"handle"}})
		app := prepareApp(t, noFolder, notes, password)
		res, err := migration.Migrate(ctx, app.Migration, app.Declared(), ownBackend(d, db, app.Resolver), migration.RunOptions{Confirm: true, Leave: []string{"rename_column_notes_nick_to_handle"}})
		require.NoError(t, err)
		require.Equal(t, migration.StatusApplied, res.Status, res.Message)
		requireNoteValue(t, ctx, db, d, "nick", "ada")
		requireNoteValue(t, ctx, db, d, "handle", "")
		requireStatus(t, app, migration.StatusNoChanges)
	})

	t.Run("AfterAFolder", func(t *testing.T) {
		require.NoError(t, dropAll(ctx))
		folder := prepareNotesApp(t, filepath.Join(t.TempDir(), "migrations"), migration.PathManaged, notesTable(64))
		for _, run := range []func(context.Context, migration.MigrationConfig, migration.Declared, migration.Backend, migration.RunOptions) (*migration.RunResult, error){
			migration.Generate, migration.Migrate,
		} {
			_, err := run(ctx, folder.Migration, folder.Declared(), ownBackend(d, db, folder.Resolver), migration.RunOptions{Confirm: true})
			require.NoError(t, err)
		}

		requireStatus(t, prepareApp(t, noFolder, notesTable(64), emailpassword.New(emailpassword.Options{})), migration.StatusNoChanges)
		app := prepareApp(t, noFolder, notesTable(64, pinned), emailpassword.New(emailpassword.Options{}))
		require.Equal(t, "0002", requireStatus(t, app, migration.StatusApplied).Migration.ID)
		requireLiveMatches(t, ctx, app, ownBackend(d, db, app.Resolver))
	})

	t.Run("TablesOfAnotherTool", func(t *testing.T) {
		require.NoError(t, dropAll(ctx))
		own := prepareNotesApp(t, filepath.Join(t.TempDir(), "own"), migration.PathGenerateOnly, notesTable(64))
		res, err := migration.Generate(ctx, own.Migration, own.Declared(), ownBackend(d, db, own.Resolver), migration.RunOptions{Confirm: true})
		require.NoError(t, err)
		require.NoError(t, d.apply(ctx, db, scriptOf(t, own.Migration, res.Migration)))

		_, err = migrate(t, prepareApp(t, noFolder, notesTable(64), emailpassword.New(emailpassword.Options{})), true)
		require.True(t, errs.IsCode(err, errs.CodeMigrationTablesWithoutLedger), "%v", err)
	})

	// The last operation of the first migration fails. With transactional DDL,
	// nothing of it is left and the next run starts over. Without, its
	// tables are left, and the next run names them and changes nothing.
	t.Run("StoppedPartway", func(t *testing.T) {
		require.NoError(t, dropAll(ctx))
		app := prepareApp(t, noFolder, notesTable(64), emailpassword.New(emailpassword.Options{}))
		failing := ownBackend(d, db, app.Resolver)
		failing.Driver = lastStep{failing.Driver, addColumnOp("no_such_table", schema.Column{Name: "extra", Type: schema.ColTypeString, Length: 8, Nullable: true})}
		_, err := migration.Migrate(ctx, app.Migration, app.Declared(), failing, migration.RunOptions{Confirm: true})
		require.True(t, errs.IsCode(err, errs.CodeMigrationApplyFailed), "%v", err)

		if failing.Driver.AtomicityLevel() == migration.AtomicityFull {
			requireStatus(t, app, migration.StatusApplied)
			requireLiveMatches(t, ctx, app, ownBackend(d, db, app.Resolver))
			return
		}
		_, err = migrate(t, app, true)
		require.True(t, errs.IsCode(err, errs.CodeMigrationTablesWithoutLedger), "%v", err)
		assert.Contains(t, err.Error(), "users")
	})
}

// runsAtOnce starts several runs without a folder on one database, as the
// replicas of a service do, and checks that each of them ends well.
func runsAtOnce(t *testing.T, db *sql.DB, d backendDialect, dropAll func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	noFolder := migration.MigrationConfig{Path: migration.PathManaged, NoFolder: true}
	password := emailpassword.New(emailpassword.Options{})

	type outcome struct {
		res *migration.RunResult
		err error
	}
	start := func(app *engine.PreparedApp, wrap func(migration.SchemaDriver) migration.SchemaDriver, answers map[string]string) <-chan outcome {
		backend := ownBackend(d, db, app.Resolver)
		backend.Driver = wrap(backend.Driver)
		done := make(chan outcome, 1)
		go func() {
			res, err := migration.Migrate(ctx, app.Migration, app.Declared(), backend, migration.RunOptions{Confirm: true, Answers: answers})
			done <- outcome{res, err}
		}()
		return done
	}

	// No run applies before each of them has planned, so all but one lose.
	// In the second round, the winner uses up the answer they all have.
	t.Run("Race", func(t *testing.T) {
		require.NoError(t, dropAll(ctx))
		const runs = 5
		for _, round := range []struct {
			id      string
			notes   schema.Table
			answers map[string]string
		}{
			{"0001", notesTable(64), nil},
			{"0002", notesTable(32, pinned), map[string]string{"alter_column_notes_title": "Apply alter"}},
		} {
			app := prepareApp(t, noFolder, round.notes, password)
			var planned sync.WaitGroup
			planned.Add(runs)
			var all []<-chan outcome
			for range runs {
				all = append(all, start(app, func(s migration.SchemaDriver) migration.SchemaDriver {
					return &gatedDriver{SchemaDriver: s, beforeApply: func() { planned.Done(); planned.Wait() }}
				}, round.answers))
			}
			applied := 0
			for _, done := range all {
				o := <-done
				require.NoError(t, o.err, round.id)
				if o.res.Status == migration.StatusApplied {
					applied++
					require.Equal(t, round.id, o.res.Migration.ID)
				} else {
					require.Equal(t, migration.StatusNoChanges, o.res.Status)
				}
			}
			require.Equal(t, 1, applied, round.id)
			requireLiveMatches(t, ctx, app, ownBackend(d, db, app.Resolver))
		}
	})

	// The first run is halfway when the second one starts. On MySQL, the
	// second one sees tables without a ledger row.
	t.Run("OneStartsWhileAnotherIsHalfway", func(t *testing.T) {
		require.NoError(t, dropAll(ctx))
		app := prepareApp(t, noFolder, notesTable(64), password)
		gate := closeGate(t, ctx, db, "SELECT * FROM zz_gate")
		first := start(app, func(s migration.SchemaDriver) migration.SchemaDriver { return lastStep{s, gateStep} }, nil)

		probe := ownBackend(d, db, app.Resolver)
		require.Eventually(t, func() bool {
			if !migrationLockHeld(t, ctx, probe.Driver, app.Migration.TableName) {
				return false
			}
			exists, err := probe.Introspector.TableExists(ctx, "users")
			require.NoError(t, err)
			return exists || probe.Driver.AtomicityLevel() == migration.AtomicityFull
		}, 30*time.Second, 20*time.Millisecond, "the first run never got to the gate")

		arrived := make(chan struct{})
		var once sync.Once
		signal := func() { once.Do(func() { close(arrived) }) }
		second := start(app, func(s migration.SchemaDriver) migration.SchemaDriver {
			return &gatedDriver{SchemaDriver: s, beforeApply: signal, beforeWait: signal}
		}, nil)
		select {
		case <-arrived:
		case o := <-second:
			t.Fatalf("the second run didn't wait: %+v, %v", o.res, o.err)
		}
		gate()
		o := <-first
		require.NoError(t, o.err)
		require.Equal(t, migration.StatusApplied, o.res.Status)
		o = <-second
		require.NoError(t, o.err)
		require.Equal(t, migration.StatusNoChanges, o.res.Status)
		requireLiveMatches(t, ctx, app, ownBackend(d, db, app.Resolver))
	})
}

// gatedDriver calls beforeApply before its first ApplyMigration, and
// beforeWait before each WaitForMigration.
type gatedDriver struct {
	migration.SchemaDriver
	beforeApply, beforeWait func()
	applied                 bool
}

func (d *gatedDriver) ApplyMigration(ctx context.Context, req migration.MigrationRequest) error {
	if !d.applied {
		d.applied = true
		d.beforeApply()
	}
	return d.SchemaDriver.ApplyMigration(ctx, req)
}

func (d *gatedDriver) WaitForMigration(ctx context.Context, ledgerTable string) error {
	if d.beforeWait != nil {
		d.beforeWait()
	}
	return d.SchemaDriver.(migration.MigrationWaiter).WaitForMigration(ctx, ledgerTable)
}

// gateStep changes the table that closeGate holds, so a migration with it
// stops there, with its lock held.
var gateStep = addColumnOp("zz_gate", schema.Column{Name: "extra", Type: schema.ColTypeInteger, Nullable: true})

// closeGate creates the table zz_gate and holds it with hold, a statement of
// an open transaction that keeps others from changing the table. The returned
// function opens the gate. The table is dropped when the test ends.
func closeGate(t *testing.T, ctx context.Context, db *sql.DB, hold string) (open func()) {
	t.Helper()
	_, err := db.ExecContext(ctx, "CREATE TABLE zz_gate (id INT)")
	require.NoError(t, err)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		tx.Rollback()
		_, err := db.Exec("DROP TABLE IF EXISTS zz_gate")
		assert.NoError(t, err)
	})
	rows, err := tx.QueryContext(ctx, hold)
	require.NoError(t, err)
	require.NoError(t, rows.Close())
	return func() { require.NoError(t, tx.Rollback()) }
}

// migrationLockHeld reports whether a run holds the migration lock.
func migrationLockHeld(t *testing.T, ctx context.Context, driver migration.SchemaDriver, ledgerTable string) bool {
	t.Helper()
	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	err := driver.(migration.MigrationWaiter).WaitForMigration(short, ledgerTable)
	require.NoError(t, ctx.Err())
	return err != nil
}

// waitsForAMigration checks a driver's WaitForMigration: it waits while a
// migration is being applied, and returns at once when none is. hold is the
// statement for closeGate.
func waitsForAMigration(t *testing.T, db *sql.DB, driver migration.SchemaDriver, hold string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const ledger = "wait_ledger"
	require.NoError(t, driver.(migration.MigrationWaiter).WaitForMigration(ctx, ledger))

	open := closeGate(t, ctx, db, hold)
	applied := make(chan error, 1)
	go func() {
		applied <- driver.ApplyMigration(ctx, migration.MigrationRequest{
			Migration:   migration.Migration{ID: "0001", Up: []migration.SchemaOperation{gateStep}},
			LedgerEntry: migration.MigrationLedgerEntry{ID: "0001", AppliedAt: time.Now()},
			LedgerTable: ledger, SnapshotTable: ledger + "_snapshot",
			SnapshotUpdate: migration.SchemaSnapshot{Version: "0001", Tables: map[string]schema.Table{}},
		})
	}()
	require.Eventually(t, func() bool { return migrationLockHeld(t, ctx, driver, ledger) }, 30*time.Second, 20*time.Millisecond)
	require.False(t, migrationLockHeld(t, ctx, driver, "another_ledger"), "waited for the migration of another ledger")

	open()
	require.NoError(t, <-applied)
	require.NoError(t, driver.(migration.MigrationWaiter).WaitForMigration(ctx, ledger))
}

// lastStep adds step to the end of each migration it applies. The snapshot
// doesn't hold it.
type lastStep struct {
	migration.SchemaDriver
	step migration.SchemaOperation
}

func (d lastStep) ApplyMigration(ctx context.Context, req migration.MigrationRequest) error {
	req.Migration.Up = append(slices.Clone(req.Migration.Up), d.step)
	return d.SchemaDriver.ApplyMigration(ctx, req)
}

// mysqlScriptWentStale: the MySQL driver reads the live schema to render an
// index on a TEXT column, which needs a prefix length. When the column
// changes between generate and migrate, the operations render as other
// statements, so migrate writes the script again and applies nothing until
// it has been reviewed, then applies it on the next run.
func mysqlScriptWentStale(t *testing.T, db *sql.DB, dropAll func(context.Context) error) {
	ctx := context.Background()
	require.NoError(t, dropAll(ctx))

	declare := func(indexes ...schema.Index) migration.Declared {
		registry := schema.NewRegistry()
		require.NoError(t, registry.Declare(tableModel{name: "posts"}, schema.Table{
			Name: "posts",
			Columns: []schema.Column{
				{Name: "id", Type: schema.ColTypeString, Length: 36, PrimaryKey: true},
				{Name: "body", Type: schema.ColTypeText},
			},
			Indexes: indexes,
		}))
		require.NoError(t, registry.Freeze())
		return migration.Declared{Schemas: registry}
	}
	cfg := migration.NewMigrationConfig(migration.MigrationConfig{FolderPath: filepath.Join(t.TempDir(), "migrations"), Path: migration.PathManaged})
	declared := declare()
	resolver := migration.NewSchemaResolver()
	resolver.Freeze(migration.BuildSchemaResolverTable(declared.Schemas, cfg))
	backend := ownBackend(mysqlDialect, db, resolver)

	run := func(f func(context.Context, migration.MigrationConfig, migration.Declared, migration.Backend, migration.RunOptions) (*migration.RunResult, error)) *migration.RunResult {
		t.Helper()
		res, err := f(ctx, cfg, declared, backend, migration.RunOptions{Confirm: true})
		require.NoError(t, err)
		return res
	}
	run(migration.Generate)
	require.Equal(t, migration.StatusApplied, run(migration.Migrate).Status)

	declared = declare(schema.Index{Name: "idx_posts_body", Columns: []string{"body"}})
	res := run(migration.Generate)
	require.Equal(t, migration.StatusGenerated, res.Status, res.Message)
	next := res.Migration
	require.Contains(t, scriptOf(t, cfg, next), "(`body`(255))", "an index on a TEXT column covers a prefix")

	// Out of band, before migrate: the column is no longer TEXT.
	_, err := db.ExecContext(ctx, "ALTER TABLE `posts` MODIFY `body` VARCHAR(100) NOT NULL")
	require.NoError(t, err)

	res = run(migration.Migrate)
	require.Equal(t, migration.StatusAwaitingConfirmation, res.Status, res.Message)
	assert.Contains(t, res.Message, "has been written again and nothing was applied")
	assert.Contains(t, scriptOf(t, cfg, next), "(`body`)", "the script now holds the statement that will run")

	res = run(migration.Migrate)
	require.Equal(t, migration.StatusApplied, res.Status, res.Message)
	live, err := backend.Introspector.Introspect(ctx, "posts")
	require.NoError(t, err)
	var names []string
	for _, idx := range live.Schema.Indexes {
		names = append(names, idx.Name)
	}
	assert.Contains(t, names, "idx_posts_body")
}
