package migration

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/schema"
)

func keyColumn(name string, typ schema.ColumnType) schema.Column {
	c := schema.Column{Name: name, Type: typ, PrimaryKey: true}
	if typ == schema.ColTypeString {
		c.Length = 36
	}
	return c
}

func plainColumn(name string, typ schema.ColumnType) schema.Column {
	c := keyColumn(name, typ)
	c.PrimaryKey = false
	return c
}

func badges(columns ...schema.Column) schema.Table {
	return schema.Table{Name: "badges", Columns: columns}
}

// Behemoth can rename a column of a primary key. Every other change of a key
// is refused before anything is planned: a driver would add a second key,
// which most databases refuse, or report success and leave the key as it was.
func TestAPrimaryKeyCanOnlyBeRenamed(t *testing.T) {
	const str, num = schema.ColTypeString, schema.ColTypeInteger
	id, code, tenant := keyColumn("id", str), keyColumn("code", str), keyColumn("tenant_id", str)
	label := plainColumn("label", num)

	for name, tc := range map[string]struct {
		existing, declared schema.Table
		generateOnly       bool   // the existing table is read from a database, where undeclared columns aren't tracked
		refused            string // what the error says; "" = planned
		question           string // the ID of the one question; "" = none
	}{
		"unchanged":                                        {existing: badges(id, label), declared: badges(id, label)},
		"renamed":                                          {existing: badges(id, label), declared: badges(code, label), question: "rename_column_badges_id_to_code"},
		"one of two renamed":                               {existing: badges(id, keyColumn("n", num)), declared: badges(code, keyColumn("n", num)), question: "rename_column_badges_id_to_code"},
		"another type":                                     {existing: badges(id, label), declared: badges(keyColumn("badge_no", num), label), refused: `badges: the primary key changes from "id" to "badge_no"`},
		"moved to an existing column":                      {existing: badges(id, plainColumn("code", str)), declared: badges(plainColumn("id", str), code), refused: `badges: the primary key changes from "id" to "code"`},
		"extended with a new column":                       {existing: badges(id), declared: badges(id, tenant), refused: `badges: the primary key changes from "id" to "id", "tenant_id"`},
		"extended with an existing one":                    {existing: badges(id, plainColumn("code", str)), declared: badges(id, code), refused: `from "id" to "id", "code"`},
		"split in two":                                     {existing: badges(id), declared: badges(code, tenant), refused: `from "id" to "code", "tenant_id"`},
		"two that match one":                               {existing: badges(id, tenant), declared: badges(code), refused: `from "id", "tenant_id" to "code"`},
		"two renamed at once":                              {existing: badges(id, tenant), declared: badges(code, keyColumn("org_id", str)), refused: `from "id", "tenant_id" to "code", "org_id"`},
		"one of two no longer declared":                    {existing: badges(id, keyColumn("n", num)), declared: badges(id), refused: `from "id", "n" to "id"`},
		"no longer a key":                                  {existing: badges(id), declared: badges(plainColumn("id", str)), refused: `from "id" to none`},
		"no longer declared":                               {existing: badges(id, label), declared: badges(label), question: "drop_column_badges_id"},
		"none before, a new column":                        {existing: badges(label), declared: badges(id, label)},
		"none before, two new columns":                     {existing: badges(label), declared: badges(id, keyColumn("n", num), label), refused: `from none to "id", "n"`},
		"none before, an existing one":                     {existing: badges(plainColumn("id", str)), declared: badges(id), refused: `from none to "id"`},
		"none before, an existing one beside a new column": {existing: badges(plainColumn("id", str)), declared: badges(id, label), refused: `from none to "id"`},
		"generate-only, the app's own":                     {generateOnly: true, existing: badges(id, label), declared: badges(label)},
		"generate-only, one of two":                        {generateOnly: true, existing: badges(id, keyColumn("n", num)), declared: badges(id)},
		"generate-only, beside its own":                    {generateOnly: true, existing: badges(keyColumn("n", num)), declared: badges(id), refused: `from "n" to "id"`},
		"generate-only, renamed":                           {generateOnly: true, existing: badges(code), declared: badges(id), question: "rename_column_badges_code_to_id"},
		"generate-only, another is a key":                  {generateOnly: true, existing: badges(code, plainColumn("id", str)), declared: badges(id), refused: `from "code" to "id"`},
	} {
		declared := declaredRegistry(t, tc.declared)
		report := RunIntrospectionFromSnapshotDiff(snapshotAsRegistry(SchemaSnapshot{Tables: map[string]schema.Table{"badges": tc.existing}}), declared)
		if tc.generateOnly {
			var err error
			db := newMemoryDatabase()
			db.live = map[string]schema.Table{"badges": tc.existing}
			if report, err = RunIntrospection(context.Background(), declared, db, false); err != nil {
				t.Fatal(err)
			}
		}
		plan, issues, err := BuildPlan(report, declared)
		if tc.refused != "" {
			if !errs.IsCode(err, errs.CodeMigrationPrimaryKeyChange) || !strings.Contains(err.Error(), tc.refused+". The only change") {
				t.Errorf("%s: err = %v, want a refusal with %q", name, err, tc.refused)
			}
			if plan != nil || issues != nil {
				t.Errorf("%s: plan = %+v, issues = %+v; want neither with the error", name, plan, issues)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: err = %v, want a plan", name, err)
			continue
		}
		if (tc.question == "" && len(issues) != 0) || (tc.question != "" && (len(issues) != 1 || issues[0].ID != tc.question)) {
			t.Errorf("%s: issues = %+v, want %q", name, issues, tc.question)
		}
	}
}

// The error names every table whose key changes, in the order of their names.
func TestTheKeyErrorNamesEveryTable(t *testing.T) {
	var before, after []schema.Table
	var want []string
	for i := range 20 { // enough that a map almost never yields them in order
		name := fmt.Sprintf("t%02d", i)
		want = append(want, name+`: the primary key changes from "id" to "no"`)
		before = append(before, schema.Table{Name: name, Columns: []schema.Column{keyColumn("id", schema.ColTypeString)}})
		after = append(after, schema.Table{Name: name, Columns: []schema.Column{keyColumn("no", schema.ColTypeInteger)}})
	}
	declared := declaredRegistry(t, after...)
	_, _, err := BuildPlan(RunIntrospectionFromSnapshotDiff(declaredRegistry(t, before...), declared), declared)
	if err == nil || !strings.Contains(err.Error(), strings.Join(want, "; ")+". ") {
		t.Errorf("err = %v, want it to hold %q", err, want)
	}
}

// The question about a renamed key column has the rename as its one option,
// and suggests nothing: Enter at the prompt asks again, and
// RunOptions.Leave can't pick the rename.
func TestTheQuestionAboutARenamedKeySuggestsNothing(t *testing.T) {
	const id = "rename_column_badges_id_to_code"
	before := badges(keyColumn("id", schema.ColTypeString))
	numbered := schema.Column{Name: "id", Type: schema.ColTypeInteger, PrimaryKey: true, AutoInc: true}
	after := badges(keyColumn("code", schema.ColTypeString))
	declared := declaredRegistry(t, after)
	_, issues, err := BuildPlan(RunIntrospectionFromSnapshotDiff(declaredRegistry(t, before), declared), declared)
	if err != nil || len(issues) != 1 {
		t.Fatalf("issues = %+v, err = %v; want one question", issues, err)
	}
	q := issues[0]
	if len(q.Options) != 1 || q.Options[0].Label != "Rename id -> code" || q.Default != NoDefault {
		t.Fatalf("options = %+v, default %d; want the rename alone, and no default", q.Options, q.Default)
	}
	if ops := q.Options[0].Operations; len(ops) != 1 || ops[0].Kind != OpRenameColumn || ops[0].ColumnName != "id" || ops[0].NewColumnName != "code" {
		t.Errorf("operations = %+v, want id renamed to code", ops)
	}
	if want := `Column "id" appears renamed to "code". It is in the primary key`; !strings.HasPrefix(q.Description, want) || strings.Contains(q.Description, "NOT NULL") {
		t.Errorf("description = %q, want %q and nothing about inserts", q.Description, want)
	}

	var out strings.Builder
	file := NewFilePresenter(filepath.Join(t.TempDir(), draftFileName))
	resolved, err := ResolveIssues(context.Background(), &MigrationPlan{}, issues, NewPromptPresenter(file, strings.NewReader("\n1\n"), &out), true)
	if err != nil || len(resolved.Operations) != 1 {
		t.Fatalf("prompt: operations = %+v, err = %v; want the rename", resolved, err)
	}
	if want := "  1) Rename id -> code\nAnswer: Answer 1 for the only option, or stop the command to change nothing.\nAnswer: "; !strings.Contains(out.String(), want) {
		t.Errorf("prompt = %q, want %q", out.String(), want)
	}

	// A key that the database numbers doesn't block inserts, so the rule for
	// blocked inserts alone would let Leave settle its question.
	for name, key := range map[string]schema.Column{"a string key": before.Columns[0], "a numbered key": numbered} {
		r := newNoFolderRun(t, newMemoryDatabase(), badges(named("code", key)))
		r.before(badges(key))
		res, err := r.migrateWith(RunOptions{Leave: []string{id}})
		if !errs.IsCode(err, errs.CodeMigrationUnresolvedIssues) || len(res.Questions) != 1 || len(r.db.applied) != 0 {
			t.Errorf("%s, in Leave: result = %+v, err = %v; want a stop", name, res, err)
		}
		res, err = r.migrateWith(RunOptions{Answers: map[string]string{id: "Rename id -> code"}})
		if err != nil || res.Status != StatusApplied || columnNames(r.db.live["badges"]) != "code" {
			t.Errorf("%s, answered: result = %+v, err = %v, columns = %s; want the key renamed", name, res, err, columnNames(r.db.live["badges"]))
		}
	}
}
