package lab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/migration"
	"github.com/go-behemoth/behemoth/storage/adapters"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/tests/testutils"
)

// StartsEmpty starts the system as it is before its first deployment: the
// database has no tables, and no replica runs. Migrate creates the tables, and
// Restart starts a replica.
//
// Until Update, the migrations and the replicas are those of an older release,
// which lacks the plugins username, phonenumber, twofactor, and oauth. There is no
// gateway, because it needs the addresses of the replicas at its start. MongoDB
// has no migrations, so a scenario with this is skipped there.
func StartsEmpty(c *combination) { c.empty, c.gateway = true, gatewayNone }

// newerPlugins are the plugins that the older release lacks. They add columns to
// a table with users, indexes, foreign keys, and tables.
var newerPlugins = []string{"username", "phonenumber", "twofactor", "oauth"}

// older removes the plugins that the older release lacks.
func (p plugins) older() plugins {
	p.list = slices.DeleteFunc(p.list, func(one core.Plugin) bool { return slices.Contains(newerPlugins, one.Meta().Name) })
	return p
}

// Update makes the migrations and the replicas that start from now on those of the
// current release. Run its migration first, and then Restart each replica.
func (l *Lab) Update() {
	l.Helper()
	l.timeline.note("there is a new release")
	l.cfg.Older = false
}

// The lines that a migration logs.
const (
	logMigrated = "lab: migrated"          // with the result
	logWaiting  = "lab: the program waits" // before the statement that KillMigration names
)

// migrate brings the database to the schema of the release that cfg names, as
// "behemothd migrate -confirm" does.
func migrate(ctx context.Context, cfg systemConfig, logger telemetry.Logger) error {
	database, ok := databaseNamed(cfg.Database)
	if !ok {
		return fmt.Errorf("no database %q", cfg.Database)
	}
	release := newPlugins(cfg.NoEvents)
	if cfg.Older {
		release = release.older()
	}
	app, err := engine.Prepare(release.list, engine.PrepareConfig{Migration: migration.MigrationConfig{Path: migration.PathManaged, NoFolder: true}})
	if err != nil {
		return err
	}
	faults := &testutils.SQLFaults{}
	if cfg.HangAt > 0 {
		faults.HangAt(cfg.HangAt, func() {
			logger.Info(ctx, logWaiting, nil)
			if cfg.HangFor > 0 {
				time.AfterFunc(cfg.HangFor, faults.Restore)
			}
		})
	}
	opened, err := database.OpenWithFaults(cfg.DSN, app.Resolver, faults)
	if err != nil {
		return err
	}
	defer opened.Close()
	result, err := migration.Migrate(ctx, app.Migration, app.Declared(), opened.Migration, migration.RunOptions{
		Confirm: true, Telemetry: telemetry.New(logger, nil, nil),
	})
	if err != nil {
		return err
	}
	logger.Info(ctx, logMigrated, behemoth.M{"status": string(result.Status)})
	return nil
}

// Migration is a program that migrates the database, as "behemothd migrate
// -confirm" does. It runs in a process or a container of its own, like a replica.
type Migration struct {
	l       *Lab
	name    string
	lines   *logLines
	process *process
	waits   chan struct{} // closed when it waits before a statement
}

// StartMigration starts a migration to the current release, or to the older one
// before Update. Pass StartsEmpty to Run.
func (l *Lab) StartMigration() *Migration {
	l.Helper()
	return l.startMigration(0, 0)
}

// PauseMigration starts a migration that stops for d before it sends its statement
// number n, counted from 1, and then goes on. It returns once the migration has
// stopped, and ends the test when the migration has fewer statements.
func (l *Lab) PauseMigration(n int, d time.Duration) *Migration {
	l.Helper()
	m := l.startMigration(n, d)
	select {
	case <-m.waits:
		return m
	case <-m.process.done:
	case <-time.After(startLimit):
	}
	_, err := m.Wait()
	l.Fatalf("lab: %s has not come to statement %d: %v", m.name, n, err)
	return nil
}

// startMigration starts a migration that waits for hangFor before its statement
// number hangAt, or for ever when hangFor is 0. It doesn't wait when hangAt is 0.
func (l *Lab) startMigration(hangAt int, hangFor time.Duration) *Migration {
	l.Helper()
	if !l.migrates {
		l.Fatal("lab: the tables are there already: pass StartsEmpty to Run")
	}
	cfg := l.cfg
	cfg.Migrate, cfg.HangAt, cfg.HangFor = true, hangAt, hangFor
	m := &Migration{l: l, name: fmt.Sprintf("migration %d", len(l.migrations)+1), lines: &logLines{}}
	var err error
	if m.process, m.waits, err = launch(l.TB, l.coverDir, m.name, cfg, l.place, m.lines, logWaiting, l.timeline.note); err != nil {
		l.Fatal(err)
	}
	l.alters(m.process.done)
	l.migrations = append(l.migrations, m)
	l.Cleanup(m.process.end)
	return m
}

// alters records that a migration runs until done is closed, on a database where
// a request can lose a deadlock with it.
func (l *Lab) alters(done <-chan struct{}) {
	if product := l.Database().Product(); product != "mysql" && product != "sqlserver" {
		return
	}
	l.faultMu.Lock()
	defer l.faultMu.Unlock()
	n := len(l.altered)
	l.altered = append(l.altered, window{from: time.Now()})
	go func() {
		<-done
		l.faultMu.Lock()
		defer l.faultMu.Unlock()
		l.altered[n].to = time.Now()
	}()
}

// mayLoseDeadlock reports whether a migration ran at some time between from and to
// that can make a request lose a deadlock, which is M73. The client then gets an
// answer that says nothing, although nothing is broken. When M73 is fixed, remove
// this method and those that use it.
func (l *Lab) mayLoseDeadlock(from, to time.Time) bool {
	l.faultMu.Lock()
	defer l.faultMu.Unlock()
	return slices.ContainsFunc(l.altered, func(w window) bool { return w.overlaps(from, to) })
}

// lostDeadlock reports whether a, which a client got between from and to, can come
// from a deadlock with a migration. The answer has no reason, so deadlockLine checks
// what Behemoth logged for it.
func (l *Lab) lostDeadlock(a *Answer, from, to time.Time) bool {
	return a.Status == http.StatusInternalServerError && a.Code == "database_error" && l.mayLoseDeadlock(from, to)
}

// deadlockLine reports whether a line is the error of a request that lost a
// deadlock with a migration. The line can come a moment after the migration's end.
func (l *Lab) deadlockLine(entry map[string]any) bool {
	text, _ := entry["error"].(string)
	at, ok := timeOf(entry)
	return ok && adapters.Deadlock(errors.New(text)) && l.mayLoseDeadlock(at.Add(-time.Second), at)
}

// Wait waits for the migration's end, and reports whether it changed the
// database. It did not when another one had done everything already.
func (m *Migration) Wait() (applied bool, err error) {
	select {
	case <-m.process.done:
	case <-time.After(startLimit):
		m.process.end()
		return false, fmt.Errorf("%s did not end within %s:\n%s", m.name, startLimit, m.lines.tail())
	}
	if err := m.process.failure(); err != nil {
		return false, err
	}
	for _, line := range m.lines.copy() {
		var fields struct{ Msg, Status string }
		if json.Unmarshal([]byte(line), &fields) == nil && fields.Msg == logMigrated {
			return fields.Status == string(migration.StatusApplied), nil
		}
	}
	return false, errors.New(m.name + " ended without a result:\n" + m.lines.tail())
}

// Migrate runs a migration to its end. It ends the test when the migration fails.
func (l *Lab) Migrate() {
	l.Helper()
	if _, err := l.StartMigration().Wait(); err != nil {
		l.Fatal(err)
	}
}

// KillMigration starts a migration, and kills it before it sends its statement
// number n, counted from 1. The statements before that one have run. It returns
// false when the migration has fewer statements, and so came to its end. The test
// ends when it fails.
func (l *Lab) KillMigration(n int) bool {
	l.Helper()
	m := l.startMigration(n, 0)
	select {
	case <-m.waits:
		m.process.end()
		if printed := m.process.stderr.String(); printed != "" {
			l.Errorf("%s was killed, and had written:\n%s", m.name, printed)
		}
		return true
	case <-m.process.done:
	case <-time.After(startLimit):
	}
	if _, err := m.Wait(); err != nil {
		l.Fatal(err)
	}
	return false
}
