package service

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runOn runs the program with args against db. The tests in tests/service run
// the commands on PostgreSQL and MySQL.
func runOn(t *testing.T, db *testDatabase, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	db.events = &events{}
	var out, errOut bytes.Buffer
	code = run(t.Context(), args, nil, noCgroup, nil, &out, &errOut, db.parts())
	return code, out.String(), errOut.String()
}

// migrationFile is a file whose database section names the connection string
// in dir. None of its other secrets exist, the URL of the key-value storage
// included: a migration doesn't need them.
func migrationFile(t *testing.T, dir, migration string) string {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dsn"), []byte("the-dsn"), 0o600))
	return writeFile(t, fileWith(map[string]string{
		"secrets":   "{dir: " + dir + "/nowhere}",
		"mail":      "{url: https://m.example.com, secret: {file: " + dir + "/nowhere}}",
		"database":  "{adapter: test, dsn: {file: " + dir + "/dsn}}",
		"key_value": "{adapter: test, url: {file: " + dir + "/nowhere}}",
		"migration": migration,
	}))
}

// generate reads the connection string and no other secret, writes the
// migration to the folder, and closes the database.
func TestGenerateWritesToTheFolder(t *testing.T) {
	dir := t.TempDir()
	folder := filepath.Join(dir, "migrations")
	path := migrationFile(t, dir, "{path: generate_only, folder: "+folder+"}")

	db := &testDatabase{empty: true}
	code, stdout, stderr := runOn(t, db, "generate", "-config", path, "-confirm")
	require.Equal(t, 0, code, stderr)
	assert.Contains(t, stdout, "create table users")
	assert.Equal(t, "the-dsn", db.dsn)
	assert.Equal(t, []string{"database closed"}, db.events.all())
	written, err := filepath.Glob(filepath.Join(folder, "0001_*.json"))
	require.NoError(t, err)
	assert.Len(t, written, 1)
}

// A command that doesn't apply to the file's path names the key to change and
// the command to use, and opens no database.
func TestMigrationCommandsFollowThePath(t *testing.T) {
	for name, tc := range map[string]struct {
		command, migration, want string
	}{
		"generate with managed": {"generate", "",
			`behemothd generate: migration.path is "managed", which writes no files. "behemothd migrate" shows the next migration`},
		"migrate with generate_only": {"migrate", "{path: generate_only, folder: /migrations}",
			`behemothd migrate: migration.path is "generate_only", so a tool of your own applies the migrations, from the scripts that "behemothd generate" writes`},
	} {
		t.Run(name, func(t *testing.T) {
			db := &testDatabase{openErr: errors.New("the database was opened")}
			code, stdout, stderr := runOn(t, db, tc.command, "-config", migrationFile(t, t.TempDir(), tc.migration), "-confirm")
			assert.Equal(t, 1, code)
			assert.Empty(t, stdout)
			assert.True(t, strings.HasPrefix(stderr, tc.want), stderr)
		})
	}
}

// Each problem of the file is on a line of its own that starts with the file,
// as in the output of config validate.
func TestMigrateReportsAFileItCantUse(t *testing.T) {
	path := writeFile(t, fileWith(map[string]string{"router": "", "session": "{fresh_age: -1s}"}))
	code, stdout, stderr := runWith([]string{"migrate", "-config", path})
	assert.Equal(t, 1, code)
	assert.Empty(t, stdout)
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	require.Len(t, lines, 3, stderr)
	assert.Equal(t, "behemothd migrate: the configuration can't be used:", lines[0])
	for _, line := range lines[1:] {
		assert.True(t, strings.HasPrefix(line, path+": "), line)
	}
}

func TestMigrateReportsADatabaseItCantOpen(t *testing.T) {
	db := &testDatabase{openErr: errors.New("connection refused for the-dsn")}
	code, _, stderr := runOn(t, db, "migrate", "-config", migrationFile(t, t.TempDir(), ""))
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "open the test database: connection refused")
	assert.NotContains(t, stderr, "the-dsn")
}

// A variable overrides a key for the migration commands too, and a problem
// with its value starts with its name.
func TestMigrateReadsTheOverrides(t *testing.T) {
	code, _, stderr := runWith([]string{"migrate", "-config", migrationFile(t, t.TempDir(), "")}, "BEHEMOTH_CONFIG__DATABASE__ADAPTER=oracle")
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "\nBEHEMOTH_CONFIG__DATABASE__ADAPTER: database.adapter: no database is named \"oracle\"")
}

func TestMigrationCommandsUseTheDefaultPath(t *testing.T) {
	for _, command := range []string{"migrate", "generate"} {
		code, _, stderr := runWith([]string{command, "-h"})
		assert.Equal(t, 0, code)
		assert.True(t, strings.HasPrefix(stderr, "Usage: behemothd "+command+" [-config file] [-confirm]"), stderr)
		assert.Contains(t, stderr, `(default "/etc/behemoth/config.yaml")`)
	}
	_, stdout, _ := runWith([]string{"help"})
	assert.Contains(t, stdout, "\n  migrate  ")
	assert.Contains(t, stdout, "\n  generate  ")
}
