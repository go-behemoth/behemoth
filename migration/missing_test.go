package migration

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/schema"
)

// objectIntrospector is a database that has an object of kind under every
// name, or that fails with err.
type objectIntrospector struct {
	fakeIntrospector
	kind ObjectKind
	err  error
}

func (o objectIntrospector) Introspect(context.Context, string) (IntrospectedTable, error) {
	return IntrospectedTable{Kind: o.kind, Exists: true}, o.err
}

func descriptions(missing []MissingTable) []string {
	out := []string{}
	for _, m := range missing {
		out = append(out, m.String())
	}
	return out
}

func TestMissingTables(t *testing.T) {
	id := schema.Column{Name: "id", Type: schema.ColTypeInteger, PrimaryKey: true}
	email := schema.Column{Name: "email", PhysicalName: "email_address", Type: schema.ColTypeString, Length: 255}
	members := schema.Table{Name: "members", PhysicalName: "app_members", Columns: []schema.Column{id, email, nickname}}
	notes := schema.Table{Name: "notes", Columns: []schema.Column{id}}
	// live is a table as an introspector returns it: names of the database.
	live := func(columns ...string) schema.Table {
		var table schema.Table
		for _, name := range columns {
			table.Columns = append(table.Columns, schema.Column{Name: name, Type: schema.ColTypeText})
		}
		return table
	}

	for name, tc := range map[string]struct {
		introspector SchemaIntrospector
		want         []string
	}{
		"an empty database": {fakeIntrospector{}, []string{"table app_members", "table notes"}},
		"nothing missing, whatever the columns' types": {
			fakeIntrospector{tables: map[string]schema.Table{"members": live("id", "email_address", "nickname"), "notes": live("id")}}, nil},
		"tables and columns that nothing declares": {
			fakeIntrospector{tables: map[string]schema.Table{"members": live("nickname", "email_address", "id", "badge"), "notes": live("id"), "old": live("id")}}, nil},
		"a column": {
			fakeIntrospector{tables: map[string]schema.Table{"members": live("id", "email_address"), "notes": live("id")}},
			[]string{"column app_members.nickname"}},
		"a column under its declared name only": {
			fakeIntrospector{tables: map[string]schema.Table{"members": live("id", "email"), "notes": live("id")}},
			[]string{"columns app_members.email_address, app_members.nickname"}},
		"a table and a column": {
			fakeIntrospector{tables: map[string]schema.Table{"members": live("email_address", "nickname")}},
			[]string{"column app_members.id", "table notes"}},
		"a view": {objectIntrospector{kind: ObjectView}, []string{
			"table app_members (the database has a view with this name)", "table notes (the database has a view with this name)"}},
		"another object": {objectIntrospector{kind: ObjectOther}, []string{
			"table app_members (the database has another object with this name)", "table notes (the database has another object with this name)"}},
	} {
		t.Run(name, func(t *testing.T) {
			declared := Declared{Schemas: declaredRegistry(t, members, notes)}
			missing, err := MissingTables(context.Background(), declared, Backend{Introspector: tc.introspector})
			if err != nil {
				t.Fatal(err)
			}
			if got := descriptions(missing); !slices.Equal(got, tc.want) {
				t.Errorf("missing = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMissingTablesFails(t *testing.T) {
	declared := Declared{Schemas: declaredRegistry(t, planAuthors)}
	for name, tc := range map[string]struct {
		declared Declared
		backend  Backend
	}{
		"no declared schema": {Declared{}, Backend{Introspector: fakeIntrospector{}}},
		"no introspector":    {declared, Backend{}},
	} {
		if _, err := MissingTables(context.Background(), tc.declared, tc.backend); !errs.IsCategory(err, errs.CategoryConfiguration) {
			t.Errorf("%s: err = %v, want a configuration error", name, err)
		}
	}

	// A database that can't be read isn't one without tables.
	down := errors.New("connection refused")
	missing, err := MissingTables(context.Background(), declared, Backend{Introspector: objectIntrospector{err: down}})
	if !errs.IsCode(err, errs.CodeMigrationIntrospectionFailed) || !errors.Is(err, down) || !strings.Contains(err.Error(), planAuthors.Name) || missing != nil {
		t.Errorf("missing = %v, err = %v; want introspection_failed that wraps the cause and names the table", missing, err)
	}
}
