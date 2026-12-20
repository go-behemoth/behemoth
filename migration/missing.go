package migration

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-behemoth/behemoth/errs"
)

// MissingTable is a declared table that a database doesn't have, or has only
// in part. Its names are the ones in the database, which differ from the
// declared ones where a table or a column has a PhysicalName.
type MissingTable struct {
	// Name is the table's name.
	Name string

	// Columns are the declared columns that the table lacks. It is empty
	// when the whole table is missing.
	Columns []string

	// Object is what the database has under Name when that isn't a table,
	// such as ObjectView. It is empty otherwise.
	Object ObjectKind
}

// String describes what is missing, such as "table two_factor_methods" or
// "columns users.username, users.display_username".
func (m MissingTable) String() string {
	switch {
	case m.Object == ObjectView:
		return fmt.Sprintf("table %s (the database has a view with this name)", m.Name)
	case m.Object != "":
		return fmt.Sprintf("table %s (the database has another object with this name)", m.Name)
	case len(m.Columns) == 0:
		return "table " + m.Name
	}
	columns := make([]string, len(m.Columns))
	for i, column := range m.Columns {
		columns[i] = m.Name + "." + column
	}
	if len(columns) == 1 {
		return "column " + columns[0]
	}
	return "columns " + strings.Join(columns, ", ")
}

// MissingTables returns the declared tables and columns that the database
// lacks, sorted by the table's declared name, or nothing when it has them
// all. A program can call it before engine.Boot, and refuse to start on a database
// that still needs a migration. Without the check, the first request that
// uses the missing table fails.
//
// It works on both migration paths and for every application, since it reads
// the live database and not the record of the migrations. Of backend it uses
// the Introspector alone. It changes nothing.
//
// MissingTables looks for names only. It doesn't report these differences,
// and [Generate] on PathGenerateOnly reports the first two:
//
//   - a column with another type, length, default, or nullability
//   - an index or a foreign key that is missing
//   - a table or a column that nothing declares. A database that a newer
//     version of the application migrated therefore has no missing tables
//     for an older one.
//
// A nil Declared.Schemas or Backend.Introspector is a configuration error. A
// database that can't be read is an error of code
// errs.CodeMigrationIntrospectionFailed.
func MissingTables(ctx context.Context, declared Declared, backend Backend) ([]MissingTable, error) {
	const op = "Migration.MissingTables"
	if err := checkInputs(op, declared, backend); err != nil {
		return nil, err
	}
	var missing []MissingTable
	for _, table := range declared.Schemas.All() {
		live, err := backend.Introspector.Introspect(ctx, table.Name)
		if err != nil {
			return nil, errs.NewMigrationError(op, errs.CodeMigrationIntrospectionFailed, fmt.Errorf("table %q: %w", table.Name, err))
		}
		found := MissingTable{Name: orDefault(table.PhysicalName, table.Name)}
		switch {
		case !live.Exists:
			missing = append(missing, found)
			continue
		case live.Kind != ObjectTable:
			found.Object = live.Kind
			missing = append(missing, found)
			continue
		}
		// An introspector returns the columns under their names in the
		// database.
		has := make(map[string]bool, len(live.Schema.Columns))
		for _, column := range live.Schema.Columns {
			has[column.Name] = true
		}
		for _, column := range table.Columns {
			if name := orDefault(column.PhysicalName, column.Name); !has[name] {
				found.Columns = append(found.Columns, name)
			}
		}
		if len(found.Columns) > 0 {
			missing = append(missing, found)
		}
	}
	return missing, nil
}
