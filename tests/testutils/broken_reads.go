package testutils

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/mattn/go-sqlite3"
)

// ErrBrokenRead is the error of a read that a BrokenReads ended.
var ErrBrokenRead = errors.New("the connection was lost during the read")

// BrokenReads makes reads of a SQLite database fail partway, as a deadlock or
// a lost connection does: the query succeeds, and the error comes while its
// rows are read. Until Break is called every read works.
type BrokenReads struct {
	mu    sync.Mutex
	table string
	after int
}

// OpenBrokenReads opens the SQLite database at dsn with a BrokenReads over it.
func OpenBrokenReads(t *testing.T, dsn string) (*sql.DB, *BrokenReads) {
	t.Helper()
	b := &BrokenReads{}
	db := sql.OpenDB(brokenConnector{dsn: dsn, reads: b})
	t.Cleanup(func() { db.Close() })
	return db, b
}

// Break ends each query that names table after it has returned the given
// number of rows. An empty table ends the breaking.
func (b *BrokenReads) Break(table string, after int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.table, b.after = table, after
}

// brokenConnector opens the connections of a database with BrokenReads.
type brokenConnector struct {
	dsn   string
	reads *BrokenReads
}

func (c brokenConnector) Driver() driver.Driver { return &sqlite3.SQLiteDriver{} }

func (c brokenConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.Driver().Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &brokenConn{SQLiteConn: conn.(*sqlite3.SQLiteConn), reads: c.reads}, nil
}

type brokenConn struct {
	*sqlite3.SQLiteConn
	reads *BrokenReads
}

func (c *brokenConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.SQLiteConn.QueryContext(ctx, query, args)
	c.reads.mu.Lock()
	defer c.reads.mu.Unlock()
	if err != nil || c.reads.table == "" || !strings.Contains(query, c.reads.table) {
		return rows, err
	}
	return &brokenRows{SQLiteRows: rows.(*sqlite3.SQLiteRows), left: c.reads.after}, nil
}

type brokenRows struct {
	*sqlite3.SQLiteRows
	left int
}

func (r *brokenRows) Next(dest []driver.Value) error {
	if r.left == 0 {
		return ErrBrokenRead
	}
	r.left--
	return r.SQLiteRows.Next(dest)
}
