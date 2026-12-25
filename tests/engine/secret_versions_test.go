package engine_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/go-behemoth/behemoth/tests/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Prepare declares secret_versions under owner "core", with its model, so
// a migration creates it. With SkipSecretVersions the schema has no such
// table, and PreparedApp carries the setting for Boot.
func TestPrepareDeclaresTheSecretVersionsTable(t *testing.T) {
	app, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	table, ok := app.Schemas.Lookup(models.SecretVersionTable)
	require.True(t, ok, "declared by default")
	assert.Equal(t, "core", table.Owner)
	assert.Equal(t, models.SecretVersionTableSchema().Columns, table.Columns)
	model, ok := app.Schemas.LookupModel(models.SecretVersionTable)
	require.True(t, ok)
	assert.IsType(t, &models.SecretVersion{}, model)
	assert.False(t, app.SkipSecretVersions)

	skipped, err := engine.Prepare(nil, engine.PrepareConfig{SkipSecretVersions: true})
	require.NoError(t, err)
	_, ok = skipped.Schemas.Lookup(models.SecretVersionTable)
	assert.False(t, ok, "SkipSecretVersions declares no table")
	_, ok = skipped.Schemas.Lookup(models.ReservedValueTable)
	assert.True(t, ok, "the other core tables stay")
	assert.True(t, skipped.SkipSecretVersions)
}

// versionsDB is a SQLite database migrated for prepared.
func versionsDB(t *testing.T, prepared *engine.PreparedApp) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "versions.db")+"?_foreign_keys=on")
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	testutils.MigrateApp(t, db, prepared)
	return db
}

// secrets returns a master secret for each of versions.
func secrets(versions ...int) map[int]string {
	out := map[int]string{}
	for _, v := range versions {
		out[v] = strings.Repeat(fmt.Sprintf("%02x", v), 32)
	}
	return out
}

// bootHolding boots prepared over db with a key manager that holds versions,
// current being the current version, and returns the Warn lines of the boot
// that are about the master secret.
func bootHolding(t *testing.T, prepared *engine.PreparedApp, db *sql.DB, current int, versions ...int) ([]telemetrytest.LogEntry, error) {
	t.Helper()
	_, warnings, err := bootAllowing(t, prepared, db, nil, current, versions...)
	return warnings, err
}

// bootAllowing is bootHolding with BootConfig.AllowMissingSecretVersions
// set to allowed. It also returns the instance.
func bootAllowing(t *testing.T, prepared *engine.PreparedApp, db *sql.DB, allowed []int, current int, versions ...int) (*engine.Instance, []telemetrytest.LogEntry, error) {
	t.Helper()
	tel, rec := telemetrytest.New()
	inst, err := testutils.Boot(t, t.Context(), prepared, sqliteAdapter.NewSQLiteAdapter(db, prepared.Resolver), engine.BootConfig{
		Crypto:                     crypto.Config{Secrets: crypto.StaticSecretSource{Secrets: secrets(versions...), Current: current}},
		AllowMissingSecretVersions: allowed,
		Telemetry:                  tel,
	})
	return inst, aboutTheMasterSecret(rec, slog.LevelWarn), err
}

// keysOf returns a key manager over secrets, current being the current
// version.
func keysOf(t *testing.T, secrets map[int]string, current int) crypto.KeyManager {
	t.Helper()
	keys, err := crypto.NewDefaultKeyManager(t.Context(), crypto.KeyManagerConfig{}, crypto.StaticSecretSource{Secrets: secrets, Current: current}, testutils.Quiet())
	require.NoError(t, err)
	return keys
}

// recorded returns the rows of secret_versions in db, by version.
func recorded(t *testing.T, prepared *engine.PreparedApp, db *sql.DB) map[int]*models.SecretVersion {
	t.Helper()
	rows, err := versionsStore(prepared, db).ListSecretVersions(t.Context())
	require.NoError(t, err)
	out := map[int]*models.SecretVersion{}
	for _, row := range rows {
		out[row.Version] = row
	}
	return out
}

func versionsStore(prepared *engine.PreparedApp, db *sql.DB) *store.Store {
	return store.New(sqliteAdapter.NewSQLiteAdapter(db, prepared.Resolver), store.WithSchema(prepared.Resolver))
}

// Boot records each version its key manager holds. At a later start, the
// rows of the versions recorded before stay as they were, retired or not,
// and the new versions get rows.
func TestBootRecordsTheVersionsItHolds(t *testing.T) {
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	db := versionsDB(t, prepared)

	_, err = bootHolding(t, prepared, db, 2, 1, 2)
	require.NoError(t, err)
	first := recorded(t, prepared, db)
	require.Len(t, first, 2)
	for version, row := range first {
		want, err := crypto.SecretFingerprint(keysOf(t, secrets(1, 2), 2), version)
		require.NoError(t, err)
		assert.Equal(t, want, row.Fingerprint, "version %d", version)
	}
	assert.Nil(t, first[1].RetiredAt)
	assert.Nil(t, first[2].RetiredAt)
	require.NoError(t, versionsStore(prepared, db).MarkSecretVersionRetired(t.Context(), 1))

	warnings, err := bootHolding(t, prepared, db, 3, 1, 2, 3)
	require.NoError(t, err)
	assert.Empty(t, warnings)
	again := recorded(t, prepared, db)
	require.Len(t, again, 3)
	assert.NotNil(t, again[1].RetiredAt, "a retired version that isn't current stays retired")
	assert.True(t, again[2].RecordedAt.Equal(first[2].RecordedAt), "a row recorded before is kept")
	assert.Nil(t, again[3].RetiredAt)
}

// A current version that is marked retired loses its mark at Boot, with a
// Warn line that names it: new values depend on it.
func TestBootUnretiresTheCurrentVersion(t *testing.T) {
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	db := versionsDB(t, prepared)
	_, err = bootHolding(t, prepared, db, 2, 1, 2)
	require.NoError(t, err)
	require.NoError(t, versionsStore(prepared, db).MarkSecretVersionRetired(t.Context(), 2))

	warnings, err := bootHolding(t, prepared, db, 2, 1, 2)
	require.NoError(t, err)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Message, "the current version of the master secret was retired")
	assert.Equal(t, 2, warnings[0].Fields["version"])
	assert.Nil(t, recorded(t, prepared, db)[2].RetiredAt)
}

// Without the table, Boot fails with a configuration error that says to
// apply the migration or to turn the table off. With SkipSecretVersions it
// starts over the same database and records nothing.
func TestBootNeedsTheSecretVersionsTable(t *testing.T) {
	skipped, err := engine.Prepare(nil, engine.PrepareConfig{SkipSecretVersions: true})
	require.NoError(t, err)
	db := versionsDB(t, skipped) // migrated without the table
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)

	_, err = bootHolding(t, prepared, db, 1, 1)
	require.Error(t, err)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
	if de, ok := errors.AsType[*errs.DomainError](err); assert.True(t, ok) {
		assert.True(t, errs.IsUndefinedTable(de.Original), "the database's error is kept: %v", de.Original)
	}
	for _, want := range []string{"secret_versions", "apply the migration", "PrepareConfig.SkipSecretVersions"} {
		assert.Contains(t, err.Error(), want)
	}

	_, err = bootHolding(t, skipped, db, 1, 1)
	assert.NoError(t, err, "SkipSecretVersions records nothing")
}

// A Boot that fails on a configuration mistake writes no version: the
// versions are recorded after every check that needs no database.
func TestFailedBootRecordsNoVersion(t *testing.T) {
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	db := versionsDB(t, prepared)
	_, err = testutils.Boot(t, context.Background(), prepared, sqliteAdapter.NewSQLiteAdapter(db, prepared.Resolver), engine.BootConfig{
		Crypto:  crypto.Config{Secrets: crypto.StaticSecretSource{Secrets: secrets(1), Current: 1}},
		Session: core.SessionConfig{ExpiresIn: -time.Hour},
	})
	require.Error(t, err)
	assert.Empty(t, recorded(t, prepared, db))
}

// A start without a version that secret_versions records and that isn't
// retired fails with a configuration error that names every such version,
// says how to retire it, and names the setting that lets a start go on
// without it. The refused start records nothing, not even a version it
// holds for the first time.
func TestBootRefusesAMissingVersion(t *testing.T) {
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	db := versionsDB(t, prepared)
	_, err = bootHolding(t, prepared, db, 3, 1, 2, 3)
	require.NoError(t, err)

	_, err = bootHolding(t, prepared, db, 4, 3, 4)
	require.Error(t, err)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
	for _, want := range []string{"secret_versions", "aren't retired: 1, 2.", "Instance.RetireVersion", "BootConfig.AllowMissingSecretVersions"} {
		assert.Contains(t, err.Error(), want)
	}
	rows := recorded(t, prepared, db)
	assert.Len(t, rows, 3, "version 4 isn't recorded")
	assert.NotContains(t, rows, 4)
}

// A retired version may be missing: nothing depends on it. One put back in
// the source, without being current, starts too and stays retired.
func TestBootStartsWithoutARetiredVersion(t *testing.T) {
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	db := versionsDB(t, prepared)
	_, err = bootHolding(t, prepared, db, 2, 1, 2)
	require.NoError(t, err)
	require.NoError(t, versionsStore(prepared, db).MarkSecretVersionRetired(t.Context(), 1))

	warnings, err := bootHolding(t, prepared, db, 2, 2)
	require.NoError(t, err)
	assert.Empty(t, warnings)

	_, err = bootHolding(t, prepared, db, 2, 1, 2)
	require.NoError(t, err)
	assert.NotNil(t, recorded(t, prepared, db)[1].RetiredAt)
}

// AllowMissingSecretVersions lets Boot start without the versions it lists,
// with a Warn line at each start that names the listed versions and those
// missing. The instance then retires the version, and a start without the
// setting goes on. A missing version the setting doesn't list is still
// refused, and the error names only that one.
func TestBootStartsWithoutAnAllowedVersion(t *testing.T) {
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	db := versionsDB(t, prepared)
	_, err = bootHolding(t, prepared, db, 3, 1, 2, 3)
	require.NoError(t, err)

	_, _, err = bootAllowing(t, prepared, db, []int{1}, 3, 3)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "aren't retired: 2.")

	inst, warnings, err := bootAllowing(t, prepared, db, []int{2, 1}, 3, 3)
	require.NoError(t, err)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Message, "BootConfig.AllowMissingSecretVersions is set")
	assert.Equal(t, []int{1, 2}, warnings[0].Fields["versions"])
	assert.Equal(t, []int{1, 2}, warnings[0].Fields["missing"])

	for _, version := range []int{1, 2} {
		_, err = inst.RetireVersion(t.Context(), version, engine.RetireOptions{})
		require.NoError(t, err, "version %d", version)
	}
	warnings, err = bootHolding(t, prepared, db, 3, 3)
	require.NoError(t, err)
	assert.Empty(t, warnings)

	_, warnings, err = bootAllowing(t, prepared, db, []int{1}, 3, 3)
	require.NoError(t, err)
	require.Len(t, warnings, 1, "the setting warns while it is set")
	assert.Equal(t, []int{1}, warnings[0].Fields["versions"])
	assert.Empty(t, warnings[0].Fields["missing"], "version 1 is retired")
}

// AllowMissingSecretVersions with a version under 1 fails Boot with a
// configuration error, with the table off too, and records nothing.
func TestBootRefusesAnAllowedVersionUnderOne(t *testing.T) {
	for _, skip := range []bool{false, true} {
		t.Run(fmt.Sprintf("skip=%v", skip), func(t *testing.T) {
			prepared, err := engine.Prepare(nil, engine.PrepareConfig{SkipSecretVersions: skip})
			require.NoError(t, err)
			db := versionsDB(t, prepared)
			_, _, err = bootAllowing(t, prepared, db, []int{0}, 1, 1)
			require.Error(t, err)
			assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
			assert.Contains(t, err.Error(), "BootConfig.AllowMissingSecretVersions holds 0")
			if !skip {
				assert.Empty(t, recorded(t, prepared, db))
			}
		})
	}
}

// With SkipSecretVersions, Boot checks no version: a start without a
// version that an earlier start recorded goes on. Every start logs a Warn
// line about the setting, and none about AllowMissingSecretVersions, which
// changes nothing then.
func TestSkippedTableChecksNoVersion(t *testing.T) {
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	db := versionsDB(t, prepared)
	_, err = bootHolding(t, prepared, db, 2, 1, 2)
	require.NoError(t, err)
	skipped, err := engine.Prepare(nil, engine.PrepareConfig{SkipSecretVersions: true})
	require.NoError(t, err)

	_, warnings, err := bootAllowing(t, skipped, db, []int{1}, 2, 2)
	require.NoError(t, err)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Message, "PrepareConfig.SkipSecretVersions is set")
}

// withSecret returns the secrets of versions, as secrets does, with a
// different one for changed.
func withSecret(changed int, versions ...int) map[int]string {
	out := secrets(versions...)
	out[changed] = strings.Repeat("ee", 32)
	return out
}

// bootSecrets boots prepared over db with values as the master secrets,
// current being the current version. Each of set changes the configuration.
func bootSecrets(t *testing.T, prepared *engine.PreparedApp, db behemoth.Database, values map[int]string, current int, set ...func(*engine.BootConfig)) error {
	t.Helper()
	cfg := engine.BootConfig{
		Crypto:    crypto.Config{Secrets: crypto.StaticSecretSource{Secrets: values, Current: current}},
		Telemetry: testutils.Quiet(),
	}
	for _, change := range set {
		change(&cfg)
	}
	_, err := testutils.Boot(t, t.Context(), prepared, db, cfg)
	return err
}

// anotherSecret checks that err is the configuration error for versions
// that have a different secret than the recorded one.
func anotherSecret(t *testing.T, err error, versions string) {
	t.Helper()
	require.Error(t, err)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
	for _, want := range []string{"have a different secret than when the table secret_versions recorded them: " + versions + ".",
		"Put the recorded secret back", "BootConfig.AllowMissingSecretVersions"} {
		assert.Contains(t, err.Error(), want)
	}
}

// A start with a different secret for a recorded version fails with a
// configuration error that names every such version, retired or not, and
// writes nothing, not even a version it holds for the first time. A check
// (CheckOnly) finds it too, and AllowMissingSecretVersions doesn't let it
// through. With the recorded secrets back, the application starts.
func TestBootRefusesAnotherSecretUnderARecordedVersion(t *testing.T) {
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	sqlDB := versionsDB(t, prepared)
	db := sqliteAdapter.NewSQLiteAdapter(sqlDB, prepared.Resolver)
	require.NoError(t, bootSecrets(t, prepared, db, secrets(1, 2, 3), 3))
	require.NoError(t, versionsStore(prepared, sqlDB).MarkSecretVersionRetired(t.Context(), 1))
	before := recorded(t, prepared, sqlDB)

	anotherSecret(t, bootSecrets(t, prepared, db, withSecret(3, 1, 2, 3, 4), 4), "3")
	anotherSecret(t, bootSecrets(t, prepared, db, withSecret(1, 1, 2, 3), 3), "1")
	both := withSecret(2, 1, 2, 3)
	both[1] = both[2]
	anotherSecret(t, bootSecrets(t, prepared, db, both, 3), "1, 2")
	anotherSecret(t, bootSecrets(t, prepared, db, withSecret(3, 2, 3), 3, func(cfg *engine.BootConfig) { cfg.CheckOnly = true }), "3")
	anotherSecret(t, bootSecrets(t, prepared, db, withSecret(3, 2, 3), 3,
		func(cfg *engine.BootConfig) { cfg.AllowMissingSecretVersions = []int{3} }), "3")
	assert.Equal(t, before, recorded(t, prepared, sqlDB), "a refused start writes nothing")

	require.NoError(t, bootSecrets(t, prepared, db, secrets(1, 2, 3), 3))
}

// The way out when a recorded secret is lost, as the error describes it:
// the new secret is a new version, and the lost one is listed as missing.
func TestBootStartsWithANewVersionForALostSecret(t *testing.T) {
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	sqlDB := versionsDB(t, prepared)
	db := sqliteAdapter.NewSQLiteAdapter(sqlDB, prepared.Resolver)
	require.NoError(t, bootSecrets(t, prepared, db, secrets(1), 1))

	anotherSecret(t, bootSecrets(t, prepared, db, withSecret(1, 1), 1), "1")
	require.NoError(t, bootSecrets(t, prepared, db, secrets(2), 2,
		func(cfg *engine.BootConfig) { cfg.AllowMissingSecretVersions = []int{1} }))
	assert.Len(t, recorded(t, prepared, sqlDB), 2)
}

// A version recorded without a fingerprint, such as one retired by a
// process that didn't hold it, gets that of the first start that holds it.
// A different secret is refused from then on.
func TestBootAddsAMissingFingerprint(t *testing.T) {
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	sqlDB := versionsDB(t, prepared)
	db := sqliteAdapter.NewSQLiteAdapter(sqlDB, prepared.Resolver)
	_, err = versionsStore(prepared, sqlDB).RecordSecretVersions(t.Context(), map[int]string{1: ""})
	require.NoError(t, err)

	require.NoError(t, bootSecrets(t, prepared, db, secrets(1), 1))
	assert.NotEmpty(t, recorded(t, prepared, sqlDB)[1].Fingerprint)
	anotherSecret(t, bootSecrets(t, prepared, db, withSecret(1, 1), 1), "1")
}

// rivalDB is a Database on which another process, with other secrets,
// records each version just before Boot does, after Boot's check.
type rivalDB struct{ behemoth.Database }

func (d rivalDB) Create(ctx context.Context, m behemoth.Model) error {
	if v, ok := m.(*models.SecretVersion); ok {
		if err := d.Database.Create(ctx, &models.SecretVersion{Version: v.Version, Fingerprint: "another", RecordedAt: v.RecordedAt}); err != nil {
			return err
		}
	}
	return d.Database.Create(ctx, m)
}

// Two processes start for the first time, with different secrets under one
// version. The one that records it second is refused, although its check
// found nothing recorded.
func TestBootRefusesTheSecondOfTwoFirstStarts(t *testing.T) {
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	db := sqliteAdapter.NewSQLiteAdapter(versionsDB(t, prepared), prepared.Resolver)
	anotherSecret(t, bootSecrets(t, prepared, rivalDB{db}, secrets(1), 1), "1")
}

// With SkipSecretVersions, a different secret for a recorded version goes
// unnoticed.
func TestSkippedTableChecksNoSecret(t *testing.T) {
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	db := sqliteAdapter.NewSQLiteAdapter(versionsDB(t, prepared), prepared.Resolver)
	require.NoError(t, bootSecrets(t, prepared, db, secrets(1), 1))
	skipped, err := engine.Prepare(nil, engine.PrepareConfig{SkipSecretVersions: true})
	require.NoError(t, err)
	assert.NoError(t, bootSecrets(t, skipped, db, withSecret(1, 1), 1))
}

// rotatingSource is a secret source whose test rotates the secrets. rotate
// hands Watch a state, and returns once the key manager has applied it,
// with the functions given to OnRotation.
type rotatingSource struct {
	crypto.StaticSecretSource
	rotations chan rotation
}

// rotation is a state rotate hands to Watch. Watch closes applied once the
// key manager's callback has returned.
type rotation struct {
	secrets map[int]string
	current int
	applied chan struct{}
}

func newRotatingSource(current int, versions ...int) *rotatingSource {
	return &rotatingSource{
		StaticSecretSource: crypto.StaticSecretSource{Secrets: secrets(versions...), Current: current},
		rotations:          make(chan rotation),
	}
}

func (s *rotatingSource) Watch(ctx context.Context, onUpdate func(map[int]string, int)) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case r := <-s.rotations:
			onUpdate(r.secrets, r.current)
			close(r.applied)
		}
	}
}

// rotate reports a source that holds versions, current being the current
// version, and returns once the key manager has applied it.
func (s *rotatingSource) rotate(t *testing.T, current int, versions ...int) {
	t.Helper()
	r := rotation{secrets: secrets(versions...), current: current, applied: make(chan struct{})}
	select {
	case s.rotations <- r:
	case <-time.After(waitLimit):
		t.Fatal("no watch follows the source")
	}
	<-r.applied
}

// bootWatching boots prepared over db with a key manager that follows
// source, and returns the instance and what its telemetry recorded.
func bootWatching(t *testing.T, prepared *engine.PreparedApp, db *sql.DB, source *rotatingSource) (*engine.Instance, *telemetrytest.Recorder) {
	t.Helper()
	tel, rec := telemetrytest.New()
	inst, err := testutils.Boot(t, t.Context(), prepared, sqliteAdapter.NewSQLiteAdapter(db, prepared.Resolver), engine.BootConfig{
		Crypto:    crypto.Config{Secrets: source},
		Telemetry: tel,
	})
	require.NoError(t, err)
	return inst, rec
}

// aboutTheMasterSecret returns the lines of rec at level whose message is
// about the master secret.
func aboutTheMasterSecret(rec *telemetrytest.Recorder, level slog.Level) []telemetrytest.LogEntry {
	var out []telemetrytest.LogEntry
	for _, line := range rec.Logger.At(level) {
		if strings.Contains(line.Message, "master secret") {
			out = append(out, line)
		}
	}
	return out
}

// After each rotation, the instance records the versions the key manager
// holds, so a version added while the process runs has a row before the
// next start.
func TestRotationRecordsTheVersions(t *testing.T) {
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	db := versionsDB(t, prepared)
	source := newRotatingSource(1, 1)
	_, rec := bootWatching(t, prepared, db, source)
	require.Len(t, recorded(t, prepared, db), 1)

	source.rotate(t, 2, 1, 2)
	rows := recorded(t, prepared, db)
	require.Len(t, rows, 2)
	assert.Nil(t, rows[2].RetiredAt)
	assert.NotEmpty(t, rows[2].Fingerprint)
	assert.Empty(t, rec.Logger.At(slog.LevelError))
	assert.Empty(t, aboutTheMasterSecret(rec, slog.LevelWarn))
}

// A rotation that adds a version which another process recorded with a
// different secret stays in place, with an Error line that names the version.
// The recorded fingerprint stays, so the next start is refused.
func TestRotationReportsAnotherSecret(t *testing.T) {
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	db := versionsDB(t, prepared)
	source := newRotatingSource(1, 1)
	inst, rec := bootWatching(t, prepared, db, source)
	_, err = versionsStore(prepared, db).RecordSecretVersions(t.Context(), map[int]string{2: "another"})
	require.NoError(t, err)

	source.rotate(t, 1, 1, 2)
	failures := aboutTheMasterSecret(rec, slog.LevelError)
	require.Len(t, failures, 1)
	assert.Contains(t, failures[0].Message, "a different secret here than in the process that recorded them first")
	assert.Equal(t, []int{2}, failures[0].Fields["versions"])
	assert.Equal(t, 1, failures[0].Fields["current"])
	assert.Equal(t, []int{1, 2}, inst.Auth.Crypto.Keys.Versions(), "the rotation stays in place")
	assert.Equal(t, "another", recorded(t, prepared, db)[2].Fingerprint)

	_, err = bootHolding(t, prepared, db, 1, 1, 2)
	anotherSecret(t, err, "2")
}

// A rotation that makes a retired version current again, such as a
// rollback, removes its mark, with a Warn line that names it. A retired
// version that isn't current keeps its mark.
func TestRotationUnretiresTheCurrentVersion(t *testing.T) {
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	db := versionsDB(t, prepared)
	source := newRotatingSource(3, 1, 2, 3)
	_, rec := bootWatching(t, prepared, db, source)
	for _, version := range []int{1, 2} {
		require.NoError(t, versionsStore(prepared, db).MarkSecretVersionRetired(t.Context(), version))
	}

	source.rotate(t, 2, 1, 2, 3)
	warnings := aboutTheMasterSecret(rec, slog.LevelWarn)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Message, "the current version of the master secret was retired")
	assert.Equal(t, 2, warnings[0].Fields["version"])
	rows := recorded(t, prepared, db)
	assert.Nil(t, rows[2].RetiredAt)
	assert.NotNil(t, rows[1].RetiredAt)
}

// A write that fails logs an Error line and leaves the rotation in place.
// The next rotation records every version held, including the one the
// failed write missed.
func TestRotationRecordsWhatAFailedWriteMissed(t *testing.T) {
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	db := versionsDB(t, prepared)
	source := newRotatingSource(1, 1)
	inst, rec := bootWatching(t, prepared, db, source)

	_, err = db.Exec("DROP TABLE secret_versions")
	require.NoError(t, err)
	source.rotate(t, 2, 1, 2)
	assert.Equal(t, 2, inst.Auth.Crypto.Keys.CurrentVersion(), "the rotation stays in place")
	failures := aboutTheMasterSecret(rec, slog.LevelError)
	require.Len(t, failures, 2, "the record and the removal of the mark")
	assert.Contains(t, failures[0].Message, "after a rotation failed")
	assert.Equal(t, []int{1, 2}, failures[0].Fields["versions"])
	assert.Equal(t, []int{2}, failures[0].Fields["added"])
	assert.Equal(t, 2, failures[0].Fields["current"])
	assert.Contains(t, failures[1].Message, "removing its retired mark failed")

	_, err = db.Exec(testutils.SecretVersionsSQLiteSchema)
	require.NoError(t, err)
	source.rotate(t, 3, 1, 2, 3)
	rows := recorded(t, prepared, db)
	assert.Len(t, rows, 3, "versions 1 and 2 are recorded again with 3")
}

// With SkipSecretVersions, Boot gives OnRotation nothing: a rotation over a
// database without the table writes nothing, so it logs no error.
func TestSkippedTableRecordsNoRotation(t *testing.T) {
	skipped, err := engine.Prepare(nil, engine.PrepareConfig{SkipSecretVersions: true})
	require.NoError(t, err)
	db := versionsDB(t, skipped)
	source := newRotatingSource(1, 1)
	inst, rec := bootWatching(t, skipped, db, source)

	source.rotate(t, 2, 1, 2)
	assert.Equal(t, 2, inst.Auth.Crypto.Keys.CurrentVersion())
	assert.Empty(t, rec.Logger.At(slog.LevelError))
}

// slowVersionsDB is a Database whose writes to secret_versions, once armed,
// wait until their context is done, like a database that stops answering.
// waiting is closed when the first such write starts to wait.
type slowVersionsDB struct {
	behemoth.Database
	armed   atomic.Bool
	waiting chan struct{}
	once    sync.Once
}

func (d *slowVersionsDB) Create(ctx context.Context, m behemoth.Model) error {
	if _, ok := m.(*models.SecretVersion); !ok || !d.armed.Load() {
		return d.Database.Create(ctx, m)
	}
	d.once.Do(func() { close(d.waiting) })
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(waitLimit): // only a failing test gets here
		return errors.New("the write was never cut short")
	}
}

// Close cancels a write that a rotation started when the database doesn't
// answer.
func TestCloseCutsARotationWriteShort(t *testing.T) {
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	slow := &slowVersionsDB{Database: sqliteAdapter.NewSQLiteAdapter(versionsDB(t, prepared), prepared.Resolver), waiting: make(chan struct{})}
	source := newRotatingSource(1, 1)
	inst, err := engine.Boot(t.Context(), prepared, slow, engine.BootConfig{
		Crypto:    crypto.Config{Secrets: source},
		Telemetry: testutils.Quiet(),
	})
	require.NoError(t, err)

	slow.armed.Store(true)
	r := rotation{secrets: secrets(1, 2), current: 2, applied: make(chan struct{})}
	source.rotations <- r // the watch runs since Boot returned
	select {
	case <-slow.waiting:
	case <-time.After(waitLimit):
		t.Fatal("the rotation wrote nothing to secret_versions")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	assert.NoError(t, inst.Close(ctx), "Close cut the write short")
	<-r.applied
}

// watchedSource is a secret source that counts the watches on it.
type watchedSource struct {
	crypto.StaticSecretSource
	watches *atomic.Int32
}

func (s watchedSource) Watch(ctx context.Context, _ func(map[int]string, int)) error {
	s.watches.Add(1)
	<-ctx.Done()
	return ctx.Err()
}

// With CheckOnly, Boot checks the versions against the table and changes
// nothing: it records no version, keeps the retired mark of a current one,
// and doesn't watch the source.
func TestBootCheckOnlyRecordsNothing(t *testing.T) {
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	db := versionsDB(t, prepared)
	var watches atomic.Int32
	// bootAndClose returns the messages of the boot's Info lines.
	bootAndClose := func(checkOnly bool, version int) ([]string, error) {
		tel, rec := telemetrytest.New()
		inst, err := engine.Boot(t.Context(), prepared, sqliteAdapter.NewSQLiteAdapter(db, prepared.Resolver), engine.BootConfig{
			Crypto:    crypto.Config{Secrets: watchedSource{crypto.StaticSecretSource{Secrets: secrets(version), Current: version}, &watches}},
			Telemetry: tel,
			CheckOnly: checkOnly,
		})
		if err != nil {
			return nil, err
		}
		require.NoError(t, inst.Close(t.Context())) // waits for the watch, if there is one
		var messages []string
		for _, e := range rec.Logger.At(slog.LevelInfo) {
			messages = append(messages, e.Message)
		}
		return messages, nil
	}

	messages, err := bootAndClose(true, 1)
	require.NoError(t, err)
	assert.Empty(t, recorded(t, prepared, db))
	assert.Zero(t, watches.Load())
	assert.NotContains(t, messages, "behemoth booted")
	assert.Contains(t, messages, "behemoth can boot; BootConfig.CheckOnly is set, so nothing was recorded or started")

	// A real start does both, so the test would see them.
	messages, err = bootAndClose(false, 1)
	require.NoError(t, err)
	assert.Contains(t, messages, "behemoth booted")
	assert.Len(t, recorded(t, prepared, db), 1)
	assert.Equal(t, int32(1), watches.Load())

	_, err = bootAndClose(true, 2)
	require.ErrorContains(t, err, "aren't retired: 1.", "a missing version fails the check too")

	require.NoError(t, versionsStore(prepared, db).MarkSecretVersionRetired(t.Context(), 1))
	_, err = bootAndClose(true, 1)
	require.NoError(t, err)
	assert.NotNil(t, recorded(t, prepared, db)[1].RetiredAt)
}
