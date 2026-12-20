package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/migration"
)

// Each section that Validate accepts gives settings that engine.Prepare
// accepts too.
func TestMigrationSection(t *testing.T) {
	managed := migration.MigrationConfig{Path: migration.PathManaged, NoFolder: true}
	for name, tc := range map[string]struct {
		section Migration
		want    migration.MigrationConfig
	}{
		"empty":         {Migration{}, managed},
		"managed":       {Migration{Path: migration.PathManaged}, managed},
		"leave":         {Migration{Leave: []string{"alter_column_users_plan"}}, managed},
		"generate_only": {Migration{Path: migration.PathGenerateOnly, Folder: "/migrations"}, migration.MigrationConfig{Path: migration.PathGenerateOnly, FolderPath: "/migrations"}},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, tc.section.Validate())
			got := tc.section.migrationConfig()
			assert.Equal(t, tc.want, got)
			_, err := engine.Prepare(nil, engine.PrepareConfig{Migration: got})
			require.NoError(t, err)
		})
	}
}

func TestMigrationSectionRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		section Migration
		want    string
	}{
		"a folder with the default path": {Migration{Folder: "/migrations"}, `folder is set, and the path "managed" writes no files`},
		"a folder with managed":          {Migration{Path: migration.PathManaged, Folder: "/migrations"}, `folder is set, and the path "managed" writes no files`},
		"generate_only without a folder": {Migration{Path: migration.PathGenerateOnly}, `folder is empty: name the directory that the path "generate_only" writes the scripts to`},
		"leave with generate_only": {Migration{Path: migration.PathGenerateOnly, Folder: "/migrations", Leave: []string{"a"}},
			`leave is set, and the path "generate_only" keeps its answers in draft.json in the folder`},
		"an unknown path": {Migration{Path: "manged"}, `path is "manged"; use "managed" or "generate_only"`},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.section.Validate()
			assert.ErrorContains(t, err, tc.want)
			assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
		})
	}
}
