package engine

import (
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/migration"
)

// Prepare refuses settings that don't go with MigrationConfig.NoFolder, so an
// application learns of them when it starts and not at its next migration.
func TestPrepareChecksTheMigrationConfig(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  PrepareConfig
		says string
	}{
		"a folder":           {PrepareConfig{Migration: migration.MigrationConfig{Path: migration.PathManaged, NoFolder: true, FolderPath: "migrations"}}, "FolderPath"},
		"the default path":   {PrepareConfig{Migration: migration.MigrationConfig{NoFolder: true}}, `Path is "generate_only"`},
		"a custom migration": {PrepareConfig{Migration: migration.MigrationConfig{Path: migration.PathManaged, NoFolder: true}, Migrations: []migration.CustomMigration{{Name: "backfill_names"}}}, "backfill_names"},
	} {
		_, err := Prepare(nil, tc.cfg)
		if !errs.IsCategory(err, errs.CategoryConfiguration) || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: err = %v, want a configuration error that says %q", name, err, tc.says)
		}
	}

	app, err := Prepare(nil, PrepareConfig{Migration: migration.MigrationConfig{Path: migration.PathManaged, NoFolder: true}})
	if err != nil {
		t.Fatal(err)
	}
	if !app.Migration.NoFolder || app.Migration.FolderPath != "" {
		t.Errorf("Migration = %+v, want NoFolder kept and no folder path", app.Migration)
	}
}
