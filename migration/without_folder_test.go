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
	if res.Status != StatusApplied || !slices.Equal(db.applied, []string{"0001"}) || res.Migration.ID != "0001" || !slices.Equal(idsOf(res.Applied), []string{"0001"}) {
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
			says: []string{"2 of the declared tables: authors, books", "Another tool created them", "stopped partway"}},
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

// before stores tables as the database's state, as of migration 0001.
func (r managedRun) before(tables ...schema.Table) {
	live := map[string]schema.Table{}
	for _, table := range tables {
		live[table.Name] = table
	}
	r.db.live, r.db.ledger = live, []MigrationLedgerEntry{{ID: "0001"}}
	r.db.snapshot = &SchemaSnapshot{Version: "0001", Tables: live}
	r.db.applied = nil
}

func (r managedRun) migrateWith(opts RunOptions) (*RunResult, error) {
	opts.Confirm = true
	return Migrate(context.Background(), r.cfg, r.declared, r.db.backend(), opts)
}

func questionIDs(questions []Question) []string {
	ids := make([]string, len(questions))
	for i, q := range questions {
		ids[i] = q.ID
	}
	return ids
}

func columnNames(table schema.Table) string {
	names := make([]string, len(table.Columns))
	for i, c := range table.Columns {
		names[i] = c.Name
	}
	return strings.Join(names, " ")
}

func named(name string, column schema.Column) schema.Column {
	column.Name = name
	return column
}

// A change that can lose data stops the run until it has an answer. An answer
// holds for one run, and Leave for every run.
func TestNoFolderQuestions(t *testing.T) {
	const id = "alter_column_users_nickname"
	shorter := nickname
	shorter.Length = 16

	for name, tc := range map[string]struct {
		opts    RunOptions
		applied bool // the column is altered
		open    bool
	}{
		"no answer":                       {open: true},
		"apply":                           {opts: RunOptions{Answers: map[string]string{id: " apply ALTER"}}, applied: true},
		"leave it, for this run":          {opts: RunOptions{Answers: map[string]string{id: "Leave as-is"}}},
		"leave it, for every run":         {opts: RunOptions{Leave: []string{"alter_column_users_email", id}}},
		"another question is left":        {opts: RunOptions{Leave: []string{"alter_column_users_email"}}, open: true},
		"an answer comes before the list": {opts: RunOptions{Answers: map[string]string{id: "Apply alter"}, Leave: []string{id}}, applied: true},
	} {
		db := newMemoryDatabase()
		r := newNoFolderRun(t, db, withColumns(runUsers, shorter))
		r.before(withColumns(runUsers, nickname))
		res, err := r.migrateWith(tc.opts)

		if tc.open {
			if !errs.IsCode(err, errs.CodeMigrationUnresolvedIssues) || res == nil || res.Status != StatusOpenQuestions || len(db.applied) != 0 {
				t.Errorf("%s: result = %+v, err = %v, applied = %v; want a stop", name, res, err, db.applied)
				continue
			}
			if len(res.Questions) != 1 || res.Questions[0].ID != id || !slices.Equal(res.Questions[0].Options, []string{"Apply alter", "Leave as-is"}) || !res.Questions[0].Open() {
				t.Errorf("%s: questions = %+v, want the open one with its options", name, res.Questions)
			}
			continue
		}
		if err != nil || len(res.Questions) != 0 {
			t.Errorf("%s: result = %+v, err = %v", name, res, err)
			continue
		}
		if got := db.live["users"].Columns[2].Length == 16; got != tc.applied || (res.Status == StatusApplied) != tc.applied {
			t.Errorf("%s: status = %s, altered = %v; want altered %v", name, res.Status, got, tc.applied)
		}
		requireNoFiles(t)
	}
}

// A column that was left as it is differs from its declaration, so each run
// names it, until an answer changes it. The ID in Leave also settles a later
// change to the column, which only this list shows.
func TestNoFolderListsWhatItLeft(t *testing.T) {
	const alterNickname, alterEmail = "alter_column_users_nickname", "alter_column_users_email"
	length := func(table schema.Table, column string, n int) schema.Table {
		table.Columns = slices.Clone(table.Columns)
		i := slices.IndexFunc(table.Columns, func(c schema.Column) bool { return c.Name == column })
		table.Columns[i].Length = n
		return table
	}
	users := withColumns(runUsers, nickname)
	badge := schema.Column{Name: "badge", Type: schema.ColTypeInteger, Nullable: true}
	both := RunOptions{Confirm: true, Leave: []string{alterNickname, alterEmail}}

	r := newNoFolderRun(t, newMemoryDatabase(), length(length(users, "nickname", 32), "email", 100), planAuthors)
	r.before(withColumns(users, badge))

	// The run has a table to create, with and without Confirm.
	for _, confirm := range []bool{false, true} {
		opts := both
		opts.Confirm = confirm
		res, err := Migrate(context.Background(), r.cfg, r.declared, r.db.backend(), opts)
		if err != nil || res.Migration == nil || slices.ContainsFunc(res.Migration.Up, func(op SchemaOperation) bool { return op.Kind == OpAlterColumn }) || !slices.Equal(questionIDs(res.Left), []string{alterEmail, alterNickname}) {
			t.Fatalf("confirm %v: result = %+v, err = %v; want a new table, and both columns left", confirm, res, err)
		}
		// A column that nothing declares is in its own list.
		if !slices.Equal(questionIDs(res.Undeclared), []string{"drop_column_users_badge"}) {
			t.Errorf("confirm %v: undeclared = %v", confirm, questionIDs(res.Undeclared))
		}
		q := res.Left[1]
		if q.Open() || q.Options[*q.Chosen] != "Leave as-is" || !strings.Contains(q.Description, "length 64 -> 32") {
			t.Errorf("confirm %v: question = %+v; want its answer and the change", confirm, q)
		}
	}

	// Nothing else is left to do, and the message doesn't claim a match.
	res, err := r.migrateWith(both)
	if err != nil || res.Status != StatusNoChanges || len(res.Left) != 2 || !strings.Contains(res.Message, "except for 2 column(s) left as they are") {
		t.Errorf("again: result = %+v, err = %v; want both columns named", res, err)
	}

	// A later release shortens the column further, and the old ID covers it.
	r.declared = Declared{Schemas: declaredRegistry(t, length(users, "nickname", 16), planAuthors)}
	res, err = r.migrateWith(both)
	if err != nil || !slices.Equal(questionIDs(res.Left), []string{alterNickname}) || !strings.Contains(res.Left[0].Description, "length 64 -> 16") {
		t.Errorf("a later change: result = %+v, err = %v; want the new length named", res, err)
	}

	// An answer comes before Leave, and ends it.
	res, err = r.migrateWith(RunOptions{Leave: both.Leave, Answers: map[string]string{alterNickname: "Apply alter"}})
	if err != nil || res.Status != StatusApplied || len(res.Left) != 0 {
		t.Errorf("answered: result = %+v, err = %v; want the column altered", res, err)
	}
	res, err = r.migrateWith(both)
	if err != nil || res.Status != StatusNoChanges || len(res.Left) != 0 || strings.Contains(res.Message, "except") {
		t.Errorf("after it: result = %+v, err = %v; want nothing left", res, err)
	}
}

// The questions come in the order of their IDs, whatever the order of the
// tables.
func TestNoFolderListsQuestionsInOrder(t *testing.T) {
	var before, after []schema.Table
	want := []string{}
	for _, name := range []string{"a", "b", "c", "d", "e", "f"} {
		table := schema.Table{Name: name, Columns: []schema.Column{{Name: "id", Type: schema.ColTypeString, Length: 36, PrimaryKey: true}}}
		before = append(before, withColumns(table, schema.Column{Name: "badge", Type: schema.ColTypeInteger}))
		after = append(after, table)
		want = append(want, "drop_column_"+name+"_badge")
	}
	r := newNoFolderRun(t, newMemoryDatabase(), after...)
	r.before(before...)
	res, err := r.migrateWith(RunOptions{})
	if err == nil || !slices.Equal(questionIDs(res.Questions), want) {
		t.Errorf("questions = %v, err = %v; want %v", questionIDs(res.Questions), err, want)
	}
}

// An answer that settles nothing is refused, so a mistyped one is noticed.
// An ID in Leave can outlive its question.
func TestNoFolderRefusesAnAnswerThatAnswersNothing(t *testing.T) {
	db := newMemoryDatabase()
	r := newNoFolderRun(t, db, withColumns(runUsers, nickname), planAuthors)
	r.before(withColumns(runUsers, nickname))
	_, err := r.migrateWith(RunOptions{Answers: map[string]string{"drop_column_users_nickname": "Drop column nickname"}})
	if !errs.IsCode(err, errs.CodeMigrationInvalidAnswer) || !strings.Contains(err.Error(), "it raises none") || len(db.applied) != 0 {
		t.Errorf("err = %v, applied = %v; want the answer refused and nothing applied", err, db.applied)
	}
	if res, err := r.migrateWith(RunOptions{Leave: []string{"drop_column_users_nickname"}}); err != nil || res.Status != StatusApplied {
		t.Errorf("Leave: result = %+v, err = %v; want the ID ignored", res, err)
	}
}

// A column that nothing declares anymore stays without a question, and is
// reported until somebody drops it. One that makes every insert fail is a
// question, which only an answer for the run settles.
func TestNoFolderKeepsUndeclaredColumns(t *testing.T) {
	autoInc := true
	for name, tc := range map[string]struct {
		column schema.Column
		blocks bool
	}{
		"nullable":                             {column: schema.Column{Nullable: true}},
		"a default":                            {column: schema.Column{Default: "none"}},
		"a default of one database":            {column: schema.Column{Overrides: map[string]schema.ColumnOverride{"postgres": {Default: "now()"}}}},
		"numbered by the database":             {column: schema.Column{AutoInc: true}},
		"numbered by one database":             {column: schema.Column{Overrides: map[string]schema.ColumnOverride{"postgres": {AutoInc: &autoInc}}}},
		"NOT NULL and no default":              {column: schema.Column{}, blocks: true},
		"NOT NULL, with an unrelated override": {column: schema.Column{Overrides: map[string]schema.ColumnOverride{"postgres": {Type: schema.ColTypeText}}}, blocks: true},
	} {
		const id = "drop_column_users_badge"
		tc.column.Name, tc.column.Type = "badge", schema.ColTypeInteger
		setup := func() managedRun {
			r := newNoFolderRun(t, newMemoryDatabase(), runUsers, planAuthors)
			r.before(withColumns(runUsers, tc.column))
			return r
		}

		for leave, opts := range map[string]RunOptions{"no answer": {}, "in Leave": {Leave: []string{id}}} {
			r := setup()
			res, err := r.migrateWith(opts)
			if tc.blocks {
				if !errs.IsCode(err, errs.CodeMigrationUnresolvedIssues) || !slices.Equal(questionIDs(res.Questions), []string{id}) || len(r.db.applied) != 0 {
					t.Errorf("%s, %s: result = %+v, err = %v, applied = %v; want a stop", name, leave, res, err, r.db.applied)
				} else if !strings.Contains(res.Questions[0].Description, "every insert into users fails") {
					t.Errorf("%s: description = %q, want the consequence of leaving it", name, res.Questions[0].Description)
				}
				continue
			}
			// The run goes on with the rest, and reports the column again
			// when there is nothing left to do.
			if err != nil || res.Status != StatusApplied || !slices.Equal(questionIDs(res.Undeclared), []string{id}) {
				t.Errorf("%s, %s: result = %+v, err = %v; want the new table created and badge reported", name, leave, res, err)
				continue
			}
			res, err = r.migrateWith(opts)
			if err != nil || res.Status != StatusNoChanges || !slices.Equal(questionIDs(res.Undeclared), []string{id}) {
				t.Errorf("%s, %s, again: result = %+v, err = %v; want no changes and badge reported", name, leave, res, err)
			}
			if got := columnNames(r.db.live["users"]); got != "id email badge" {
				t.Errorf("%s, %s: columns = %s", name, leave, got)
			}
		}

		// Both kinds can be answered, and neither way is taken for granted.
		r := setup()
		res, err := r.migrateWith(RunOptions{Answers: map[string]string{id: "Leave as-is"}})
		if err != nil || res.Status != StatusApplied || !slices.Equal(questionIDs(res.Undeclared), []string{id}) || len(res.Left) != 0 || columnNames(r.db.live["users"]) != "id email badge" {
			t.Errorf("%s, left: result = %+v, err = %v", name, res, err)
		}
		r = setup()
		res, err = r.migrateWith(RunOptions{Answers: map[string]string{id: "Drop column badge"}})
		if err != nil || res.Status != StatusApplied || len(res.Undeclared) != 0 || columnNames(r.db.live["users"]) != "id email" {
			t.Errorf("%s, dropped: result = %+v, err = %v, columns = %s", name, res, err, columnNames(r.db.live["users"]))
		}
	}
}

// A column that went undeclared comes back with its data when it is declared
// again: the run has nothing to do.
func TestNoFolderRollsBackAndForward(t *testing.T) {
	db := newMemoryDatabase()
	r := newNoFolderRun(t, db, withColumns(runUsers, nickname))
	newer := r.declared
	older := Declared{Schemas: declaredRegistry(t, runUsers)}
	r.migrate(true)
	for _, declared := range []Declared{older, newer, older, newer} {
		r.declared = declared
		if res := r.migrate(true); res.Status != StatusNoChanges {
			t.Fatalf("status = %s, want %s", res.Status, StatusNoChanges)
		}
	}
}

// An undeclared column can look like the old name of a new one. The question
// has an option that keeps both, in place of one that would leave the
// declared column out of the database.
func TestNoFolderRenameQuestion(t *testing.T) {
	const id = "rename_column_users_nickname_to_handle"
	required := nickname
	required.Nullable = false

	for name, tc := range map[string]struct {
		old     schema.Column
		opts    RunOptions
		columns string // "" = the run stops
		left    []string
	}{
		"no answer":          {old: nickname},
		"rename":             {old: nickname, opts: RunOptions{Answers: map[string]string{id: "Rename nickname -> handle"}}, columns: "id email handle"},
		"drop and add":       {old: nickname, opts: RunOptions{Answers: map[string]string{id: "Drop old, add new independently"}}, columns: "id email handle"},
		"keep and add":       {old: nickname, opts: RunOptions{Answers: map[string]string{id: "Keep nickname, add handle"}}, columns: "id email nickname handle", left: []string{"drop_column_users_nickname"}},
		"left for every run": {old: nickname, opts: RunOptions{Leave: []string{id}}, columns: "id email nickname handle", left: []string{"drop_column_users_nickname"}},
		"left for every run, but it blocks inserts": {old: required, opts: RunOptions{Leave: []string{id}}},
	} {
		db := newMemoryDatabase()
		r := newNoFolderRun(t, db, withColumns(runUsers, named("handle", tc.old)))
		r.before(withColumns(runUsers, tc.old))
		res, err := r.migrateWith(tc.opts)
		if tc.columns == "" {
			if !errs.IsCode(err, errs.CodeMigrationUnresolvedIssues) || !slices.Equal(questionIDs(res.Questions), []string{id}) || len(db.applied) != 0 {
				t.Errorf("%s: result = %+v, err = %v, applied = %v; want a stop", name, res, err, db.applied)
				continue
			}
			if want := []string{"Rename nickname -> handle", "Drop old, add new independently", "Keep nickname, add handle"}; !slices.Equal(res.Questions[0].Options, want) {
				t.Errorf("%s: options = %q, want %q", name, res.Questions[0].Options, want)
			}
			if got := strings.Contains(res.Questions[0].Description, "every insert into users fails"); got == tc.old.Nullable {
				t.Errorf("%s: description = %q", name, res.Questions[0].Description)
			}
			continue
		}
		if err != nil || res.Status != StatusApplied {
			t.Errorf("%s: result = %+v, err = %v", name, res, err)
			continue
		}
		got := strings.Fields(columnNames(db.live["users"]))
		want := strings.Fields(tc.columns)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) || !slices.Equal(questionIDs(res.Undeclared), append([]string{}, tc.left...)) {
			t.Errorf("%s: columns = %v, undeclared = %v; want %v, %v", name, got, questionIDs(res.Undeclared), want, tc.left)
		}
		if len(res.Left) != 0 {
			t.Errorf("%s: left = %v, want none: the declared column exists", name, questionIDs(res.Left))
		}
		if res, err := r.migrateWith(RunOptions{}); err != nil || res.Status != StatusNoChanges {
			t.Errorf("%s, again: result = %+v, err = %v; want no changes", name, res, err)
		}
	}
}

// Several old columns can match one new column. The question's ID doesn't
// name them, so Leave can't settle it for later runs.
func TestNoFolderAmbiguousRenameQuestion(t *testing.T) {
	const id = "rename_group_users_group_1"
	setup := func() managedRun {
		r := newNoFolderRun(t, newMemoryDatabase(), withColumns(runUsers, named("handle", nickname)))
		r.before(withColumns(runUsers, nickname, named("alias", nickname)))
		return r
	}
	r := setup()
	res, err := r.migrateWith(RunOptions{Leave: []string{id}})
	if !errs.IsCode(err, errs.CodeMigrationUnresolvedIssues) || !slices.Equal(questionIDs(res.Questions), []string{id}) {
		t.Fatalf("in Leave: result = %+v, err = %v; want a stop", res, err)
	}
	if want := []string{"Fall back to independent add/drop for all involved", "Keep the old columns, add the new ones"}; !slices.Equal(res.Questions[0].Options, want) {
		t.Errorf("options = %q, want %q", res.Questions[0].Options, want)
	}
	// None of the old columns blocks inserts, so the question says nothing
	// about them.
	if strings.Contains(res.Questions[0].Description, "NOT NULL") {
		t.Errorf("description = %q, want no warning about inserts", res.Questions[0].Description)
	}

	res, err = r.migrateWith(RunOptions{Answers: map[string]string{id: "Keep the old columns, add the new ones"}})
	if err != nil || columnNames(r.db.live["users"]) != "id email nickname alias handle" ||
		!slices.Equal(questionIDs(res.Undeclared), []string{"drop_column_users_alias", "drop_column_users_nickname"}) {
		t.Errorf("kept: result = %+v, err = %v, columns = %s", res, err, columnNames(r.db.live["users"]))
	}

	r = setup()
	res, err = r.migrateWith(RunOptions{Answers: map[string]string{id: "Fall back to independent add/drop for all involved"}})
	if err != nil || columnNames(r.db.live["users"]) != "id email handle" || len(res.Undeclared) != 0 {
		t.Errorf("dropped: result = %+v, err = %v, columns = %s", res, err, columnNames(r.db.live["users"]))
	}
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

// rival is a driver that another run shares. Before this run's ApplyMigration
// and WaitForMigration it lets the other run do its part, once. Like the real
// drivers, it refuses a migration that the ledger holds already.
type rival struct {
	*memoryDatabase
	beforeApply func()
	duringWait  func()
	waited      int
	waitErr     error
}

func (d *rival) ApplyMigration(ctx context.Context, req MigrationRequest) error {
	if f := d.beforeApply; f != nil {
		d.beforeApply = nil
		f()
	}
	for _, entry := range d.ledger {
		if entry.ID == req.LedgerEntry.ID {
			return errors.New("duplicate ledger row " + entry.ID)
		}
	}
	return d.memoryDatabase.ApplyMigration(ctx, req)
}

func (d *rival) WaitForMigration(_ context.Context, ledgerTable string) error {
	d.waited++
	if ledgerTable != "behemoth_auth_schema" {
		return errors.New("waited for the ledger table " + ledgerTable)
	}
	if f := d.duringWait; f != nil {
		d.duringWait = nil
		f()
	}
	return d.waitErr
}

func (d *rival) run(r managedRun, opts RunOptions) (*RunResult, error) {
	opts.Confirm = true
	backend := r.db.backend()
	backend.Driver = d
	return Migrate(context.Background(), r.cfg, r.declared, backend, opts)
}

// A run that another one beats to the same number plans again from what that
// run left.
func TestNoFolderPlansAgainAfterAFasterRun(t *testing.T) {
	const id = "alter_column_users_nickname"
	shorter := nickname
	shorter.Length = 16
	apply := RunOptions{Answers: map[string]string{id: "Apply alter"}}

	// Both want the same: nothing is left to do, and the answer that the
	// faster run used up is no mistake.
	db := newMemoryDatabase()
	r := newNoFolderRun(t, db, withColumns(runUsers, shorter))
	r.before(withColumns(runUsers, nickname))
	d := &rival{memoryDatabase: db, beforeApply: func() {
		if res, err := r.migrateWith(apply); err != nil || res.Status != StatusApplied {
			t.Errorf("the faster run: result = %+v, err = %v", res, err)
		}
	}}
	res, err := d.run(r, apply)
	if err != nil || res.Status != StatusNoChanges || !slices.Equal(db.applied, []string{"0002"}) {
		t.Errorf("the same change: result = %+v, err = %v, applied = %v; want no changes after 0002", res, err, db.applied)
	}

	// Each has a table of its own: the slower run's is numbered after the
	// faster one's, and the snapshot holds both.
	db = newMemoryDatabase()
	faster := newNoFolderRun(t, db, runUsers, planAuthors)
	r = newNoFolderRun(t, db, runUsers, schema.Table{Name: "tags", Columns: runUsers.Columns})
	r.before(runUsers)
	d = &rival{memoryDatabase: db, beforeApply: func() { faster.migrate(true) }}
	res, err = d.run(r, RunOptions{})
	if err != nil || res.Status != StatusApplied || res.Migration.ID != "0003" || len(db.snapshot.Tables) != 3 {
		t.Errorf("another change: result = %+v, err = %v, snapshot = %+v; want 0003 and three tables", res, err, db.snapshot)
	}
	// The script is the one of the migration that ran.
	if !strings.HasPrefix(res.Script, "-- 0003, ") {
		t.Errorf("another change: script = %q, want the one of 0003", res.Script)
	}

	// The faster run leaves a question behind that this one can't answer.
	db = newMemoryDatabase()
	faster = newNoFolderRun(t, db, withColumns(runUsers, nickname))
	r = newNoFolderRun(t, db, withColumns(runUsers, shorter))
	d = &rival{memoryDatabase: db, beforeApply: func() { faster.migrate(true) }}
	res, err = d.run(r, RunOptions{})
	if !errs.IsCode(err, errs.CodeMigrationUnresolvedIssues) || !slices.Equal(questionIDs(res.Questions), []string{id}) {
		t.Errorf("a new question: result = %+v, err = %v; want it listed", res, err)
	}
}

// A migration that fails on its own is not tried again.
func TestNoFolderReturnsAFailureOfItsOwn(t *testing.T) {
	db := newMemoryDatabase()
	r := newNoFolderRun(t, db, runUsers)
	attempts := 0
	d := &rival{memoryDatabase: db}
	backend := db.backend()
	backend.Driver = failingDriver{d, &attempts}
	_, err := Migrate(context.Background(), r.cfg, r.declared, backend, RunOptions{Confirm: true})
	if !errs.IsCode(err, errs.CodeMigrationApplyFailed) || attempts != 1 {
		t.Errorf("err = %v after %d attempt(s), want the failure after one", err, attempts)
	}
}

type failingDriver struct {
	*rival
	attempts *int
}

func (d failingDriver) ApplyMigration(context.Context, MigrationRequest) error {
	*d.attempts++
	return errors.New("disk full")
}

// Another run's migration can be half visible. Before a run refuses a
// database, it waits for the other one and looks again.
func TestNoFolderWaitsBeforeItRefuses(t *testing.T) {
	finish := func(db *memoryDatabase, tables ...schema.Table) {
		live := map[string]schema.Table{}
		for _, table := range tables {
			live[table.Name] = table
		}
		db.live, db.ledger, db.snapshot = live, []MigrationLedgerEntry{{ID: "0001"}}, &SchemaSnapshot{Version: "0001", Tables: live}
	}
	for name, tc := range map[string]struct {
		start      func(*memoryDatabase)
		duringWait func(*memoryDatabase)
		code       string // "" = the run succeeds
	}{
		"tables, and the other run finishes": {
			start:      func(db *memoryDatabase) { db.live["users"] = runUsers },
			duringWait: func(db *memoryDatabase) { finish(db, runUsers) },
		},
		"a ledger row without its snapshot, and the other run finishes": {
			start:      func(db *memoryDatabase) { db.ledger = []MigrationLedgerEntry{{ID: "0001"}} },
			duringWait: func(db *memoryDatabase) { finish(db, runUsers) },
		},
		"tables, and the other run fails": {
			start:      func(db *memoryDatabase) { db.live["users"] = runUsers },
			duringWait: func(*memoryDatabase) {},
			code:       errs.CodeMigrationTablesWithoutLedger,
		},
		"a damaged record": {
			start:      func(db *memoryDatabase) { db.ledger = []MigrationLedgerEntry{{ID: "0001"}} },
			duringWait: func(*memoryDatabase) {},
			code:       errs.CodeMigrationLedgerSnapshotMismatch,
		},
	} {
		db := newMemoryDatabase()
		r := newNoFolderRun(t, db, runUsers)
		tc.start(db)
		d := &rival{memoryDatabase: db, duringWait: func() { tc.duringWait(db) }}
		res, err := d.run(r, RunOptions{})
		if tc.code == "" && (err != nil || res.Status != StatusNoChanges) {
			t.Errorf("%s: result = %+v, err = %v; want no changes", name, res, err)
		}
		if tc.code != "" && !errs.IsCode(err, tc.code) {
			t.Errorf("%s: err = %v, want %s", name, err, tc.code)
		}
		if d.waited != 1 || len(db.applied) != 0 {
			t.Errorf("%s: waited %d time(s), applied %v; want one wait and nothing applied", name, d.waited, db.applied)
		}
	}

	// A third run can start while this one looks again: it waits once more.
	db := newMemoryDatabase()
	r := newNoFolderRun(t, db, runUsers)
	db.ledger = []MigrationLedgerEntry{{ID: "0001"}}
	d := &rival{memoryDatabase: db}
	d.duringWait = func() {
		db.ledger = append(db.ledger, MigrationLedgerEntry{ID: "0002"})
		d.duringWait = func() { finish(db, runUsers) }
	}
	if res, err := d.run(r, RunOptions{}); err != nil || res.Status != StatusNoChanges || d.waited != 2 {
		t.Errorf("a third run: result = %+v, err = %v, waited %d time(s); want no changes after two", res, err, d.waited)
	}

	// A lock that can't be taken stops the run.
	db = newMemoryDatabase(runUsers)
	r = newNoFolderRun(t, db, runUsers)
	d = &rival{memoryDatabase: db, waitErr: errors.New("no lock")}
	if _, err := d.run(r, RunOptions{}); err == nil || !strings.Contains(err.Error(), "no lock") {
		t.Errorf("no lock: err = %v", err)
	}

	// A database that can be planned from needs no wait.
	db = newMemoryDatabase()
	r = newNoFolderRun(t, db, runUsers)
	d = &rival{memoryDatabase: db}
	if _, err := d.run(r, RunOptions{}); err != nil || d.waited != 0 {
		t.Errorf("an empty database: err = %v, waited %d time(s); want none", err, d.waited)
	}
}
