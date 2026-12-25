package migrations

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/migration"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/schema"
	"github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	"github.com/go-behemoth/behemoth/storage/adapters/sqlserver"
)

var sqliteDialect = backendDialect{
	newBackend: func(db *sql.DB, resolver behemoth.SchemaResolver) migration.Backend {
		driver := sqlite.NewSQLiteDriver(db, resolver)
		return migration.Backend{Introspector: driver, Renderer: driver, Driver: driver, DB: sqlite.NewSQLiteAdapter(db, resolver)}
	},
	quote: func(name string) string { return `"` + name + `"` },
	apply: execStatements,
}

var sqlserverDialect = backendDialect{
	newBackend: func(db *sql.DB, resolver behemoth.SchemaResolver) migration.Backend {
		driver := sqlserver.NewSQLServerDriver(db, resolver)
		return migration.Backend{Introspector: driver, Renderer: driver, Driver: driver, DB: sqlserver.NewSQLServerAdapter(db, resolver)}
	},
	quote: func(name string) string { return "[" + name + "]" },
	apply: execStatements,
}

// tagsTable is a second table of the application, next to notesTable.
var tagsTable = schema.Table{Name: "tags", Columns: []schema.Column{
	{Name: "id", Type: schema.ColTypeString, Length: 36, PrimaryKey: true},
	{Name: "label", Type: schema.ColTypeString, Length: 64, Unique: true},
}}

// release is a version of an application: its tables, and the answers to the
// questions that its migration raises.
type release struct {
	tables  []schema.Table
	answers map[string]string
}

// folderReleases are the releases of an application. Every one after the
// first has one more migration.
func folderReleases() []release {
	color := func(length int, value string) schema.Column {
		return schema.Column{Name: "color", Type: schema.ColTypeString, Length: length, Default: value}
	}
	byColor := schema.Index{Name: "idx_notes_color", Columns: []string{"color"}}
	colored, unpinned := notesTable(32, pinned, color(16, "red")), notesTable(32, color(24, "blue"))
	colored.Indexes = append(colored.Indexes, byColor)
	unpinned.Indexes = append(unpinned.Indexes, byColor)
	return []release{
		{tables: []schema.Table{notesTable(64)}},
		{tables: []schema.Table{notesTable(32, pinned)}, answers: map[string]string{"alter_column_notes_title": "Apply alter"}},
		{tables: []schema.Table{notesTable(32, pinned), tagsTable}},
		{tables: []schema.Table{colored, tagsTable}},
		// Drops a column that has a default, and alters another one.
		{tables: []schema.Table{unpinned, tagsTable}, answers: map[string]string{"drop_column_notes_pinned": "Drop column pinned"}},
	}
}

// oneFolderForSeveralDatabases generates the migrations of an application
// against one database, and applies the same folder to others: a new one, one
// that is several releases behind, and one whose tables another tool made.
// dropAll makes db the next one.
func oneFolderForSeveralDatabases(t *testing.T, db *sql.DB, d backendDialect, dropAll func(context.Context) error) {
	ctx := context.Background()
	releases := folderReleases()
	prepare := func(t *testing.T, dir string, path migration.MigrationPath, tables []schema.Table) *engine.PreparedApp {
		t.Helper()
		app, err := engine.Prepare([]core.Plugin{emailpassword.New(emailpassword.Options{})}, engine.PrepareConfig{
			Migration: migration.MigrationConfig{FolderPath: dir, Path: path},
			Schema: func(reg schema.Registry) error {
				for _, table := range tables {
					if err := reg.Declare(tableModel{name: table.Name}, table); err != nil {
						return err
					}
				}
				return nil
			},
		})
		require.NoError(t, err)
		return app
	}
	migrate := func(app *engine.PreparedApp, confirm bool) (*migration.RunResult, error) {
		return migration.Migrate(ctx, app.Migration, app.Declared(), ownBackend(d, db, app.Resolver), migration.RunOptions{Confirm: confirm})
	}
	applied := func(t *testing.T, app *engine.PreparedApp, want ...string) {
		t.Helper()
		res, err := migrate(app, true)
		require.NoError(t, err)
		require.Equal(t, migration.StatusApplied, res.Status, res.Message)
		require.Equal(t, want, migrationIDs(res.Applied), res.Message)
	}
	// build generates and applies a migration for each release in dir.
	build := func(t *testing.T, dir string) (latest *engine.PreparedApp) {
		t.Helper()
		for _, r := range releases {
			latest = prepare(t, dir, migration.PathManaged, r.tables)
			answers := migration.NewFilePresenter(migration.DraftPath(latest.Migration))
			answers.Given = r.answers
			res, err := migration.Generate(ctx, latest.Migration, latest.Declared(), ownBackend(d, db, latest.Resolver), migration.RunOptions{Confirm: true, Presenter: answers})
			require.NoError(t, err)
			require.Equal(t, migration.StatusGenerated, res.Status, res.Message)
			applied(t, latest, res.Migration.ID)
		}
		return latest
	}
	// upToDate checks that the database matches the latest release, and that
	// no run changed the folder.
	upToDate := func(t *testing.T, app *engine.PreparedApp, files map[string]string) {
		t.Helper()
		requireLiveMatches(t, ctx, app, ownBackend(d, db, app.Resolver))
		res, err := migration.Generate(ctx, app.Migration, app.Declared(), ownBackend(d, db, app.Resolver), migration.RunOptions{Confirm: true})
		require.NoError(t, err)
		require.Equal(t, migration.StatusNoChanges, res.Status, "%s\noperations: %s", res.Message, operations(res.Migration))
		require.Equal(t, files, migrationFiles(t, app.Migration.FolderPath))
	}

	t.Run("NewDatabaseAndOneThatIsBehind", func(t *testing.T) {
		require.NoError(t, dropAll(ctx))
		dir := filepath.Join(t.TempDir(), "migrations")
		app := build(t, dir)
		files := migrationFiles(t, dir)

		require.NoError(t, dropAll(ctx))
		res, err := migrate(app, false)
		require.NoError(t, err)
		require.Equal(t, migration.StatusAwaitingConfirmation, res.Status, res.Message)
		require.Equal(t, []string{"0001", "0002", "0003", "0004", "0005"}, migrationIDs(res.Waiting))
		applied(t, app, "0001", "0002", "0003", "0004", "0005")
		upToDate(t, app, files)

		// A database that skipped releases, with a table in the way of the
		// second migration that it lacks. The first one stays, and the next
		// run goes on after it.
		require.NoError(t, dropAll(ctx))
		restore := setAside(t, dir, "0002", "0003", "0004", "0005")
		applied(t, app, "0001")
		restore()
		_, err = db.ExecContext(ctx, "CREATE TABLE "+d.quote("tags")+" (id INT)")
		require.NoError(t, err)
		_, err = migrate(app, true)
		require.True(t, errs.IsCode(err, errs.CodeMigrationApplyFailed), "%v", err)
		require.ErrorContains(t, err, "migration 0003: ")
		require.ErrorContains(t, err, "this run applied 0002 before that")
		requireColumnLength(t, ctx, ownBackend(d, db, app.Resolver), "notes", "title", 32)
		_, err = db.ExecContext(ctx, "DROP TABLE "+d.quote("tags"))
		require.NoError(t, err)
		applied(t, app, "0003", "0004", "0005")
		upToDate(t, app, files)

		// Tables that no migration is recorded for.
		require.NoError(t, dropAll(ctx))
		_, err = db.ExecContext(ctx, "CREATE TABLE "+d.quote("tags")+" (id INT)")
		require.NoError(t, err)
		_, err = migrate(app, true)
		require.True(t, errs.IsCode(err, errs.CodeMigrationUnappliedNoLedger), "%v", err)
		require.ErrorContains(t, err, "create: tags.")
		exists, err := ownBackend(d, db, app.Resolver).Introspector.TableExists(ctx, "users")
		require.NoError(t, err)
		require.False(t, exists, "the refused run created a table")
	})

	// The first run on a database fails. MySQL has the ledger's table by
	// then, without a row in it.
	t.Run("AfterAFirstRunThatFailed", func(t *testing.T) {
		require.NoError(t, dropAll(ctx))
		dir := filepath.Join(t.TempDir(), "migrations")
		app := build(t, dir)
		files := migrationFiles(t, dir)

		require.NoError(t, dropAll(ctx))
		backend := ownBackend(d, db, app.Resolver)
		backend.Driver = lastStep{backend.Driver, migration.SchemaOperation{ID: "broken", Kind: migration.OpDropTable, Table: "no_such_table"}}
		_, err := migration.Migrate(ctx, app.Migration, app.Declared(), backend, migration.RunOptions{Confirm: true})
		require.True(t, errs.IsCode(err, errs.CodeMigrationApplyFailed), "%v", err)
		if backend.Driver.AtomicityLevel() != migration.AtomicityFull {
			_, err = migrate(app, true)
			require.True(t, errs.IsCode(err, errs.CodeMigrationUnappliedNoLedger), "%v", err)
			require.ErrorContains(t, err, "users")
			require.NoError(t, dropAll(ctx)) // the repair that the API docs describe
		}
		applied(t, app, "0001", "0002", "0003", "0004", "0005")
		upToDate(t, app, files)
	})

	t.Run("Baseline", func(t *testing.T) {
		require.NoError(t, dropAll(ctx))
		// otherTool returns the script with which another tool makes tables.
		// The database has to be empty.
		otherTool := func(tables ...schema.Table) string {
			app := prepare(t, filepath.Join(t.TempDir(), "scripts"), migration.PathGenerateOnly, tables)
			res, err := migration.Generate(ctx, app.Migration, app.Declared(), ownBackend(d, db, app.Resolver), migration.RunOptions{Confirm: true})
			require.NoError(t, err)
			return scriptOf(t, app.Migration, res.Migration)
		}
		script, longerTitle := otherTool(releases[0].tables...), otherTool(notesTable(65))
		require.NoError(t, d.apply(ctx, db, script))

		dir := filepath.Join(t.TempDir(), "migrations")
		app := build(t, dir)
		files := migrationFiles(t, dir)
		require.Contains(t, files, "0000_baseline.json")

		require.NoError(t, dropAll(ctx))
		_, err := migrate(app, true)
		require.True(t, errs.IsCode(err, errs.CodeMigrationBaselineMismatch), "%v", err)
		require.ErrorContains(t, err, "notes")

		require.NoError(t, d.apply(ctx, db, script))
		applied(t, app, "0000", "0001", "0002", "0003", "0004")
		upToDate(t, app, files)

		require.NoError(t, dropAll(ctx))
		require.NoError(t, d.apply(ctx, db, longerTitle))
		_, err = migrate(app, true)
		require.True(t, errs.IsCode(err, errs.CodeMigrationBaselineMismatch), "%v", err)
		require.ErrorContains(t, err, "differ from what baseline 0000 records: notes.")
	})

	// A column that may be renamed is kept instead, and the declared one is
	// added next to it with its index. The next run asks about the old one
	// once. The table's names need no quotes: SQLite reads a quoted name that
	// no column has as a string.
	t.Run("ColumnKeptNextToItsReplacement", func(t *testing.T) {
		require.NoError(t, dropAll(ctx))
		dir := filepath.Join(t.TempDir(), "migrations")
		exec := func(query string) {
			t.Helper()
			_, err := db.ExecContext(ctx, query)
			require.NoError(t, err, query)
		}
		run := func(name string, want migration.RunStatus, answers map[string]string) *migration.RunResult {
			t.Helper()
			app := prepare(t, dir, migration.PathManaged, []schema.Table{{
				Name: "badges",
				Columns: []schema.Column{
					{Name: "id", Type: schema.ColTypeString, Length: 36, PrimaryKey: true},
					{Name: name, Type: schema.ColTypeString, Length: 40, Nullable: true},
				},
				Indexes: []schema.Index{{Name: "idx_badges_" + name, Columns: []string{name}}},
			}})
			file := migration.NewFilePresenter(migration.DraftPath(app.Migration))
			file.Given = answers
			res, err := migration.Generate(ctx, app.Migration, app.Declared(), ownBackend(d, db, app.Resolver), migration.RunOptions{Confirm: true, Presenter: file})
			require.NoError(t, err)
			require.Equal(t, want, res.Status, "%s\noperations: %s", res.Message, operations(res.Migration))
			if want == migration.StatusGenerated {
				applied(t, app, res.Migration.ID)
			}
			return res
		}
		run("nick", migration.StatusGenerated, nil)
		exec("INSERT INTO badges (id, nick) VALUES ('b1', 'ada')")

		res := run("handle", migration.StatusGenerated, map[string]string{"rename_column_badges_nick_to_handle": "Keep nick, add handle"})
		require.Contains(t, operations(res.Migration), "add_index_badges_idx_badges_handle")
		exec("UPDATE badges SET handle = 'lovelace'")
		var nick, handle string
		require.NoError(t, db.QueryRowContext(ctx, "SELECT nick, handle FROM badges").Scan(&nick, &handle))
		require.Equal(t, "ada lovelace", nick+" "+handle)

		run("handle", migration.StatusNoChanges, map[string]string{"drop_column_badges_nick": "Leave as-is"})
		run("handle", migration.StatusNoChanges, nil)
	})

	// The key of a table with rows and a table that refers to it: a rename
	// keeps both. Every other change of the key is refused, before a file is
	// written. A new table takes the rows instead.
	t.Run("PrimaryKey", func(t *testing.T) {
		require.NoError(t, dropAll(ctx))
		dir := filepath.Join(t.TempDir(), "migrations")
		exec := func(query string) {
			t.Helper()
			_, err := db.ExecContext(ctx, query)
			require.NoError(t, err, query)
		}
		key := func(name string) schema.Column {
			return schema.Column{Name: name, Type: schema.ColTypeString, Length: 36, PrimaryKey: true}
		}
		number := schema.Column{Name: "badge_no", Type: schema.ColTypeInteger, PrimaryKey: true}
		code := schema.Column{Name: "code", Type: schema.ColTypeString, Length: 20}
		badges := func(columns ...schema.Column) schema.Table {
			return schema.Table{Name: "badges", Columns: columns}
		}
		holders := func(ref string) schema.Table {
			return schema.Table{Name: "holders",
				Columns:     []schema.Column{key("id"), {Name: "badge", Type: schema.ColTypeString, Length: 36}},
				ForeignKeys: []schema.ForeignKey{{Name: "fk_holders_badge", Columns: []string{"badge"}, RefTable: "badges", RefColumns: []string{ref}, OnDelete: schema.FKCascade}},
			}
		}
		generate := func(answers map[string]string, tables ...schema.Table) (*engine.PreparedApp, *migration.RunResult, error) {
			app := prepare(t, dir, migration.PathManaged, tables)
			file := migration.NewFilePresenter(migration.DraftPath(app.Migration))
			file.Given = answers
			res, err := migration.Generate(ctx, app.Migration, app.Declared(), ownBackend(d, db, app.Resolver), migration.RunOptions{Confirm: true, Presenter: file})
			return app, res, err
		}
		step := func(answers map[string]string, tables ...schema.Table) {
			t.Helper()
			app, res, err := generate(answers, tables...)
			require.NoError(t, err)
			require.Equal(t, migration.StatusGenerated, res.Status, res.Message)
			applied(t, app, res.Migration.ID)
			requireLiveMatches(t, ctx, app, ownBackend(d, db, app.Resolver))
		}
		step(nil, badges(key("id"), code), holders("id"))
		exec("INSERT INTO badges (id, code) VALUES ('b1', 'gold')")
		exec("INSERT INTO holders (id, badge) VALUES ('h1', 'b1')")

		step(map[string]string{"rename_column_badges_id_to_badge_id": "Rename id -> badge_id"}, badges(key("badge_id"), code), holders("badge_id"))
		var got string
		require.NoError(t, db.QueryRowContext(ctx, "SELECT badges.code FROM badges JOIN holders ON holders.badge = badges.badge_id").Scan(&got))
		require.Equal(t, "gold", got)

		files := migrationFiles(t, dir)
		moved, plain := code, key("badge_id")
		moved.PrimaryKey, plain.PrimaryKey = true, false
		for name, table := range map[string]schema.Table{
			"another type":                badges(number, code),
			"moved to an existing column": badges(plain, moved),
			"extended":                    badges(key("badge_id"), moved),
		} {
			_, _, err := generate(nil, table, holders("badge_id"))
			require.True(t, errs.IsCode(err, errs.CodeMigrationPrimaryKeyChange), "%s: %v", name, err)
			require.Equal(t, files, migrationFiles(t, dir), name)
		}

		step(nil, badges(key("badge_id"), code), holders("badge_id"), schema.Table{Name: "numbered_badges", Columns: []schema.Column{number, code}})
		exec("INSERT INTO numbered_badges (badge_no, code) SELECT 1, code FROM badges")
		require.NoError(t, db.QueryRowContext(ctx, "SELECT code FROM numbered_badges WHERE badge_no = 1").Scan(&got))
		require.Equal(t, "gold", got)
	})

	// A foreign key declared without OnDelete is created as FKRestrict, and
	// matches when it is read back. Declaring FKRestrict afterwards plans
	// nothing, and declaring another action replaces the key.
	t.Run("ForeignKeyWithoutOnDelete", func(t *testing.T) {
		require.NoError(t, dropAll(ctx))
		dir := filepath.Join(t.TempDir(), "migrations")
		generate := func(action schema.ForeignKeyAction) (*engine.PreparedApp, *migration.RunResult) {
			t.Helper()
			id := schema.Column{Name: "id", Type: schema.ColTypeString, Length: 36, PrimaryKey: true}
			app := prepare(t, dir, migration.PathManaged, []schema.Table{
				{Name: "badges", Columns: []schema.Column{id}},
				{Name: "holders", Columns: []schema.Column{id, {Name: "badge", Type: schema.ColTypeString, Length: 36}},
					ForeignKeys: []schema.ForeignKey{{Name: "fk_holders_badge", Columns: []string{"badge"}, RefTable: "badges", RefColumns: []string{"id"}, OnDelete: action}}},
			})
			res, err := migration.Generate(ctx, app.Migration, app.Declared(), ownBackend(d, db, app.Resolver), migration.RunOptions{Confirm: true})
			require.NoError(t, err)
			return app, res
		}
		app, res := generate("")
		applied(t, app, res.Migration.ID)
		requireLiveMatches(t, ctx, app, ownBackend(d, db, app.Resolver))

		app, res = generate(schema.FKRestrict)
		require.Equal(t, migration.StatusNoChanges, res.Status, "operations: %s", operations(res.Migration))
		requireLiveMatches(t, ctx, app, ownBackend(d, db, app.Resolver))

		app, res = generate(schema.FKCascade)
		require.Equal(t, migration.StatusGenerated, res.Status, res.Message)
		applied(t, app, res.Migration.ID)
		requireLiveMatches(t, ctx, app, ownBackend(d, db, app.Resolver))
	})
}

// foldersAtOnce starts several runs with one folder on a new database, as the
// replicas of an application do. Each migration is applied once, by any of
// them, and every run ends well.
func foldersAtOnce(t *testing.T, db *sql.DB, d backendDialect, dropAll func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	require.NoError(t, dropAll(ctx))
	dir := filepath.Join(t.TempDir(), "migrations")
	app := prepareNotesApp(t, dir, migration.PathManaged, notesTable(64))
	for _, notes := range []schema.Table{notesTable(64), notesTable(64, pinned), notesTable(64, pinned, schema.Column{Name: "color", Type: schema.ColTypeString, Length: 16, Nullable: true})} {
		app = prepareNotesApp(t, dir, migration.PathManaged, notes)
		opts := migration.RunOptions{Confirm: true}
		_, err := migration.Generate(ctx, app.Migration, app.Declared(), ownBackend(d, db, app.Resolver), opts)
		require.NoError(t, err)
		_, err = migration.Migrate(ctx, app.Migration, app.Declared(), ownBackend(d, db, app.Resolver), opts)
		require.NoError(t, err)
	}
	files := migrationFiles(t, dir)

	for round := range 3 {
		require.NoError(t, dropAll(ctx))
		type outcome struct {
			ids []string
			err error
		}
		const runs = 4
		done := make(chan outcome, runs)
		for range runs {
			go func() {
				res, err := migration.Migrate(ctx, app.Migration, app.Declared(), ownBackend(d, db, app.Resolver), migration.RunOptions{Confirm: true})
				if err != nil {
					done <- outcome{err: err}
					return
				}
				done <- outcome{ids: migrationIDs(res.Applied)}
			}()
		}
		var all []string
		for range runs {
			o := <-done
			require.NoError(t, o.err, "round %d", round)
			all = append(all, o.ids...)
		}
		require.ElementsMatch(t, []string{"0001", "0002", "0003"}, all, "round %d", round)
		requireLiveMatches(t, ctx, app, ownBackend(d, db, app.Resolver))
		require.Equal(t, files, migrationFiles(t, dir))
	}
}

func migrationIDs(migrations []migration.Migration) []string {
	var ids []string
	for _, m := range migrations {
		ids = append(ids, m.ID)
	}
	return ids
}

// migrationFiles returns the content of the migrations and scripts in dir, by
// file name.
func migrationFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	files := map[string]string{}
	for _, e := range entries {
		if e.Name() == "draft.json" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		require.NoError(t, err)
		files[e.Name()] = string(b)
	}
	return files
}

// setAside takes the files of the migrations ids out of dir until the
// function it returns is called.
func setAside(t *testing.T, dir string, ids ...string) (restore func()) {
	t.Helper()
	aside := t.TempDir()
	move := func(from, to string) {
		for _, id := range ids {
			names, err := filepath.Glob(filepath.Join(from, id+"_*"))
			require.NoError(t, err)
			require.NotEmpty(t, names, fmt.Sprintf("no file of %s in %s", id, from))
			for _, name := range names {
				require.NoError(t, os.Rename(name, filepath.Join(to, filepath.Base(name))))
			}
		}
	}
	move(dir, aside)
	return func() { move(aside, dir) }
}
