package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// secret_versions, as a migration creates it, keeps one row per version.
// The version is a primary key the database doesn't generate: a row keeps
// the number it was written with, and a second row with the same number is
// a duplicate key. retired_at is NULL until it is set.
func secretVersionsTableContract(t *testing.T, db behemoth.Database) {
	ctx := context.Background()
	require.NoError(t, db.DeleteAll(ctx, &models.SecretVersion{}))
	recorded := time.Now().UTC().Truncate(time.Second)
	for _, version := range []int{10, 1} {
		require.NoError(t, db.Create(ctx, &models.SecretVersion{Version: version, RecordedAt: recorded}))
	}
	err := db.Create(ctx, &models.SecretVersion{Version: 1, RecordedAt: recorded.Add(time.Minute)})
	assert.True(t, errs.IsDuplicateKey(err), "a second row for version 1: %v", err)

	version1 := clause.Expression{Conditions: []clause.Condition{
		{Field: models.SecretVersionVersion, Operator: clause.OpEqual, Value: 1}}}
	read := func() *models.SecretVersion {
		t.Helper()
		found, err := db.FindOne(ctx, &models.SecretVersion{}, version1)
		require.NoError(t, err)
		return found.(*models.SecretVersion)
	}
	row := read()
	assert.Equal(t, 1, row.Version)
	assert.True(t, row.RecordedAt.Equal(recorded), "recorded_at %v, want %v: the duplicate changed nothing", row.RecordedAt, recorded)
	assert.Nil(t, row.RetiredAt)

	retired := recorded.Add(time.Hour)
	require.NoError(t, db.UpdateOne(ctx, &models.SecretVersion{}, version1, behemoth.M{models.SecretVersionRetiredAt: retired}))
	row = read()
	require.NotNil(t, row.RetiredAt)
	assert.True(t, row.RetiredAt.Equal(retired), "retired_at %v, want %v", *row.RetiredAt, retired)

	all, err := db.FindMany(ctx, &models.SecretVersion{}, clause.Expression{},
		&behemoth.QueryOptions{OrderBy: behemoth.Order{Field: models.SecretVersionVersion, Direction: behemoth.Asc}})
	require.NoError(t, err)
	var versions []int
	for _, m := range all {
		versions = append(versions, m.(*models.SecretVersion).Version)
	}
	assert.Equal(t, []int{1, 10}, versions, "in the order of the numbers")
}
