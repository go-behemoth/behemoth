package migration

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth/schema"
)

// Two tables as an application declares them: each with an index, one of
// them unique, and a foreign key between them.
var (
	planAuthors = schema.Table{
		Name: "authors",
		Columns: []schema.Column{
			{Name: "id", Type: schema.ColTypeString, Length: 36, PrimaryKey: true},
			{Name: "email", Type: schema.ColTypeString, Length: 255},
		},
		Indexes: []schema.Index{{Name: "uq_authors_email", Columns: []string{"email"}, Unique: true}},
	}
	planBooks = schema.Table{
		Name: "books",
		Columns: []schema.Column{
			{Name: "id", Type: schema.ColTypeString, Length: 36, PrimaryKey: true},
			{Name: "author_id", Type: schema.ColTypeString, Length: 36},
		},
		Indexes: []schema.Index{{Name: "idx_books_author_id", Columns: []string{"author_id"}}},
		ForeignKeys: []schema.ForeignKey{{
			Name: "fk_books_author", Columns: []string{"author_id"},
			RefTable: "authors", RefColumns: []string{"id"}, OnDelete: schema.FKCascade,
		}},
	}
)

// planFor plans declared against a database that holds live.
func planFor(t *testing.T, declared schema.Registry, live ...schema.Table) *MigrationPlan {
	t.Helper()
	tables := map[string]schema.Table{}
	for _, table := range live {
		tables[table.Name] = table
	}
	report, err := RunIntrospection(context.Background(), declared, fakeIntrospector{tables: tables}, false)
	if err != nil {
		t.Fatal(err)
	}
	plan, issues, err := BuildPlan(report, declared)
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 0 {
		t.Fatalf("issues = %+v, want none", issues)
	}
	return plan
}

// No driver creates indexes or foreign keys in its CREATE TABLE, so the plan
// for a new table has to carry each as an operation of its own.
func TestBuildPlanGivesANewTableItsIndexes(t *testing.T) {
	plan := planFor(t, declaredRegistry(t, planAuthors, planBooks))

	var indexes, foreignKeys []string
	for _, planned := range plan.Operations {
		switch op := planned.Operation; op.Kind {
		case OpCreateTable:
			if len(op.NewTable.Indexes) != 0 || len(op.NewTable.ForeignKeys) != 0 {
				t.Errorf("%s still carries %d index(es) and %d foreign key(s), which no driver creates from there",
					op.ID, len(op.NewTable.Indexes), len(op.NewTable.ForeignKeys))
			}
		case OpAddIndex:
			indexes = append(indexes, op.ID)
		case OpAddForeignKey:
			foreignKeys = append(foreignKeys, op.ID)
		}
	}
	slices.Sort(indexes)
	if want := []string{"add_index_authors_uq_authors_email", "add_index_books_idx_books_author_id"}; !slices.Equal(indexes, want) {
		t.Errorf("index operations = %v, want %v", indexes, want)
	}
	if want := []string{"add_fk_books_fk_books_author"}; !slices.Equal(foreignKeys, want) {
		t.Errorf("foreign key operations = %v, want %v", foreignKeys, want)
	}

	// An index of a new table is planned like a missing index of a table
	// that exists, so the two can't come apart.
	existing := planFor(t, declaredRegistry(t, planAuthors), schema.Table{Name: planAuthors.Name, Columns: planAuthors.Columns})
	for _, planned := range plan.Operations {
		if planned.Operation.ID == "add_index_authors_uq_authors_email" && !reflect.DeepEqual(planned, existing.Operations[0]) {
			t.Errorf("new table: %+v\nexisting table: %+v", planned.Operation, existing.Operations[0].Operation)
		}
	}
}

// The bug this guards against: the first migration of a new database created
// the tables without their indexes, and only a second run added them.
func TestNewTablesConvergeInOneMigration(t *testing.T) {
	ctx := context.Background()
	cfg := MigrationConfig{FolderPath: filepath.Join(t.TempDir(), "migrations")}
	declared := Declared{Schemas: declaredRegistry(t, planAuthors, planBooks)}
	db := newMemoryDatabase()
	backend := Backend{Introspector: db}

	res, err := Generate(ctx, cfg, declared, backend, RunOptions{Confirm: true})
	if err != nil {
		t.Fatal(err)
	}

	// Every operation on a table comes after the table's creation.
	created := map[string]bool{}
	for _, op := range res.Migration.Up {
		if op.Kind == OpCreateTable {
			created[op.Table] = true
		} else if !created[op.Table] {
			t.Errorf("%s runs before its table exists", op.ID)
		}
	}

	// The application's own tool applies the migration.
	if err := db.ApplyMigration(ctx, MigrationRequest{Migration: *res.Migration}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []schema.Table{planAuthors, planBooks} {
		if got := db.live[want.Name]; !reflect.DeepEqual(got.Indexes, want.Indexes) || !reflect.DeepEqual(got.ForeignKeys, want.ForeignKeys) {
			t.Errorf("%s: indexes = %+v, foreign keys = %+v; want %+v and %+v", want.Name, got.Indexes, got.ForeignKeys, want.Indexes, want.ForeignKeys)
		}
	}

	res, err = Generate(ctx, cfg, declared, backend, RunOptions{Confirm: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusNoChanges {
		t.Errorf("second run: status = %s with %d operation(s), want %s", res.Status, len(res.Migration.Up), StatusNoChanges)
	}
}

// On the managed path the snapshot is built from the migration's operations.
// It has to list each index once: a table that kept its indexes next to the
// operations that add them would list them twice.
func TestSnapshotOfNewTablesMatchesTheDeclaration(t *testing.T) {
	declared := declaredRegistry(t, planAuthors, planBooks)
	plan := planFor(t, declared)
	m, err := (&DefaultMigrationGenerator{}).Generate(&ResolvedOperationSet{Operations: opsFromPlanned(plan.Operations)}, "")
	if err != nil {
		t.Fatal(err)
	}

	tables, err := applyOperationsToSnapshot(map[string]schema.Table{}, m.Up)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []schema.Table{planAuthors, planBooks} {
		if got := tables[want.Name]; !reflect.DeepEqual(got.Indexes, want.Indexes) || !reflect.DeepEqual(got.ForeignKeys, want.ForeignKeys) {
			t.Errorf("%s: indexes = %+v, foreign keys = %+v; want %+v and %+v", want.Name, got.Indexes, got.ForeignKeys, want.Indexes, want.ForeignKeys)
		}
	}

	// The next diff of that snapshot against the declaration plans nothing.
	next, issues, err := BuildPlan(RunIntrospectionFromSnapshotDiff(snapshotAsRegistry(SchemaSnapshot{Tables: tables}), declared), declared)
	if err != nil {
		t.Fatal(err)
	}
	if len(next.Operations) != 0 || len(issues) != 0 {
		t.Errorf("after the first migration: %d operation(s) and %d issue(s), want none", len(next.Operations), len(issues))
	}
}

func TestBaselineSnapshotListsEachIndexOnce(t *testing.T) {
	m := BuildBaselineMigration(map[string]schema.Table{planAuthors.Name: planAuthors, planBooks.Name: planBooks})

	tables, err := applyOperationsToSnapshot(map[string]schema.Table{}, m.Up)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []schema.Table{planAuthors, planBooks} {
		if got := tables[want.Name]; !reflect.DeepEqual(got.Indexes, want.Indexes) || !reflect.DeepEqual(got.ForeignKeys, want.ForeignKeys) {
			t.Errorf("%s: indexes = %+v, foreign keys = %+v; want %+v and %+v", want.Name, got.Indexes, got.ForeignKeys, want.Indexes, want.ForeignKeys)
		}
	}
}

// A table that reaches the generator with its indexes still on it would lose
// them without an error, so the generator refuses it, as it refuses inline
// foreign keys.
func TestGenerateRejectsInlineIndexes(t *testing.T) {
	inline := SchemaOperation{ID: createTableID(planAuthors.Name), Kind: OpCreateTable, Table: planAuthors.Name, NewTable: &planAuthors}

	for name, resolved := range map[string]*ResolvedOperationSet{
		"generated operation": {Operations: []SchemaOperation{inline}},
		"custom migration":    {Custom: []CustomMigration{{Name: "authors_by_hand", Up: []SchemaOperation{inline}}}},
	} {
		if _, err := (&DefaultMigrationGenerator{}).Generate(resolved, ""); err == nil {
			t.Errorf("%s: a create table with inline indexes was accepted", name)
		}
	}
}

// The question about a rename goes from the column that exists to the one that
// is declared. Each of its options gives the table the declared column, and
// the default one keeps the existing column too.
func TestARenameGoesFromTheExistingColumnToTheDeclaredOne(t *testing.T) {
	column := func(name string) schema.Column {
		return schema.Column{Name: name, Type: schema.ColTypeString, Length: 64, Nullable: true}
	}
	declared := declaredRegistry(t, withColumns(runUsers, column("handle")))
	report := RunIntrospectionFromSnapshotDiff(snapshotAsRegistry(SchemaSnapshot{Tables: map[string]schema.Table{
		"users": withColumns(runUsers, column("nick")),
	}}), declared)
	plan, issues, err := BuildPlan(report, declared)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Operations) != 0 || len(issues) != 1 {
		t.Fatalf("operations = %+v, issues = %+v; want one question", plan.Operations, issues)
	}
	issue := issues[0]
	if issue.ID != "rename_column_users_nick_to_handle" || issue.Description != `Column "nick" appears renamed to "handle".` || issue.Options[0].Label != "Rename nick -> handle" {
		t.Errorf("issue = %s, %s, %s", issue.ID, issue.Description, issue.Options[0].Label)
	}
	if op := issue.Options[0].Operations[0]; op.ColumnName != "nick" || op.NewColumnName != "handle" {
		t.Errorf("rename: %s to %s, want nick to handle", op.ColumnName, op.NewColumnName)
	}
	if ops := issue.Options[1].Operations; len(ops) != 2 || ops[0].ColumnName != "nick" || ops[1].Column.Name != "handle" {
		t.Errorf("drop and add: %+v, want nick dropped and handle added", ops)
	}
	if len(issue.Options) != 3 || issue.Default != 2 || issue.Options[2].Label != "Keep nick, add handle" {
		t.Fatalf("options = %+v, default %d; want a third one, the default, that keeps nick", issue.Options, issue.Default)
	}
	if ops := issue.Options[2].Operations; len(ops) != 1 || ops[0].Kind != OpAddColumn || ops[0].Column.Name != "handle" {
		t.Errorf("keep and add: %+v, want handle added", ops)
	}
}

// Several old columns match one new column. The default option adds the
// declared column and keeps every old one.
func TestAnAmbiguousRenameCanKeepTheOldColumns(t *testing.T) {
	column := func(name string) schema.Column {
		return schema.Column{Name: name, Type: schema.ColTypeString, Length: 64, Nullable: true}
	}
	declared := declaredRegistry(t, withColumns(runUsers, column("handle")))
	report := RunIntrospectionFromSnapshotDiff(snapshotAsRegistry(SchemaSnapshot{Tables: map[string]schema.Table{
		"users": withColumns(runUsers, column("nick"), column("alias")),
	}}), declared)
	plan, issues, err := BuildPlan(report, declared)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Operations) != 0 || len(issues) != 1 {
		t.Fatalf("operations = %+v, issues = %+v; want one question", plan.Operations, issues)
	}
	issue := issues[0]
	if len(issue.Options) != 2 || issue.Default != 1 || issue.Options[1].Label != "Keep the old columns, add the new ones" {
		t.Fatalf("options = %+v, default %d; want a second one, the default, that keeps the old columns", issue.Options, issue.Default)
	}
	if ops := issue.Options[0].Operations; len(ops) != 3 {
		t.Errorf("add and drop: %+v, want handle added, and nick and alias dropped", ops)
	}
	if ops := issue.Options[1].Operations; len(ops) != 1 || ops[0].Kind != OpAddColumn || ops[0].Column.Name != "handle" {
		t.Errorf("keep and add: %+v, want handle added", ops)
	}
	if strings.Contains(issue.Description, "NOT NULL") {
		t.Errorf("description = %q, want no warning about inserts", issue.Description)
	}
}

// A question that can keep an undeclared column says when the column blocks
// every insert while it stays: it is NOT NULL, has no default, and isn't
// numbered by the database. In a group, it says so for each such column.
func TestQuestionsWarnAboutBlockedInserts(t *testing.T) {
	const warning = " is NOT NULL and has no default, so every insert into users fails while it stays."
	required := func(name string) schema.Column {
		return schema.Column{Name: name, Type: schema.ColTypeInteger}
	}
	withDefault, numbered := required("nick"), required("nick")
	withDefault.Default = 0
	numbered.AutoInc = true
	handle := []schema.Column{required("handle")}
	for name, tc := range map[string]struct {
		id       string
		declared []schema.Column
		old      []schema.Column
		blocked  []string // the columns the question warns about
	}{
		"drop, required":       {"drop_column_users_nick", nil, []schema.Column{required("nick")}, []string{"nick"}},
		"drop, with a default": {"drop_column_users_nick", nil, []schema.Column{withDefault}, nil},
		"rename, required":     {"rename_column_users_nick_to_handle", handle, []schema.Column{required("nick")}, []string{"nick"}},
		"rename, with default": {"rename_column_users_nick_to_handle", handle, []schema.Column{withDefault}, nil},
		"rename, numbered":     {"rename_column_users_nick_to_handle", handle, []schema.Column{numbered}, nil},
		"group, both block":    {"rename_group_users_group_1", handle, []schema.Column{required("alias"), required("nick")}, []string{"alias", "nick"}},
		"group, one blocks":    {"rename_group_users_group_1", handle, []schema.Column{withDefault, required("alias")}, []string{"alias"}},
	} {
		declared := declaredRegistry(t, withColumns(runUsers, tc.declared...))
		_, issues, err := BuildPlan(RunIntrospectionFromSnapshotDiff(snapshotAsRegistry(SchemaSnapshot{Tables: map[string]schema.Table{
			"users": withColumns(runUsers, tc.old...),
		}}), declared), declared)
		if err != nil || len(issues) != 1 || issues[0].ID != tc.id {
			t.Errorf("%s: issues = %+v, err = %v; want %s", name, issues, err, tc.id)
			continue
		}
		got := issues[0].Description
		if n := strings.Count(got, warning); n != len(tc.blocked) {
			t.Errorf("%s: %d warnings in %q, want %d", name, n, got, len(tc.blocked))
		}
		for _, column := range tc.blocked {
			if !strings.Contains(got, `"`+column+`"`+warning) {
				t.Errorf("%s: no warning about %s in %q", name, column, got)
			}
		}
	}
}

// The generator sorts operations by ID where nothing else orders them, so an
// index or a foreign key needs an edge to each column operation it depends on.
func TestIndexesAndForeignKeysAreOrderedAroundTheirColumns(t *testing.T) {
	column := func(name string) *schema.Column {
		return &schema.Column{Name: name, Type: schema.ColTypeString, Length: 36}
	}
	index := func(columns ...string) *schema.Index { return &schema.Index{Name: "x", Columns: columns} }
	key := func(column, ref string) *schema.ForeignKey {
		return &schema.ForeignKey{Name: "f", Columns: []string{column}, RefTable: "authors", RefColumns: []string{ref}}
	}
	// The IDs sort against the order each case needs.
	for name, tc := range map[string][]SchemaOperation{
		"an index is dropped before its renamed column":       {{ID: "2", Kind: OpDropIndex, Table: "books", IndexName: "x", Index: index("isbn", "nick")}, {ID: "1", Kind: OpRenameColumn, Table: "books", ColumnName: "nick", NewColumnName: "handle"}},
		"an index is dropped before its dropped column":       {{ID: "2", Kind: OpDropIndex, Table: "books", IndexName: "x", Index: index("nick")}, {ID: "1", Kind: OpDropColumn, Table: "books", ColumnName: "nick"}},
		"an index is dropped before its altered column":       {{ID: "2", Kind: OpDropIndex, Table: "books", IndexName: "x", Index: index("nick")}, {ID: "1", Kind: OpAlterColumn, Table: "books", Column: column("nick")}},
		"an index is added after its renamed column":          {{ID: "2", Kind: OpRenameColumn, Table: "books", ColumnName: "nick", NewColumnName: "handle"}, {ID: "1", Kind: OpAddIndex, Table: "books", Index: index("handle")}},
		"an index is added after its new column":              {{ID: "2", Kind: OpAddColumn, Table: "books", Column: column("handle")}, {ID: "1", Kind: OpAddIndex, Table: "books", Index: index("handle")}},
		"an index is added after its altered column":          {{ID: "2", Kind: OpAlterColumn, Table: "books", Column: column("handle")}, {ID: "1", Kind: OpAddIndex, Table: "books", Index: index("handle")}},
		"an index is dropped before its new definition":       {{ID: "2", Kind: OpDropIndex, Table: "books", IndexName: "x", Index: index("isbn")}, {ID: "1", Kind: OpAddIndex, Table: "books", Index: index("title")}},
		"a foreign key is dropped before its dropped column":  {{ID: "2", Kind: OpDropForeignKey, Table: "books", ForeignKeyName: "f", ForeignKey: key("author_id", "id")}, {ID: "1", Kind: OpDropColumn, Table: "books", ColumnName: "author_id"}},
		"a foreign key is dropped before the column it names": {{ID: "2", Kind: OpDropForeignKey, Table: "books", ForeignKeyName: "f", ForeignKey: key("author_id", "code")}, {ID: "1", Kind: OpDropColumn, Table: "authors", ColumnName: "code"}},
		"a foreign key is added after its new column":         {{ID: "2", Kind: OpAddColumn, Table: "books", Column: column("author_id")}, {ID: "1", Kind: OpAddForeignKey, Table: "books", ForeignKey: key("author_id", "id")}},
		"a foreign key is added after the column it names":    {{ID: "2", Kind: OpAddColumn, Table: "authors", Column: column("code")}, {ID: "1", Kind: OpAddForeignKey, Table: "books", ForeignKey: key("author_id", "code")}},
		"a foreign key is dropped before its new definition":  {{ID: "2", Kind: OpDropForeignKey, Table: "books", ForeignKeyName: "f", ForeignKey: key("author_id", "id")}, {ID: "1", Kind: OpAddForeignKey, Table: "books", ForeignKey: key("author_id", "id")}},
	} {
		m, err := (&DefaultMigrationGenerator{}).Generate(&ResolvedOperationSet{Operations: tc}, "0001")
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if m.Up[0].ID != "2" || m.Up[1].ID != "1" {
			t.Errorf("%s: order = %s, %s", name, m.Up[0].ID, m.Up[1].ID)
		}
	}

	// Operations on another table's columns are left in the order of their IDs.
	m, err := (&DefaultMigrationGenerator{}).Generate(&ResolvedOperationSet{Operations: []SchemaOperation{
		{ID: "2", Kind: OpAddColumn, Table: "authors", Column: column("handle")},
		{ID: "1", Kind: OpAddIndex, Table: "books", Index: index("handle")},
	}}, "0001")
	if err != nil || m.Up[0].ID != "1" {
		t.Errorf("another table: order starts with %+v, err = %v; want 1", m, err)
	}
}

// An empty OnDelete is FKRestrict to every driver, so the two declare the
// same key. Any other difference between two foreign keys counts.
func TestFKEqual(t *testing.T) {
	key := func(change func(*schema.ForeignKey)) schema.ForeignKey {
		fk := schema.ForeignKey{Name: "fk", Columns: []string{"author_id"}, RefTable: "authors", RefColumns: []string{"id"}}
		if change != nil {
			change(&fk)
		}
		return fk
	}
	onDelete := func(action schema.ForeignKeyAction) schema.ForeignKey {
		return key(func(fk *schema.ForeignKey) { fk.OnDelete = action })
	}
	for name, tc := range map[string]struct {
		a, b schema.ForeignKey
		want bool
	}{
		"both empty":           {key(nil), key(nil), true},
		"empty and restrict":   {key(nil), onDelete(schema.FKRestrict), true},
		"both cascade":         {onDelete(schema.FKCascade), onDelete(schema.FKCascade), true},
		"empty and cascade":    {key(nil), onDelete(schema.FKCascade), false},
		"empty and set null":   {key(nil), onDelete(schema.FKSetNull), false},
		"restrict and cascade": {onDelete(schema.FKRestrict), onDelete(schema.FKCascade), false},
		"another name":         {key(nil), key(func(fk *schema.ForeignKey) { fk.Name = "other" }), false},
		"another column":       {key(nil), key(func(fk *schema.ForeignKey) { fk.Columns = []string{"editor_id"} }), false},
		"another table":        {key(nil), key(func(fk *schema.ForeignKey) { fk.RefTable = "editors" }), false},
		"another reference":    {key(nil), key(func(fk *schema.ForeignKey) { fk.RefColumns = []string{"email"} }), false},
	} {
		if got := fkEqual(tc.a, tc.b); got != tc.want {
			t.Errorf("%s: fkEqual = %v, want %v", name, got, tc.want)
		}
		if got := fkEqual(tc.b, tc.a); got != tc.want {
			t.Errorf("%s, the other way round: fkEqual = %v, want %v", name, got, tc.want)
		}
	}
}
