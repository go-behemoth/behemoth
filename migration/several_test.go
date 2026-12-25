package migration

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/schema"
)

// The tests below give one migration folder to several databases. A database
// can then lack more than one of its migrations.

var locale = schema.Column{Name: "locale", Type: schema.ColTypeString, Length: 8, Nullable: true}

// folderOf returns the run of an application whose folder has a migration
// for each of versions, all of them applied to live. Each version is the
// tables that the application declared at the time.
func folderOf(t *testing.T, live *memoryDatabase, versions ...[]schema.Table) managedRun {
	t.Helper()
	r := newManagedRun(t, live)
	for _, tables := range versions {
		r.declared = Declared{Schemas: declaredRegistry(t, tables...)}
		if res := r.generate(true); res.Status != StatusGenerated {
			t.Fatalf("generate: status = %s, %s", res.Status, res.Message)
		}
		if res := r.migrate(true); res.Status != StatusApplied {
			t.Fatalf("migrate: status = %s, %s", res.Status, res.Message)
		}
	}
	return r
}

// threeVersions is an application that adds a column in its second version,
// and a table and a column in its third.
var threeVersions = [][]schema.Table{
	{runUsers},
	{withColumns(runUsers, nickname)},
	{withColumns(runUsers, nickname, locale), planAuthors},
}

// on returns r for another database, with the same folder.
func (r managedRun) on(db *memoryDatabase) managedRun {
	r.db = db
	return r
}

// hide removes the files of the migrations ids from r's folder until the
// function it returns is called.
func (r managedRun) hide(ids ...string) (restore func()) {
	r.t.Helper()
	aside := r.t.TempDir()
	move := func(from, to string) {
		entries, err := os.ReadDir(from)
		if err != nil {
			r.t.Fatal(err)
		}
		for _, e := range entries {
			if id, _, _ := strings.Cut(e.Name(), "_"); slices.Contains(ids, id) {
				if err := os.Rename(filepath.Join(from, e.Name()), filepath.Join(to, e.Name())); err != nil {
					r.t.Fatal(err)
				}
			}
		}
	}
	move(r.cfg.FolderPath, aside)
	return func() { move(aside, r.cfg.FolderPath) }
}

// refused fails the test unless Migrate and Generate both return an error of
// the given code that contains each of texts, and apply nothing.
func (r managedRun) refused(code string, texts ...string) {
	r.t.Helper()
	before := len(r.db.applied) + len(r.db.recorded)
	for name, call := range map[string]func(context.Context, MigrationConfig, Declared, Backend, RunOptions) (*RunResult, error){
		"Generate": Generate, "Migrate": Migrate,
	} {
		_, err := call(context.Background(), r.cfg, r.declared, r.db.backend(), RunOptions{Confirm: true})
		if !errs.IsCode(err, code) || len(r.db.applied)+len(r.db.recorded) != before {
			r.t.Errorf("%s: err = %v, applied = %v; want the code %s and nothing applied", name, err, r.db.applied, code)
			continue
		}
		for _, text := range texts {
			if !strings.Contains(err.Error(), text) {
				r.t.Errorf("%s: err = %v, want it to contain %q", name, err, text)
			}
		}
	}
}

func idsOf(migrations []Migration) []string {
	ids := []string{}
	for _, m := range migrations {
		ids = append(ids, m.ID)
	}
	return ids
}

func folderContent(t *testing.T, dir string) map[string]string {
	t.Helper()
	content := map[string]string{}
	for _, name := range migrationFiles(t, dir) {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		content[name] = string(b)
	}
	return content
}

// One run brings a new database, or one that lacks some of the migrations,
// up to date, and leaves the folder as it was.
func TestManagedAppliesEveryWaitingMigration(t *testing.T) {
	first := newMemoryDatabase()
	r := folderOf(t, first, threeVersions...)
	files := folderContent(t, r.cfg.FolderPath)

	for name, tc := range map[string]struct {
		has  []string // applied before the run
		want []string
		says string
	}{
		"a new database": {nil, []string{"0001", "0002", "0003"}, "3 migrations"},
		"two behind":     {[]string{"0001"}, []string{"0002", "0003"}, "2 migrations"},
		"one behind":     {[]string{"0001", "0002"}, []string{"0003"}, "Migration 0003"},
	} {
		t.Run(name, func(t *testing.T) {
			db := newMemoryDatabase()
			r := r.on(db)
			r.t = t
			if len(tc.has) > 0 {
				restore := r.hide(tc.want...)
				r.migrate(true)
				restore()
			}

			// generate writes nothing on a database that isn't up to date.
			if res := r.generate(true); res.Status != StatusAwaitingConfirmation || !slices.Equal(idsOf(res.Waiting), tc.want) || res.Migration.ID != tc.want[0] {
				t.Errorf("generate: status = %s, waiting = %v; want it to wait for %v", res.Status, idsOf(res.Waiting), tc.want)
			}
			res := r.migrate(false)
			if res.Status != StatusAwaitingConfirmation || !slices.Equal(idsOf(res.Waiting), tc.want) || res.Migration.ID != tc.want[0] || len(res.Applied) != 0 ||
				!strings.HasPrefix(res.Message, tc.says) || !strings.Contains(res.Message, strings.Join(tc.want, ", ")) || len(db.applied) != len(tc.has) {
				t.Fatalf("migrate: status = %s, waiting = %v, message = %q, applied = %v; want %v shown and nothing applied", res.Status, idsOf(res.Waiting), res.Message, db.applied, tc.want)
			}
			res = r.migrate(true)
			if res.Status != StatusApplied || !slices.Equal(idsOf(res.Applied), tc.want) || res.Migration.ID != "0003" || len(res.Waiting) != 0 || !strings.HasPrefix(res.Message, tc.says) {
				t.Fatalf("migrate, confirmed: status = %s, applied = %v, message = %q; want %v applied", res.Status, idsOf(res.Applied), res.Message, tc.want)
			}

			if !slices.Equal(db.applied, []string{"0001", "0002", "0003"}) || len(db.live[runUsers.Name].Columns) != 4 || !slices.Equal(slices.Sorted(maps.Keys(db.live)), slices.Sorted(maps.Keys(first.live))) {
				t.Errorf("applied = %v, tables = %v; want the tables of the first database", db.applied, db.live)
			}
			if res := r.migrate(true); res.Status != StatusNoChanges || len(res.Applied) != 0 {
				t.Errorf("migrate again: status = %s, applied = %v", res.Status, idsOf(res.Applied))
			}
			if res := r.generate(true); res.Status != StatusNoChanges {
				t.Errorf("generate afterwards: status = %s, want the database to match the declaration", res.Status)
			}
			if got := folderContent(t, r.cfg.FolderPath); !maps.Equal(got, files) {
				t.Errorf("the run changed the folder: %v", slices.Sorted(maps.Keys(got)))
			}
		})
	}
}

// A script that is on disk isn't written again: where the migrations are
// deployed, the folder can be read-only.
func TestManagedLeavesTheScriptsAlone(t *testing.T) {
	r := folderOf(t, newMemoryDatabase(), threeVersions...)
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, name := range migrationFiles(t, r.cfg.FolderPath) {
		if err := os.Chtimes(filepath.Join(r.cfg.FolderPath, name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	r.on(newMemoryDatabase()).migrate(true)
	for _, name := range migrationFiles(t, r.cfg.FolderPath) {
		if info, err := os.Stat(filepath.Join(r.cfg.FolderPath, name)); err != nil || !info.ModTime().Equal(old) {
			t.Errorf("%s was written again (%v)", name, err)
		}
	}
}

// Without a recorded migration, nothing says which files somebody ran by
// hand. A table that the files create is refused, before the first migration
// changes anything.
func TestManagedRefusesTablesWithoutARecord(t *testing.T) {
	r := folderOf(t, newMemoryDatabase(), threeVersions...)
	r.on(newMemoryDatabase(runUsers)).refused(errs.CodeMigrationUnappliedNoLedger, "create: users.")
	r.on(newMemoryDatabase(planAuthors)).refused(errs.CodeMigrationUnappliedNoLedger, "create: authors.")
	r.on(newMemoryDatabase(planAuthors, runUsers)).refused(errs.CodeMigrationUnappliedNoLedger, "create: authors, users.")

	// A table that no file creates is accepted.
	db := newMemoryDatabase(schema.Table{Name: "invoices"})
	// The memory renderer writes the names of the live tables, so the
	// scripts would differ.
	for _, name := range migrationFiles(t, r.cfg.FolderPath) {
		if strings.HasSuffix(name, ".sql") {
			if err := os.Remove(filepath.Join(r.cfg.FolderPath, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if res := r.on(db).migrate(true); res.Status != StatusApplied || len(res.Applied) != 3 {
		t.Errorf("next to another table: status = %s, applied = %v", res.Status, idsOf(res.Applied))
	}
}

// A custom migration can replace a table: it drops it, and creates it again.
func TestManagedReplacesATable(t *testing.T) {
	db := newMemoryDatabase(schema.Table{Name: "legacy"})
	r := newManagedRun(t, db, runUsers)
	r.cfg = NewMigrationConfig(r.cfg)
	if err := EnsureMigrationFolder(r.cfg); err != nil {
		t.Fatal(err)
	}
	legacy := schema.Table{Name: "legacy", Columns: runUsers.Columns}
	if err := writeMigrationFile(r.cfg, Migration{ID: "0001", Name: "replace", Up: []SchemaOperation{
		{ID: "drop", Kind: OpDropTable, Table: "legacy", Confirmed: true},
		{ID: "create", Kind: OpCreateTable, Table: "legacy", NewTable: &legacy, Confirmed: true},
	}}); err != nil {
		t.Fatal(err)
	}
	if res := r.migrate(true); res.Status != StatusApplied || len(db.live["legacy"].Columns) != 2 {
		t.Errorf("status = %s, legacy = %+v; want the table replaced", res.Status, db.live["legacy"])
	}
}

// Two branches that each generate the next migration give it the same
// number, and git merges both files.
func TestManagedRefusesTwoFilesWithOneNumber(t *testing.T) {
	db := newMemoryDatabase()
	r := folderOf(t, db, threeVersions[0])
	r.declared = Declared{Schemas: declaredRegistry(t, withColumns(runUsers, nickname))}
	r.generate(true)
	restore := r.hide("0002")
	r.declared = Declared{Schemas: declaredRegistry(t, withColumns(runUsers, locale))}
	r.generate(true)
	restore()

	r.declared = Declared{Schemas: declaredRegistry(t, withColumns(runUsers, nickname, locale))}
	r.refused(errs.CodeMigrationDuplicateNumber, "0002_add_column_users_locale.json and 0002_add_column_users_nickname.json both hold migration 0002")

	// The fix that the error describes.
	for _, ext := range []string{".json", ".sql"} {
		if err := os.Remove(filepath.Join(r.cfg.FolderPath, "0002_add_column_users_nickname"+ext)); err != nil {
			t.Fatal(err)
		}
	}
	r.migrate(true)
	if res := r.generate(true); res.Status != StatusGenerated || res.Migration.ID != "0003" {
		t.Fatalf("generate: status = %s, migration = %+v; want 0003 for the change that is missing", res.Status, res.Migration)
	}
	r.migrate(true)
	if len(db.live[runUsers.Name].Columns) != 4 {
		t.Errorf("columns = %+v, want those of both branches", db.live[runUsers.Name].Columns)
	}
}

// Each migration was made for the tables that the ones before it leave, so
// the applied ones have to be the first ones in the folder.
func TestManagedRefusesAnotherHistory(t *testing.T) {
	r := folderOf(t, newMemoryDatabase(), threeVersions...)
	recorded := func(ids ...string) *memoryDatabase {
		db := newMemoryDatabase(runUsers)
		for _, id := range ids {
			db.ledger = append(db.ledger, MigrationLedgerEntry{ID: id})
		}
		db.snapshot = &SchemaSnapshot{Version: ids[len(ids)-1], Tables: map[string]schema.Table{runUsers.Name: runUsers}}
		return db
	}

	r.on(recorded("0001", "0003")).refused(errs.CodeMigrationHistoryMismatch, "migration 0002 is not applied", "but 0003, which comes after it, is")
	r.on(recorded("0002")).refused(errs.CodeMigrationHistoryMismatch, "migration 0001 is not applied")

	restore := r.hide("0002")
	r.on(recorded("0001", "0002")).refused(errs.CodeMigrationHistoryMismatch, "migration 0002 is applied to this database and has no file")
	restore()

	// The folder of an older release, on a database that a newer one
	// migrated.
	restore = r.hide("0003")
	if res := r.on(recorded("0001", "0002", "0003")).migrate(true); res.Status != StatusNoChanges {
		t.Errorf("an older folder: status = %s, want %s", res.Status, StatusNoChanges)
	}
	restore()

	// The oldest files are gone, and the database has them.
	r.hide("0001")
	db := recorded("0001", "0002")
	db.snapshot.Tables[runUsers.Name] = withColumns(runUsers, nickname)
	db.live[runUsers.Name] = withColumns(runUsers, nickname)
	if res := r.on(db).migrate(true); res.Status != StatusApplied || !slices.Equal(idsOf(res.Applied), []string{"0003"}) {
		t.Errorf("without the oldest file: status = %s, applied = %v; want 0003 applied", res.Status, idsOf(res.Applied))
	}
}

// A baseline is recorded where its tables exist as it describes them, and
// the migrations after it are applied in the same run.
func TestManagedBaselineWithLaterMigrations(t *testing.T) {
	first := newMemoryDatabase(runUsers)
	r := folderOf(t, first, threeVersions...)
	if want := []string{"0000", "0001", "0002"}; !slices.Equal(idsOf(mustRead(t, r.cfg)), want) {
		t.Fatalf("folder = %v, want %v", idsOf(mustRead(t, r.cfg)), want)
	}

	db := newMemoryDatabase(runUsers)
	r = r.on(db)
	if res := r.generate(true); res.Status != StatusAwaitingConfirmation || len(res.Waiting) != 3 {
		t.Errorf("generate: status = %s, waiting = %v; want it to wait, and the baseline to stay", res.Status, idsOf(res.Waiting))
	}
	if res := r.migrate(false); res.Status != StatusAwaitingConfirmation || len(res.Waiting) != 3 || !strings.Contains(res.Message, "record the baseline 0000 and apply the others") {
		t.Errorf("migrate: status = %s, message = %q", res.Status, res.Message)
	}
	res := r.migrate(true)
	if res.Status != StatusApplied || !slices.Equal(db.recorded, []string{"0000"}) || !slices.Equal(db.applied, []string{"0001", "0002"}) ||
		res.Message != "Baseline migration 0000 recorded. 2 migrations applied: 0001, 0002." {
		t.Fatalf("migrate, confirmed: status = %s, message = %q, recorded = %v, applied = %v", res.Status, res.Message, db.recorded, db.applied)
	}
	if res := r.generate(true); res.Status != StatusNoChanges {
		t.Errorf("generate afterwards: status = %s, want the database to match", res.Status)
	}

	// Another tool creates the tables of the baseline. Where it hasn't, or
	// has made others, the later migrations don't fit.
	files := folderContent(t, r.cfg.FolderPath)
	for name, tc := range map[string]struct {
		db   *memoryDatabase
		says string
	}{
		"no table":        {newMemoryDatabase(), "doesn't have: users."},
		"another column":  {newMemoryDatabase(withColumns(runUsers, locale)), "differ from what baseline 0000 records: users."},
		"a column less":   {newMemoryDatabase(schema.Table{Name: "users", Columns: runUsers.Columns[:1]}), "differ from what baseline 0000 records: users."},
		"a longer column": {newMemoryDatabase(schema.Table{Name: "users", Columns: []schema.Column{runUsers.Columns[0], {Name: "email", Type: schema.ColTypeString, Length: 300}}}), "records: users."},
	} {
		_, err := Migrate(context.Background(), r.cfg, r.declared, tc.db.backend(), RunOptions{Confirm: true})
		if !errs.IsCode(err, errs.CodeMigrationBaselineMismatch) || !strings.Contains(err.Error(), tc.says) || len(tc.db.recorded) != 0 {
			t.Errorf("%s: err = %v, recorded = %v; want it to say %q", name, err, tc.db.recorded, tc.says)
		}
		// The baseline isn't written again for this database.
		if res, err := Generate(context.Background(), r.cfg, r.declared, tc.db.backend(), RunOptions{Confirm: true}); err != nil || res.Status != StatusAwaitingConfirmation || len(res.Waiting) != 3 {
			t.Errorf("%s: generate = %+v, %v; want it to wait for the three migrations", name, res, err)
		}
	}
	if got := folderContent(t, r.cfg.FolderPath); !maps.Equal(got, files) {
		t.Error("the runs that were refused changed the folder")
	}
	// A table of a later migration exists already.
	r.on(newMemoryDatabase(runUsers, planAuthors)).refused(errs.CodeMigrationUnappliedNoLedger, "create: authors.")
}

func mustRead(t *testing.T, cfg MigrationConfig) []Migration {
	t.Helper()
	disk, err := ReadDiskMigrations(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return disk
}

// A migration that fails leaves the ones before it applied, and the next run
// goes on with it.
func TestManagedFailsPartway(t *testing.T) {
	db := newMemoryDatabase()
	r := folderOf(t, newMemoryDatabase(), threeVersions...).on(db)
	broken := errors.New("two rows have the same value")
	failsAt := func(db *memoryDatabase, id string) Backend {
		backend := db.backend()
		backend.Driver = failsAtDriver{db, id, broken}
		return backend
	}

	_, err := Migrate(context.Background(), r.cfg, r.declared, failsAt(db, "0003"), RunOptions{Confirm: true})
	if !errors.Is(err, broken) || !errs.IsCode(err, errs.CodeMigrationApplyFailed) || !strings.HasPrefix(err.Error(), "migration 0003: ") || !strings.Contains(err.Error(), "this run applied 0001, 0002 before that") {
		t.Fatalf("err = %v, want the cause, the migration and what stays applied", err)
	}
	if !slices.Equal(db.applied, []string{"0001", "0002"}) || db.snapshot.Version != "0002" {
		t.Fatalf("applied = %v, snapshot of %s; want the first two", db.applied, db.snapshot.Version)
	}
	if res := r.migrate(true); res.Status != StatusApplied || !slices.Equal(idsOf(res.Applied), []string{"0003"}) {
		t.Errorf("the next run: status = %s, applied = %v; want 0003", res.Status, idsOf(res.Applied))
	}

	// When the first one fails, the error has no earlier one to name.
	if _, err := Migrate(context.Background(), r.cfg, r.declared, failsAt(newMemoryDatabase(), "0001"), RunOptions{Confirm: true}); !errors.Is(err, broken) || strings.Contains(err.Error(), "this run applied") {
		t.Errorf("the first one fails: err = %v", err)
	}
}

// failsAtDriver returns err for the migration id.
type failsAtDriver struct {
	*memoryDatabase
	id  string
	err error
}

func (d failsAtDriver) ApplyMigration(ctx context.Context, req MigrationRequest) error {
	if req.Migration.ID == d.id {
		return d.err
	}
	return d.memoryDatabase.ApplyMigration(ctx, req)
}

// Each script is compared with the database just before its migration. When
// one differs, the run stops there.
func TestManagedStopsAtAScriptThatDiffers(t *testing.T) {
	db := newMemoryDatabase()
	r := folderOf(t, newMemoryDatabase(), threeVersions...).on(db)
	script := filepath.Join(r.cfg.FolderPath, "0002_add_column_users_nickname.sql")
	reviewed, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("-- of another database\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res := r.migrate(true)
	if res.Status != StatusAwaitingConfirmation || res.Migration.ID != "0002" || !slices.Equal(idsOf(res.Applied), []string{"0001"}) || !slices.Equal(idsOf(res.Waiting), []string{"0002", "0003"}) ||
		!strings.HasPrefix(res.Message, "Migration 0001 applied. The database changed since 0002 was generated") || !slices.Equal(db.applied, []string{"0001"}) {
		t.Fatalf("status = %s, applied = %v, waiting = %v, message = %q; want the run to stop before 0002", res.Status, idsOf(res.Applied), idsOf(res.Waiting), res.Message)
	}
	if got, _ := os.ReadFile(script); string(got) != string(reviewed) {
		t.Errorf("script = %q, want it rendered again", got)
	}
	if res := r.migrate(true); res.Status != StatusApplied || !slices.Equal(idsOf(res.Applied), []string{"0002", "0003"}) {
		t.Errorf("the next run: status = %s, applied = %v", res.Status, idsOf(res.Applied))
	}
}

// When another run applies the same migrations at the same time, both end
// with every migration applied once.
func TestManagedNextToAnotherRun(t *testing.T) {
	folder := folderOf(t, newMemoryDatabase(), threeVersions...)

	t.Run("it applies one first", func(t *testing.T) {
		db := newMemoryDatabase()
		r := folder.on(db)
		d := &rival{memoryDatabase: db}
		d.beforeApply = func() { // of 0001
			d.beforeApply = func() { // of 0002, which the other run applies
				defer r.hide("0003")()
				r.migrate(true)
			}
		}
		res, err := d.run(r, RunOptions{})
		if err != nil || res.Status != StatusApplied || !slices.Equal(idsOf(res.Applied), []string{"0001", "0003"}) || !slices.Equal(db.applied, []string{"0001", "0002", "0003"}) {
			t.Errorf("result = %+v, err = %v, all = %v; want this run to go on with 0003", res, err, db.applied)
		}
	})

	t.Run("it applies all of them", func(t *testing.T) {
		db := newMemoryDatabase()
		r := folder.on(db)
		d := &rival{memoryDatabase: db, beforeApply: func() { r.migrate(true) }}
		res, err := d.run(r, RunOptions{})
		if err != nil || res.Status != StatusNoChanges || len(res.Applied) != 0 || len(db.applied) != 3 {
			t.Errorf("result = %+v, err = %v, all = %v; want nothing left to apply", res, err, db.applied)
		}
	})

	// A script that is rendered after the other run applied its migration
	// can differ. The file stays as it was reviewed.
	t.Run("it applies one before the script is compared", func(t *testing.T) {
		db := newMemoryDatabase()
		r := folder.on(db)
		files := folderContent(t, r.cfg.FolderPath)
		backend := db.backend()
		once := true
		backend.Renderer = renderAfter{backend.Renderer.(liveRenderer), func() {
			if once {
				once = false
				defer r.hide("0002", "0003")()
				r.migrate(true)
			}
		}}
		res, err := Migrate(context.Background(), r.cfg, r.declared, backend, RunOptions{Confirm: true})
		if err != nil || !slices.Equal(idsOf(res.Applied), []string{"0002", "0003"}) {
			t.Errorf("result = %+v, err = %v; want the rest applied", res, err)
		}
		if got := folderContent(t, r.cfg.FolderPath); !maps.Equal(got, files) {
			t.Error("a script was written again")
		}
	})

	// On MySQL, the tables of an unfinished migration are visible and not
	// recorded. The run waits for the other one before it refuses them.
	t.Run("it is halfway", func(t *testing.T) {
		db := newMemoryDatabase(runUsers)
		r := folder.on(db)
		d := &rival{memoryDatabase: db, duringWait: func() {
			delete(db.live, runUsers.Name)
			defer r.hide("0002", "0003")()
			r.migrate(true)
		}}
		res, err := d.run(r, RunOptions{})
		if err != nil || !slices.Equal(idsOf(res.Applied), []string{"0002", "0003"}) || d.waited != 1 {
			t.Errorf("result = %+v, err = %v, waited %d time(s); want the rest applied", res, err, d.waited)
		}
	})

	t.Run("waiting for it fails", func(t *testing.T) {
		db := newMemoryDatabase(runUsers)
		d := &rival{memoryDatabase: db, waitErr: errors.New("connection lost")}
		if _, err := d.run(folder.on(db), RunOptions{}); !errors.Is(err, d.waitErr) || len(db.applied) != 0 {
			t.Errorf("err = %v, applied = %v; want the error of the wait", err, db.applied)
		}
	})
}

// renderAfter calls before, and then renders like a liveRenderer.
type renderAfter struct {
	liveRenderer
	before func()
}

func (r renderAfter) RenderMigration(ctx context.Context, m Migration) (string, error) {
	r.before()
	return r.liveRenderer.RenderMigration(ctx, m)
}
