package testutils

import (
	"context"
	"testing"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests that run on every database loop over the list, so an entry that
// goes missing would make them test less and still pass.
func TestDatabasesListsEveryCombination(t *testing.T) {
	var names []string
	for _, database := range Databases() {
		names = append(names, database.Name)
	}
	assert.Equal(t, []string{
		"sql/sqlite", "gorm/sqlite", "bun/sqlite",
		"sql/postgres", "gorm/postgres", "bun/postgres",
		"sql/mysql", "gorm/mysql", "bun/mysql",
		"sql/sqlserver", "gorm/sqlserver", "bun/sqlserver",
		"mongo",
	}, names)
}

// A database opened twice by its connection string shows the same rows to
// both, and closing one leaves the other open. Only SQLite runs here, without
// Docker. Setup opens every database twice, and the store contract runs it.
func TestDatabaseOpensTwiceByItsConnectionString(t *testing.T) {
	app, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	byEmail := clause.Expression{Conditions: []clause.Condition{
		{Field: models.UserEmail, Operator: clause.OpEqual, Value: "ada@example.com"},
	}}
	for _, database := range Databases()[:3] {
		t.Run(database.Name, func(t *testing.T) {
			ctx := context.Background()
			dsn := database.Start(t)
			first, err := database.Open(dsn, app.Resolver)
			require.NoError(t, err)
			require.NoError(t, first.CreateTables(ctx, app.Schemas.All()))
			second, err := database.Open(dsn, app.Resolver)
			require.NoError(t, err)

			require.NoError(t, first.Adapter.Create(ctx, &models.User{ID: "u1", Email: "ada@example.com"}))
			require.NoError(t, first.Close())
			_, err = first.Adapter.FindOne(ctx, &models.User{}, byEmail)
			assert.Error(t, err, "the closed one")

			var found behemoth.Model
			found, err = second.Adapter.FindOne(ctx, &models.User{}, byEmail)
			require.NoError(t, err)
			assert.Equal(t, "u1", found.(*models.User).ID)
			require.NoError(t, second.Close())
		})
	}
}
