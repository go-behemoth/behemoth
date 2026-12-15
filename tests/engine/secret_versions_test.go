package engine_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	tel, rec := telemetrytest.New()
	_, err := testutils.Boot(t, t.Context(), prepared, sqliteAdapter.NewSQLiteAdapter(db, prepared.Resolver), engine.BootConfig{
		Crypto:    crypto.Config{Secrets: crypto.StaticSecretSource{Secrets: secrets(versions...), Current: current}},
		Telemetry: tel,
	})
	var warnings []telemetrytest.LogEntry
	for _, line := range rec.Logger.At(slog.LevelWarn) {
		if strings.Contains(line.Message, "master secret") {
			warnings = append(warnings, line)
		}
	}
	return warnings, err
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
