package testutils_test

import (
	"context"
	"fmt"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/tests/testutils"
)

func TestSQLFaults(t *testing.T) {
	faults := &testutils.SQLFaults{}
	db, err := faults.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "faults.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec("CREATE TABLE things (id TEXT PRIMARY KEY)")
	require.NoError(t, err)
	count := func() (n int) {
		t.Helper()
		require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM things").Scan(&n))
		return n
	}
	// add writes a row in a transaction.
	add := func(id string) error {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.Exec("INSERT INTO things VALUES (?)", id); err != nil {
			return err
		}
		return tx.Commit()
	}
	require.NoError(t, add("a"))

	faults.LoseCommit(1)
	require.NoError(t, add("b"))
	assert.ErrorIs(t, add("c"), testutils.ErrLostCommit)
	assert.Equal(t, 3, count(), "the commit was done")
	require.NoError(t, add("d"), "only one commit loses its reply")

	faults.FailCommit(0)
	assert.ErrorIs(t, add("e"), testutils.ErrLostCommit)
	assert.Equal(t, 4, count(), "the commit was not done")

	faults.Delay(50 * time.Millisecond)
	start := time.Now()
	assert.Equal(t, 4, count())
	assert.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond)

	faults.Hang()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = db.ExecContext(ctx, "DELETE FROM things")
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	time.AfterFunc(50*time.Millisecond, faults.Restore)
	assert.Equal(t, 4, count(), "a statement that hung goes on")

	hung := 0
	faults.HangAt(3, func() { hung++; time.AfterFunc(50*time.Millisecond, faults.Restore) })
	assert.Equal(t, 4, count())
	assert.Equal(t, 4, count())
	assert.Zero(t, hung, "only the third use hangs")
	start = time.Now()
	assert.Equal(t, 4, count())
	assert.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond)
	assert.Equal(t, 4, count())
	assert.Equal(t, 1, hung)

	tx, err := db.Begin()
	require.NoError(t, err)
	_, err = tx.Exec("DELETE FROM things")
	require.NoError(t, err)
	faults.Refuse()
	assert.Error(t, tx.Commit())
	assert.ErrorIs(t, db.Ping(), testutils.ErrUnreachable)
	faults.Restore()
	assert.Equal(t, 4, count(), "the transaction was rolled back")

	_, err = faults.Open("no such driver", "")
	assert.Error(t, err)
}

// BehindProxy puts the proxy's address into each form of connection string, and
// changes nothing else but MongoDB's directConnection.
func TestDatabasesBehindAProxy(t *testing.T) {
	for _, tc := range []struct{ name, dsn, want string }{
		{"sql/postgres", "postgres://postgres:secret@127.0.0.1:%s/testdb?sslmode=disable", ""},
		{"bun/mysql", "root:secret@tcp(127.0.0.1:%s)/test?tls=false", ""},
		{"gorm/sqlserver", "sqlserver://sa:secret@127.0.0.1:%s?database=master", ""},
		{"mongo", "mongodb://127.0.0.1:%s/behemoth", "?directConnection=true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := databaseNamed(t, tc.name)
			dsn, proxy, err := database.BehindProxy(t, "127.0.0.1", fmt.Sprintf(tc.dsn, "1"))
			require.NoError(t, err)
			_, port, err := net.SplitHostPort(proxy.Address())
			require.NoError(t, err)
			assert.Equal(t, fmt.Sprintf(tc.dsn, port)+tc.want, dsn)
		})
	}
	dsn, proxy, err := databaseNamed(t, "sql/sqlite").BehindProxy(t, "127.0.0.1", "file:x.db")
	require.NoError(t, err)
	assert.Nil(t, proxy)
	assert.Equal(t, "file:x.db", dsn)
}

func databaseNamed(t *testing.T, name string) testutils.Database {
	t.Helper()
	for _, database := range testutils.Databases() {
		if database.Name == name {
			return database
		}
	}
	t.Fatalf("no database %q", name)
	return testutils.Database{}
}
