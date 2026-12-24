package models

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/sqlitedialect"
	gormsqlite "gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	bunAdapter "github.com/go-behemoth/behemoth/storage/adapters/bun"
	gormAdapter "github.com/go-behemoth/behemoth/storage/adapters/gorm"
	mysqlAdapter "github.com/go-behemoth/behemoth/storage/adapters/mysql"
	pgAdapter "github.com/go-behemoth/behemoth/storage/adapters/postgres"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	sqlserverAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlserver"
	"github.com/go-behemoth/behemoth/tests/testutils"
)

// thing is a row of the table things.
type thing struct{ ID string }

func (t *thing) SchemaName() string               { return "things" }
func (t *thing) PrimaryKeyName() string           { return "id" }
func (t *thing) PrimaryKeyField() any             { return t.ID }
func (t *thing) New() behemoth.Model              { return &thing{} }
func (t *thing) ToMap() (map[string]any, error)   { return map[string]any{"id": t.ID}, nil }
func (t *thing) FromMap(row map[string]any) error { t.ID, _ = row["id"].(string); return nil }

// A read that fails partway is an error of FindMany and Count, on every SQL
// adapter: never a list of the rows it got, and never a count of 0. All of
// them run over SQLite here, which reads the statements of these two methods
// from any of the dialects. ReadsThatEndEarly in tests/store runs FindMany on
// the databases themselves.
func TestAReadThatFailsPartwayIsAnError(t *testing.T) {
	ctx := context.Background()
	reads := &testutils.SQLFaults{}
	db, err := reads.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "broken.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec(`CREATE TABLE things (id TEXT PRIMARY KEY); INSERT INTO things VALUES ('a'), ('b'), ('c')`)
	require.NoError(t, err)
	gdb, err := gorm.Open(gormsqlite.New(gormsqlite.Config{Conn: db}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	names := behemoth.IdentityResolver{}

	for name, adapter := range map[string]behemoth.Database{
		"postgres":  pgAdapter.NewPostgresAdapter(db, names),
		"sqlite":    sqliteAdapter.NewSQLiteAdapter(db, names),
		"mysql":     mysqlAdapter.NewMySQLAdapter(db, names),
		"sqlserver": sqlserverAdapter.NewSQLServerAdapter(db, names),
		"gorm":      gormAdapter.NewGormAdapter(gdb, names),
		"bun":       bunAdapter.NewBunAdapter(bun.NewDB(db, sqlitedialect.New()), names),
	} {
		t.Run(name, func(t *testing.T) {
			defer reads.Break("", 0)
			for after := range 4 { // before the first row, between two rows, and instead of the end
				reads.Break("things", after)
				found, err := adapter.FindMany(ctx, &thing{}, clause.Expression{}, nil)
				assert.ErrorIs(t, err, testutils.ErrBrokenRead, "after %d rows", after)
				assert.Nil(t, found, "after %d rows", after)
			}
			reads.Break("things", 0)
			n, err := adapter.Count(ctx, &thing{}, clause.Expression{})
			assert.ErrorIs(t, err, testutils.ErrBrokenRead)
			assert.Zero(t, n)

			reads.Break("", 0)
			found, err := adapter.FindMany(ctx, &thing{}, clause.Expression{}, nil)
			require.NoError(t, err)
			assert.Len(t, found, 3)
			n, err = adapter.Count(ctx, &thing{}, clause.Expression{})
			require.NoError(t, err)
			assert.EqualValues(t, 3, n)
		})
	}
}
