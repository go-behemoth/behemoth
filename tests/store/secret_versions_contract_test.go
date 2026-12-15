package store_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/store"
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

// The store's operations on secret_versions. RecordSecretVersions writes a
// row for each version that has none, and keeps every row it finds,
// including one that another process wrote first. MarkSecretVersionRetired keeps
// the first mark, and ClearSecretVersionRetired reports whether it removed
// one. A version under 1 is refused before anything is written.
func secretVersionsContract(t *testing.T, db behemoth.Database, resolver behemoth.SchemaResolver) {
	ctx := context.Background()
	t0 := time.Now().UTC().Truncate(time.Second)
	now := t0
	newStore := func(db behemoth.Database) *store.Store {
		return store.New(db, store.WithSchema(resolver), store.WithClock(func() time.Time { return now }))
	}
	st := newStore(db)
	fresh := func(t *testing.T) {
		t.Helper()
		require.NoError(t, db.DeleteAll(ctx, &models.SecretVersion{}))
		now = t0
	}
	rows := func(t *testing.T) map[int]*models.SecretVersion {
		t.Helper()
		list, err := st.ListSecretVersions(ctx)
		require.NoError(t, err)
		byVersion := map[int]*models.SecretVersion{}
		var order []int
		for _, row := range list {
			byVersion[row.Version] = row
			order = append(order, row.Version)
		}
		assert.IsIncreasing(t, order, "in the order of the versions")
		return byVersion
	}
	recordedAt := func(t *testing.T, row *models.SecretVersion, want time.Time) {
		t.Helper()
		require.NotNil(t, row)
		assert.True(t, row.RecordedAt.Equal(want), "version %d recorded at %v, want %v", row.Version, row.RecordedAt, want)
	}
	retiredAt := func(t *testing.T, row *models.SecretVersion, want *time.Time) {
		t.Helper()
		require.NotNil(t, row)
		if want == nil {
			assert.Nil(t, row.RetiredAt, "version %d", row.Version)
			return
		}
		require.NotNil(t, row.RetiredAt, "version %d", row.Version)
		assert.True(t, row.RetiredAt.Equal(*want), "version %d retired at %v, want %v", row.Version, *row.RetiredAt, *want)
	}

	t.Run("RecordsTheVersionsWithoutARow", func(t *testing.T) {
		fresh(t)
		assert.Empty(t, rows(t))
		require.NoError(t, st.RecordSecretVersions(ctx, []int{3, 1, 3}))
		got := rows(t)
		assert.Len(t, got, 2)
		recordedAt(t, got[1], t0)
		recordedAt(t, got[3], t0)
		retiredAt(t, got[1], nil)

		now = t0.Add(time.Hour)
		require.NoError(t, st.RecordSecretVersions(ctx, []int{1, 2}))
		require.NoError(t, st.RecordSecretVersions(ctx, nil))
		got = rows(t)
		assert.Len(t, got, 3)
		recordedAt(t, got[1], t0) // kept
		recordedAt(t, got[2], now)
		recordedAt(t, got[3], t0)
	})

	t.Run("KeepsARowAnotherProcessWroteFirst", func(t *testing.T) {
		fresh(t)
		theirs := t0.Add(-time.Minute)
		require.NoError(t, newStore(firstWriter{db, theirs}).RecordSecretVersions(ctx, []int{4, 5}))
		got := rows(t)
		assert.Len(t, got, 2)
		recordedAt(t, got[4], theirs)
		recordedAt(t, got[5], theirs)
	})

	t.Run("ManyProcessesAtOnce", func(t *testing.T) {
		fresh(t)
		const processes = 6
		errors := make(chan error, processes)
		var wg sync.WaitGroup
		for range processes {
			wg.Go(func() { errors <- st.RecordSecretVersions(ctx, []int{1, 2, 3}) })
		}
		wg.Wait()
		close(errors)
		for err := range errors {
			assert.NoError(t, err)
		}
		assert.Len(t, rows(t), 3)
	})

	t.Run("MarksAndClearsARetiredVersion", func(t *testing.T) {
		fresh(t)
		require.NoError(t, st.RecordSecretVersions(ctx, []int{1, 2}))
		t1 := t0.Add(time.Hour)
		now = t1
		require.NoError(t, st.MarkSecretVersionRetired(ctx, 1))
		now = t0.Add(2 * time.Hour)
		require.NoError(t, st.MarkSecretVersionRetired(ctx, 1), "a second mark")
		require.NoError(t, st.RecordSecretVersions(ctx, []int{1}))
		got := rows(t)
		retiredAt(t, got[1], &t1) // the first mark stays, and recording keeps it
		retiredAt(t, got[2], nil)

		err := st.MarkSecretVersionRetired(ctx, 9)
		assert.True(t, errs.IsNotFound(err), "a version without a row: %v", err)

		for _, version := range []int{2, 9} {
			cleared, err := st.ClearSecretVersionRetired(ctx, version)
			require.NoError(t, err)
			assert.False(t, cleared, "version %d has no mark", version)
		}
		cleared, err := st.ClearSecretVersionRetired(ctx, 1)
		require.NoError(t, err)
		assert.True(t, cleared)
		retiredAt(t, rows(t)[1], nil)
		cleared, err = st.ClearSecretVersionRetired(ctx, 1)
		require.NoError(t, err)
		assert.False(t, cleared, "cleared already")

		t3 := t0.Add(3 * time.Hour)
		now = t3
		require.NoError(t, st.MarkSecretVersionRetired(ctx, 1))
		retiredAt(t, rows(t)[1], &t3)
	})

	t.Run("RefusesAVersionUnder1", func(t *testing.T) {
		fresh(t)
		err := st.RecordSecretVersions(ctx, []int{4, 0})
		assert.True(t, errs.IsValidationError(err), "%v", err)
		assert.True(t, errs.IsValidationError(st.RecordSecretVersions(ctx, []int{-1})))
		assert.Empty(t, rows(t), "nothing is written")
		assert.True(t, errs.IsValidationError(st.MarkSecretVersionRetired(ctx, 0)))
		_, err = st.ClearSecretVersionRetired(ctx, 0)
		assert.True(t, errs.IsValidationError(err), "%v", err)
	})
}

// firstWriter is a database on which another process writes each
// secret_versions row, recorded at recordedAt, just before the store does.
type firstWriter struct {
	behemoth.Database
	recordedAt time.Time
}

func (d firstWriter) Create(ctx context.Context, m behemoth.Model) error {
	if v, ok := m.(*models.SecretVersion); ok {
		if err := d.Database.Create(ctx, &models.SecretVersion{Version: v.Version, RecordedAt: d.recordedAt}); err != nil {
			return err
		}
	}
	return d.Database.Create(ctx, m)
}

// A read of a table the database doesn't have is an undefined_table error
// on every SQL backend, through each library. Boot reads secret_versions
// first when it records the versions, and on this error says which
// migration to apply. MongoDB creates a collection at its first write, so a
// missing one reads as empty there.
func missingTableContract(t *testing.T, backend string, db behemoth.Database) {
	_, err := db.FindMany(context.Background(), &absentRow{}, clause.Expression{}, nil)
	if strings.HasPrefix(backend, "mongo") {
		assert.NoError(t, err)
		return
	}
	assert.True(t, errs.IsUndefinedTable(err), "%v", err)
	assert.False(t, errs.IsNotFound(err))
}

// absentRow is a model whose table no backend of the contract has.
type absentRow struct{ ID string }

func (r *absentRow) SchemaName() string     { return "absent_rows" }
func (r *absentRow) PrimaryKeyName() string { return "id" }
func (r *absentRow) PrimaryKeyField() any   { return r.ID }
func (r *absentRow) New() behemoth.Model    { return &absentRow{} }
func (r *absentRow) ToMap() (map[string]any, error) {
	return map[string]any{"id": r.ID}, nil
}
func (r *absentRow) FromMap(m map[string]any) error {
	r.ID, _ = m["id"].(string)
	return nil
}
