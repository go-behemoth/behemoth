package engine_test

import (
	"testing"

	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/models"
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
