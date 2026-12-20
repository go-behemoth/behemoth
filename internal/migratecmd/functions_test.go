package migratecmd

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth/migration"
	"github.com/go-behemoth/behemoth/schema"
)

// Only a terminal is asked: not a pipe, a regular file or os.DevNull. A
// reader that is not a file is read as answers.
func TestAnswerer(t *testing.T) {
	if answerer(nil) != nil {
		t.Error("nil input: want nobody to ask")
	}
	r := strings.NewReader("1\n")
	if answerer(r) != io.Reader(r) {
		t.Error("a reader that is not a file: want it read")
	}

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	regular, err := os.Create(filepath.Join(t.TempDir(), "answers"))
	if err != nil {
		t.Fatal(err)
	}
	defer regular.Close()
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	for name, f := range map[string]*os.File{"a pipe": pr, "a regular file": regular, "os.DevNull": null} {
		if answerer(f) != nil {
			t.Errorf("%s: want nobody to ask", name)
		}
	}
}

func TestDescribe(t *testing.T) {
	for want, op := range map[string]migration.SchemaOperation{
		"create table users":             {Kind: migration.OpCreateTable, Table: "users"},
		"add column users.plan":          {Kind: migration.OpAddColumn, Table: "users", Column: &schema.Column{Name: "plan"}},
		"alter column users.name":        {Kind: migration.OpAlterColumn, Table: "users", Column: &schema.Column{Name: "name"}},
		"drop column users.plan":         {Kind: migration.OpDropColumn, Table: "users", ColumnName: "plan"},
		"rename column users.a to b":     {Kind: migration.OpRenameColumn, Table: "users", ColumnName: "a", NewColumnName: "b"},
		"add index idx on users":         {Kind: migration.OpAddIndex, Table: "users", Index: &schema.Index{Name: "idx"}},
		"drop index idx on users":        {Kind: migration.OpDropIndex, Table: "users", IndexName: "idx"},
		"add foreign key fk on sessions": {Kind: migration.OpAddForeignKey, Table: "sessions", ForeignKey: &schema.ForeignKey{Name: "fk"}},
		"drop foreign key fk on users":   {Kind: migration.OpDropForeignKey, Table: "users", ForeignKeyName: "fk"},
		"drop table users":               {Kind: migration.OpDropTable, Table: "users"},
		"add_index users":                {Kind: migration.OpAddIndex, Table: "users"}, // a malformed operation still gets a line
	} {
		if got := describe(op); got != want {
			t.Errorf("describe(%s) = %q, want %q", op.Kind, got, want)
		}
	}
}
