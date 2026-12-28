package lab

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// empty starts a system as StartsEmpty does, on the first combination of the flags.
func empty(t *testing.T) *Lab {
	t.Helper()
	// l := &Lab{TB: t, t: t, running: newRunning()}
	l := newLab(t)
	components := chosen.combinations[0]
	StartsEmpty(&components)
	l.start(components)
	return l
}

// A scenario that forgets a step of StartsEmpty learns which one.
func TestEmptySystem(t *testing.T) {
	l := empty(t)
	assert.Contains(t, ends(t, l, func() { l.SignUp() }), "no replica runs yet")
	assert.Contains(t, ends(t, l, func() { l.Kill(1) }), "doesn't run yet")
	assert.Contains(t, ends(t, l, func() { l.Freeze(1) }), "doesn't run")
	assert.Contains(t, ends(t, l, func() { l.PauseMigration(100_000, 1) }), "has not come to statement 100000")

	l = started(t)
	assert.Contains(t, ends(t, l, func() { l.Migrate() }), "pass StartsEmpty")
	l.stopAll(t)
}

// The older release has fewer tables and columns, so its replicas run without the
// migration of the current one.
func TestOlderRelease(t *testing.T) {
	names := func(p plugins) (names []string) {
		for _, one := range p.list {
			names = append(names, one.Meta().Name)
		}
		return names
	}
	assert.Subset(t, names(newPlugins(false)), newerPlugins)
	older := names(newPlugins(false).older())
	assert.Contains(t, older, "emailpassword")
	for _, name := range newerPlugins {
		assert.NotContains(t, older, name)
	}
}

// A request may lose a deadlock only while a migration runs, on a database that has
// M73. Its answer and its line in the log are nothing wrong then. Every other error is.
func TestDeadlockWithAMigration(t *testing.T) {
	now := time.Now()
	line := func(at time.Time, text string) map[string]any {
		return map[string]any{"time": at.Format(time.RFC3339Nano), "level": "ERROR", "error": text}
	}
	const lost = "SessionManager.Create: Error 1213 (40001): Deadlock found when trying to get lock"
	failed := &Answer{Status: 500, Code: "database_error"}
	for name, has := range map[string]bool{"sql/mysql": true, "bun/sqlserver": true, "sql/postgres": false, "sql/sqlite": false, "mongo": false} {
		// l := &Lab{TB: t, t: t, running: newRunning()}
		l := newLab(t)
		l.name = name
		done := make(chan struct{})
		l.alters(done)
		assert.Equal(t, has, l.lostDeadlock(failed, now, time.Now()), name)
		assert.Equal(t, has, l.deadlockLine(line(time.Now(), lost)), name)
		assert.False(t, l.lostDeadlock(failed, now.Add(-time.Minute), now.Add(-time.Second)), "before the migration")
		assert.False(t, l.lostDeadlock(&Answer{Status: 503, Code: "server_busy"}, now, time.Now()), "another answer")
		assert.False(t, l.deadlockLine(line(time.Now(), "Error 1146 (42S02): Table 'accounts' doesn't exist")), "another error")
		assert.False(t, l.deadlockLine(map[string]any{"error": lost}), "a line without a time")
		close(done)
		assert.Eventually(t, func() bool { at := time.Now(); return !l.mayLoseDeadlock(at, at) }, time.Second, time.Millisecond, name)
		assert.False(t, l.deadlockLine(line(time.Now().Add(2*time.Second), lost)), "long after the migration")
	}
}

// What a migration logs is checked and kept like the log of a replica.
func TestMigrationLogs(t *testing.T) {
	l := empty(t)
	l.Migrate()
	_, _ = l.migrations[0].lines.Write([]byte(`{"level":"ERROR","msg":"broken"}`))
	heard := &complaints{TB: t}
	l.TB = heard
	l.checkLogs()
	l.TB = t
	require.Len(t, heard.found, 1)
	assert.Contains(t, heard.found[0], "migration 1 logged an error")

	folder := t.TempDir()
	require.NoError(t, l.saveArtifacts(folder, "the command"))
	saved, err := os.ReadFile(filepath.Join(folder, "migration-1.log"))
	require.NoError(t, err)
	assert.Contains(t, string(saved), logMigrated)
}
