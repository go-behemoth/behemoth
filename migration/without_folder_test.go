package migration

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/schema"
)

var noFolder = MigrationConfig{Path: PathManaged, NoFolder: true}

// newNoFolderRun is newManagedRun without a migrations folder. It moves the
// test to an empty directory: a run that fell back to a relative path would
// write there, and requireNoFiles would find it.
func newNoFolderRun(t *testing.T, db *memoryDatabase, tables ...schema.Table) managedRun {
	t.Helper()
	t.Chdir(t.TempDir())
	return managedRun{t: t, cfg: noFolder, declared: Declared{Schemas: declaredRegistry(t, tables...)}, db: db}
}

func requireNoFiles(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil || len(entries) != 0 {
		t.Errorf("the working directory holds %v, %v; want nothing written", entries, err)
	}
}

func withColumns(table schema.Table, columns ...schema.Column) schema.Table {
	table.Columns = append(slices.Clone(table.Columns), columns...)
	return table
}

var nickname = schema.Column{Name: "nickname", Type: schema.ColTypeString, Length: 64, Nullable: true}

// One run sets up an empty database. Without Confirm it shows the migration
// and its script, and changes nothing.
func TestNoFolderSetsUpAnEmptyDatabase(t *testing.T) {
	db := newMemoryDatabase()
	r := newNoFolderRun(t, db, planAuthors, planBooks)

	res := r.migrate(false)
	if res.Status != StatusAwaitingConfirmation || res.Migration == nil || res.Migration.ID != "0001" || len(res.Migration.DependsOn) != 0 {
		t.Fatalf("preview: status = %s, migration = %+v; want 0001, depending on nothing", res.Status, res.Migration)
	}
	// liveRenderer names the tables that exist when it renders.
	if want := "-- 0001, 5 operation(s), against []\n"; res.Script != want {
		t.Errorf("preview: script = %q, want %q", res.Script, want)
	}
	if len(db.live) != 0 || len(db.ledger) != 0 {
		t.Fatalf("the preview changed the database: %d table(s), ledger = %v", len(db.live), db.ledger)
	}

	res = r.migrate(true)
	if res.Status != StatusApplied || !slices.Equal(db.applied, []string{"0001"}) || res.Migration.ID != "0001" {
		t.Fatalf("confirmed: status = %s, applied = %v; want 0001 applied", res.Status, db.applied)
	}
	if want := "-- 0001, 5 operation(s), against []\n"; res.Script != want {
		t.Errorf("confirmed: script = %q, want %q: rendered before the migration is applied", res.Script, want)
	}
	if got := db.live[planBooks.Name]; len(got.Indexes) != 1 || len(got.ForeignKeys) != 1 {
		t.Errorf("books: %d index(es), %d foreign key(s); want one of each", len(got.Indexes), len(got.ForeignKeys))
	}

	if res := r.migrate(true); res.Status != StatusNoChanges || res.Migration != nil || res.Script != "" || len(db.applied) != 1 {
		t.Errorf("again: %+v, applied = %v; want no changes", res, db.applied)
	}
	requireNoFiles(t)
}

// A database that is behind gets one migration, numbered after the snapshot
// it was planned from, whatever the number of changes since.
func TestNoFolderPlansFromTheSnapshot(t *testing.T) {
	db := newMemoryDatabase()
	r := newNoFolderRun(t, db, runUsers)
	r.migrate(true)

	r.declared = Declared{Schemas: declaredRegistry(t, withColumns(runUsers, nickname), planAuthors)}
	res := r.migrate(true)
	if res.Status != StatusApplied || res.Migration.ID != "0002" || !slices.Equal(res.Migration.DependsOn, []string{"0001"}) {
		t.Fatalf("status = %s, migration = %+v; want 0002 applied, after 0001", res.Status, res.Migration)
	}
	if len(db.live[runUsers.Name].Columns) != 3 || len(db.live) != 2 {
		t.Errorf("live = %+v, want the new column and the new table", db.live)
	}
	if db.snapshot.Version != "0002" || len(db.snapshot.Tables) != 2 {
		t.Errorf("snapshot = %+v, want both tables at 0002", db.snapshot)
	}

	// Only the snapshot is compared: a change made by hand goes unnoticed.
	db.live[runUsers.Name] = runUsers
	if res := r.migrate(true); res.Status != StatusNoChanges {
		t.Errorf("after a change by hand: status = %s, want %s", res.Status, StatusNoChanges)
	}
}

// A database that a folder started goes on without it, also from a baseline.
func TestNoFolderContinuesADatabaseThatAFolderStarted(t *testing.T) {
	for name, live := range map[string][]schema.Table{"from a migration": nil, "from a baseline": {runUsers}} {
		t.Run(name, func(t *testing.T) {
			db := newMemoryDatabase(live...)
			folder := newManagedRun(t, db, runUsers)
			folder.generate(true)
			folder.migrate(true)
			last := db.snapshot.Version

			r := newNoFolderRun(t, db, runUsers)
			if res := r.migrate(true); res.Status != StatusNoChanges {
				t.Fatalf("unchanged: status = %s, want %s", res.Status, StatusNoChanges)
			}
			r.declared = Declared{Schemas: declaredRegistry(t, withColumns(runUsers, nickname))}
			res := r.migrate(true)
			if res.Status != StatusApplied || res.Migration.ID != nextMigrationID(last) {
				t.Errorf("after a change: status = %s, migration = %+v; want %s applied", res.Status, res.Migration, nextMigrationID(last))
			}
		})
	}
}

// A run that can't tell where to start changes nothing and says why.
func TestNoFolderRefusesADatabaseItCantStartFrom(t *testing.T) {
	entry := func(id string) MigrationLedgerEntry { return MigrationLedgerEntry{ID: id} }
	snapshot := func(version string) *SchemaSnapshot {
		return &SchemaSnapshot{Version: version, Tables: map[string]schema.Table{}}
	}
	for name, tc := range map[string]struct {
		live     []schema.Table
		ledger   []MigrationLedgerEntry
		snapshot *SchemaSnapshot
		code     string
		says     []string
	}{
		"declared tables and no ledger": {
			live: []schema.Table{planAuthors, planBooks}, code: errs.CodeMigrationTablesWithoutLedger,
			says: []string{"2 of the declared tables: authors, books", "Another tool", "stopped partway"}},
		"a ledger and no snapshot": {
			ledger: []MigrationLedgerEntry{entry("0001")}, code: errs.CodeMigrationLedgerSnapshotMismatch,
			says: []string{"last migration is 0001 and the snapshot is of none"}},
		"a snapshot of an earlier migration": {
			ledger: []MigrationLedgerEntry{entry("0002"), entry("0001")}, snapshot: snapshot("0001"), code: errs.CodeMigrationLedgerSnapshotMismatch,
			says: []string{"last migration is 0002 and the snapshot is of 0001"}},
		"a snapshot and an empty ledger": {
			snapshot: snapshot("0001"), code: errs.CodeMigrationLedgerSnapshotMismatch,
			says: []string{"last migration is none and the snapshot is of 0001"}},
	} {
		for _, confirm := range []bool{false, true} {
			db := newMemoryDatabase(tc.live...)
			db.ledger, db.snapshot = tc.ledger, tc.snapshot
			r := newNoFolderRun(t, db, planAuthors, planBooks, runUsers)
			_, err := Migrate(context.Background(), r.cfg, r.declared, db.backend(), RunOptions{Confirm: confirm})
			if !errs.IsCode(err, tc.code) {
				t.Errorf("%s: err = %v, want %s", name, err, tc.code)
				continue
			}
			for _, want := range tc.says {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%s: error %q doesn't say %q", name, err, want)
				}
			}
			if len(db.applied) != 0 {
				t.Errorf("%s: applied %v", name, db.applied)
			}
		}
	}
}

// Tables that Behemoth doesn't declare say nothing about its own.
func TestNoFolderIgnoresOtherTables(t *testing.T) {
	db := newMemoryDatabase(schema.Table{Name: "orders"})
	r := newNoFolderRun(t, db, runUsers)
	if res := r.migrate(true); res.Status != StatusApplied {
		t.Errorf("status = %s, want %s", res.Status, StatusApplied)
	}
}

// A change that can lose data has no answer, so the run stops and the
// database stays as it was.
func TestNoFolderStopsOnAnOpenQuestion(t *testing.T) {
	db := newMemoryDatabase()
	r := newNoFolderRun(t, db, withColumns(runUsers, nickname))
	r.migrate(true)

	shorter := nickname
	shorter.Length = 16
	r.declared = Declared{Schemas: declaredRegistry(t, withColumns(runUsers, shorter))}
	_, err := Migrate(context.Background(), r.cfg, r.declared, db.backend(), RunOptions{Confirm: true})
	if !errs.IsCode(err, errs.CodeMigrationUnresolvedIssues) || !strings.Contains(err.Error(), "alter_column_users_nickname") {
		t.Errorf("err = %v, want it to name the open question", err)
	}
	if !slices.Equal(db.applied, []string{"0001"}) {
		t.Errorf("applied = %v, want nothing after 0001", db.applied)
	}
	requireNoFiles(t)
}

type failingRenderer struct{ scriptRenderer }

func (failingRenderer) RenderMigration(context.Context, Migration) (string, error) {
	return "", errors.New("can't render")
}

// The result is the only place that shows the SQL, so a migration whose
// script can't be rendered is not applied. A backend without a renderer has
// no script to show, and applies.
func TestNoFolderRendersBeforeItApplies(t *testing.T) {
	db := newMemoryDatabase()
	r := newNoFolderRun(t, db, runUsers)

	backend := db.backend()
	backend.Renderer = failingRenderer{}
	_, err := Migrate(context.Background(), r.cfg, r.declared, backend, RunOptions{Confirm: true})
	if !errs.IsCode(err, errs.CodeMigrationRenderFailed) || len(db.applied) != 0 {
		t.Fatalf("failing renderer: err = %v, applied = %v; want nothing applied", err, db.applied)
	}

	backend.Renderer = nil
	res, err := Migrate(context.Background(), r.cfg, r.declared, backend, RunOptions{Confirm: true})
	if err != nil || res.Status != StatusApplied || res.Script != "" {
		t.Errorf("no renderer: result = %+v, err = %v; want it applied without a script", res, err)
	}
}

// Settings that don't go with NoFolder are refused before the database is
// read: these backends would fail any call.
func TestNoFolderRefusesSettingsThatNeedAFolder(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	declared := Declared{Schemas: declaredRegistry(t, runUsers)}
	custom := Declared{Schemas: declared.Schemas, Custom: []CustomMigration{{Name: "backfill_names"}}}
	db := newMemoryDatabase()
	backend := db.backend()

	for name, tc := range map[string]struct {
		cfg      MigrationConfig
		declared Declared
		backend  Backend
		opts     RunOptions
		says     string
	}{
		"a folder":           {MigrationConfig{Path: PathManaged, NoFolder: true, FolderPath: "migrations"}, declared, backend, RunOptions{}, `FolderPath "migrations"`},
		"generate only":      {MigrationConfig{Path: PathGenerateOnly, NoFolder: true}, declared, backend, RunOptions{}, `Path is "generate_only"`},
		"the default path":   {MigrationConfig{NoFolder: true}, declared, backend, RunOptions{}, `Path is "generate_only"`},
		"a custom migration": {noFolder, custom, backend, RunOptions{}, "backfill_names"},
		"a presenter":        {noFolder, declared, backend, RunOptions{Presenter: NewFilePresenter("draft.json")}, "RunOptions.Presenter"},
		"no declared schema": {noFolder, Declared{}, backend, RunOptions{}, "Declared.Schemas is nil"},
		"no introspector":    {noFolder, declared, Backend{Driver: db, DB: ledgerReader{db: db}}, RunOptions{}, "Backend.Introspector"},
		"no driver to apply": {noFolder, declared, Backend{Introspector: db, DB: ledgerReader{db: db}}, RunOptions{}, "Backend.Driver"},
		"no ledger to read":  {noFolder, declared, Backend{Introspector: db, Driver: db}, RunOptions{}, "Backend.DB"},
	} {
		tc.opts.Confirm = true
		_, err := Migrate(ctx, tc.cfg, tc.declared, tc.backend, tc.opts)
		if !errs.IsCategory(err, errs.CategoryConfiguration) || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: err = %v, want a configuration error that says %q", name, err, tc.says)
		}
	}

	// Generate has nowhere to write, and the entry points below Generate and
	// Migrate serve a folder only.
	if _, err := Generate(ctx, noFolder, declared, backend, RunOptions{Confirm: true}); !errs.IsCategory(err, errs.CategoryConfiguration) || !strings.Contains(err.Error(), "Migrate plans and applies") {
		t.Errorf("Generate: err = %v, want a configuration error that names Migrate", err)
	}
	deps := MigrationDeps{Introspector: db, Runner: NewMigrationRunner(ledgerReader{db: db}, db, noFolder, nil)}
	for name, call := range map[string]func(context.Context, MigrationConfig, Declared, MigrationDeps, bool) (*RunResult, error){
		"RunManagedGenerate": RunManagedGenerate, "RunManagedApply": RunManagedApply,
	} {
		if _, err := call(ctx, noFolder, declared, deps, true); !errs.IsCategory(err, errs.CategoryConfiguration) {
			t.Errorf("%s: err = %v, want a configuration error", name, err)
		}
	}
	if len(db.applied) != 0 {
		t.Errorf("applied %v", db.applied)
	}
	requireNoFiles(t)
}

func TestNewMigrationConfigKeepsNoFolder(t *testing.T) {
	if cfg := NewMigrationConfig(noFolder); cfg.FolderPath != "" || !cfg.NoFolder || cfg.TableName == "" {
		t.Errorf("cfg = %+v, want no folder path", cfg)
	}
	if cfg := NewMigrationConfig(MigrationConfig{}); cfg.FolderPath != "." {
		t.Errorf("FolderPath = %q, want the working directory", cfg.FolderPath)
	}
}
