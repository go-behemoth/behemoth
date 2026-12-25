package store_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/auth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/tests/testutils"
)

// interleavingDB is a database that runs beforeDelete once, at the next
// DeleteOne, before the row goes. It puts a second consume into the first one,
// without depending on timing.
type interleavingDB struct {
	behemoth.Database
	beforeDelete func()
}

func (d *interleavingDB) DeleteOne(ctx context.Context, model behemoth.Model, where clause.Expression) error {
	if f := d.beforeDelete; f != nil {
		d.beforeDelete = nil
		f()
	}
	return d.Database.DeleteOne(ctx, model, where)
}

// Two calls with the right code can both find it. The one that deletes the row
// has it, and the other is refused.
func TestCodeUsedDuringAConsumeIsRefused(t *testing.T) {
	ctx := context.Background()
	conn, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "codes.db"))
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	app, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	testutils.MigrateApp(t, conn, app)
	db := &interleavingDB{Database: sqliteAdapter.NewSQLiteAdapter(conn, app.Resolver)}
	codes := auth.NewCodeManager(store.New(db), testCrypto(t))

	code, _, err := codes.Issue(ctx, "test", "u1", core.CodeOptions{})
	require.NoError(t, err)
	db.beforeDelete = func() {
		_, err := codes.Consume(ctx, "test", "u1", code)
		require.NoError(t, err, "the second call comes first")
	}
	_, err = codes.Consume(ctx, "test", "u1", code)
	assert.True(t, errs.IsCodeRejection(err), "%v", err)
}
