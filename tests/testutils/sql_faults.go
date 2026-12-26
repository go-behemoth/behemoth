package testutils

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"time"
)

// The errors of the faults that SQLFaults causes.
var (
	ErrBrokenRead  = errors.New("the connection was lost during the read")
	ErrLostCommit  = errors.New("the connection was lost before the commit was confirmed")
	ErrUnreachable = errors.New("the database can't be reached")
)

// SQLFaults makes a SQL database fail on request. It wraps the driver of
// database/sql, below the storage adapters, so a test sees what an adapter
// makes of the failure. Until a method sets a fault, nothing fails.
//
// A Proxy in front of the server covers what happens on the network. SQLFaults
// covers what a proxy can't aim at, such as a read that ends after its first
// row, and SQLite, which has no server.
type SQLFaults struct {
	mu          sync.Mutex
	table       string // reads that name it end early
	after       int    // the number of rows they return first
	badCommit   int    // the number of the commit that fails, counted from 1, or 0 for none
	committed   bool   // whether the database carries that commit out
	delay       time.Duration
	unreachable bool
	hang        chan struct{} // closed when the database goes on, nil when it does not hang
	uses        int           // how many more uses there are until the database hangs, or 0 when it doesn't
	hangs       func()        // called at that use
}

// Break ends each query that names table after it has returned the given
// number of rows, as a deadlock or a lost connection does: the query succeeds,
// and the error comes while its rows are read. An empty table ends the breaking.
func (f *SQLFaults) Break(table string, after int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.table, f.after = table, after
}

// LoseCommit makes one commit succeed in the database and return ErrLostCommit.
// after is the number of commits that work before it.
func (f *SQLFaults) LoseCommit(after int) { f.failCommit(after+1, true) }

// FailCommit makes one commit return ErrLostCommit before it reaches the
// database, which then rolls the transaction back. after counts as it does for
// LoseCommit.
func (f *SQLFaults) FailCommit(after int) { f.failCommit(after+1, false) }

func (f *SQLFaults) failCommit(number int, committed bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.badCommit, f.committed = number, committed
}

// Delay makes every statement, commit, and new connection wait for d first.
func (f *SQLFaults) Delay(d time.Duration) {
	f.set(d, false, false)
}

// Hang makes every statement, commit, and new connection wait until its
// context ends, or another method is called.
func (f *SQLFaults) Hang() { f.set(0, true, false) }

// HangAt makes the database hang, as Hang does, from its use number n on. A use is
// a statement, a commit, or a new connection, and the next one is number 1. hangs
// is called once, when that use begins to wait.
func (f *SQLFaults) HangAt(n int, hangs func()) {
	f.set(0, false, false)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uses, f.hangs = n, hangs
}

// count counts a use for HangAt.
func (f *SQLFaults) count() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uses == 0 {
		return
	}
	if f.uses--; f.uses == 0 {
		f.hang = make(chan struct{})
		f.hangs()
	}
}

// Refuse ends every connection at its next use, and refuses new ones.
func (f *SQLFaults) Refuse() { f.set(0, false, true) }

// Restore ends every fault.
func (f *SQLFaults) Restore() {
	f.Break("", 0)
	f.failCommit(0, false)
	f.set(0, false, false)
}

func (f *SQLFaults) set(delay time.Duration, hang, unreachable bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hang != nil {
		close(f.hang)
		f.hang = nil
	}
	if hang {
		f.hang = make(chan struct{})
	}
	f.delay, f.unreachable, f.uses = delay, unreachable, 0
}

// reach applies the current delay, hang, or refusal. It returns an error when
// the database can't be reached or ctx ends first.
func (f *SQLFaults) reach(ctx context.Context) error {
	f.count()
	for {
		f.mu.Lock()
		hang, delay, unreachable := f.hang, f.delay, f.unreachable
		f.mu.Unlock()
		if hang != nil {
			select {
			case <-hang:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if unreachable {
			return ErrUnreachable
		}
		if delay == 0 {
			return nil
		}
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// rowsOf returns how many rows a query returns before it breaks, or -1 when it
// does not break.
func (f *SQLFaults) rowsOf(query string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.table == "" || !strings.Contains(query, f.table) {
		return -1
	}
	return f.after
}

// commit reports whether the commit that starts now returns an error, and
// whether the database still carries it out.
func (f *SQLFaults) commit() (fails, committed bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.badCommit == 0 {
		return false, false
	}
	f.badCommit--
	return f.badCommit == 0, f.committed
}

// Open opens a database as sql.Open does, with the faults of f.
func (f *SQLFaults) Open(driverName, dsn string) (*sql.DB, error) {
	plain, err := sql.Open(driverName, dsn) // only looks up the driver, and opens no connection
	if err != nil {
		return nil, err
	}
	defer plain.Close()
	var connector driver.Connector = dsnConnector{plain.Driver(), dsn}
	if withContext, ok := plain.Driver().(driver.DriverContext); ok {
		if connector, err = withContext.OpenConnector(dsn); err != nil {
			return nil, err
		}
	}
	return sql.OpenDB(faultConnector{connector, f}), nil
}

// dsnConnector connects through a driver that has no connector of its own, as
// sql.Open does.
type dsnConnector struct {
	driver driver.Driver
	dsn    string
}

func (c dsnConnector) Driver() driver.Driver                        { return c.driver }
func (c dsnConnector) Connect(context.Context) (driver.Conn, error) { return c.driver.Open(c.dsn) }

type faultConnector struct {
	driver.Connector
	faults *SQLFaults
}

func (c faultConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := c.faults.reach(ctx); err != nil {
		return nil, err
	}
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return newFaultConn(conn, c.faults)
}

// database/sql looks for optional interfaces on what a driver returns, and
// takes another path through the driver when one is missing. So that a test
// takes the path that production takes, the types below pass on the interfaces
// of the driver's own types. These two list what all four supported drivers
// have, and wrapping a driver that lacks one of them is an error.
type (
	wrappedConn interface {
		driver.Conn
		driver.ConnPrepareContext
		driver.ConnBeginTx
		driver.Pinger
		driver.SessionResetter
		driver.Validator
	}
	wrappedStmt interface {
		driver.Stmt
		driver.StmtQueryContext
		driver.StmtExecContext
	}
)

func newFaultConn(conn driver.Conn, faults *SQLFaults) (driver.Conn, error) {
	known, ok := conn.(wrappedConn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("SQLFaults can't wrap a %T", conn)
	}
	c := &faultConn{wrappedConn: known, faults: faults}
	queryer, queries := conn.(driver.QueryerContext)
	execer, execs := conn.(driver.ExecerContext)
	if queries && execs {
		return &faultDirectConn{c, queryer, execer}, nil
	}
	return c, nil // SQL Server's driver prepares every statement
}

type faultConn struct {
	wrappedConn
	faults *SQLFaults
	lost   bool // the pool must discard the connection
}

// reach is SQLFaults.reach for an open connection, which is lost after an
// error. For an unreachable database it returns driver.ErrBadConn, as a driver
// does when it finds its connection closed. database/sql then opens a new one.
func (c *faultConn) reach(ctx context.Context) error {
	if c.lost {
		return driver.ErrBadConn
	}
	err := c.faults.reach(ctx)
	if err != nil {
		c.lost = true
	}
	if errors.Is(err, ErrUnreachable) {
		return driver.ErrBadConn
	}
	return err
}

func (c *faultConn) IsValid() bool { return !c.lost && c.wrappedConn.IsValid() }

func (c *faultConn) Ping(ctx context.Context) error {
	if err := c.reach(ctx); err != nil {
		return err
	}
	return c.wrappedConn.Ping(ctx)
}

func (c *faultConn) CheckNamedValue(value *driver.NamedValue) error {
	if checker, ok := c.wrappedConn.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(value)
	}
	return driver.ErrSkip // database/sql then converts the value itself
}

func (c *faultConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := c.reach(ctx); err != nil {
		return nil, err
	}
	stmt, err := c.wrappedConn.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	known, ok := stmt.(wrappedStmt)
	if !ok {
		_ = stmt.Close()
		return nil, fmt.Errorf("SQLFaults can't wrap a %T", stmt)
	}
	return &faultStmt{wrappedStmt: known, conn: c, query: query}, nil
}

func (c *faultConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := c.reach(ctx); err != nil {
		return nil, err
	}
	tx, err := c.wrappedConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return faultTx{tx, c}, nil
}

// faultDirectConn is a faultConn of a driver that runs a statement without
// preparing it.
type faultDirectConn struct {
	*faultConn
	queryer driver.QueryerContext
	execer  driver.ExecerContext
}

func (c *faultDirectConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.reach(ctx); err != nil {
		return nil, err
	}
	rows, err := c.queryer.QueryContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	return newFaultRows(rows, c.faults.rowsOf(query)), nil
}

func (c *faultDirectConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.reach(ctx); err != nil {
		return nil, err
	}
	return c.execer.ExecContext(ctx, query, args)
}

type faultStmt struct {
	wrappedStmt
	conn  *faultConn
	query string
}

// CheckNamedValue asks the statement or, when that has no checker, its
// connection, in the order of database/sql. It doesn't pass on a statement's
// ColumnConverter. Of the four drivers only MySQL's has one, and its checker
// converts every value first.
func (s *faultStmt) CheckNamedValue(value *driver.NamedValue) error {
	if checker, ok := s.wrappedStmt.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(value)
	}
	return s.conn.CheckNamedValue(value)
}

func (s *faultStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if err := s.conn.reach(ctx); err != nil {
		return nil, err
	}
	rows, err := s.wrappedStmt.QueryContext(ctx, args)
	if err != nil {
		return nil, err
	}
	return newFaultRows(rows, s.conn.faults.rowsOf(s.query)), nil
}

func (s *faultStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if err := s.conn.reach(ctx); err != nil {
		return nil, err
	}
	return s.wrappedStmt.ExecContext(ctx, args)
}

type faultTx struct {
	driver.Tx
	conn *faultConn
}

// Commit commits nothing when the database can't be reached. The pool then
// closes the connection, and the database rolls back.
func (tx faultTx) Commit() error {
	if err := tx.conn.reach(context.Background()); err != nil {
		return err
	}
	fails, committed := tx.conn.faults.commit()
	if !fails || committed {
		if err := tx.Tx.Commit(); err != nil || !fails {
			return err
		}
	}
	tx.conn.lost = true
	return ErrLostCommit
}

func (tx faultTx) Rollback() error {
	if err := tx.conn.reach(context.Background()); err != nil {
		return err
	}
	return tx.Tx.Rollback()
}

// faultRows returns left more rows and then ErrBrokenRead, or every row when
// left is negative. For an optional method that the driver's rows lack, it
// returns what database/sql assumes in that case.
type faultRows struct {
	driver.Rows
	left int
}

func (r *faultRows) next(advance func() error) error {
	if r.left == 0 {
		return ErrBrokenRead
	}
	if r.left > 0 {
		r.left--
	}
	return advance()
}

func (r *faultRows) Next(dest []driver.Value) error {
	return r.next(func() error { return r.Rows.Next(dest) })
}

func (r *faultRows) HasNextResultSet() bool {
	rows, ok := r.Rows.(driver.RowsNextResultSet)
	return ok && rows.HasNextResultSet()
}

func (r *faultRows) NextResultSet() error {
	if rows, ok := r.Rows.(driver.RowsNextResultSet); ok {
		return rows.NextResultSet()
	}
	return io.EOF
}

func (r *faultRows) ColumnTypeScanType(index int) reflect.Type {
	if rows, ok := r.Rows.(driver.RowsColumnTypeScanType); ok {
		return rows.ColumnTypeScanType(index)
	}
	return reflect.TypeFor[any]()
}

func (r *faultRows) ColumnTypeDatabaseTypeName(index int) string {
	if rows, ok := r.Rows.(driver.RowsColumnTypeDatabaseTypeName); ok {
		return rows.ColumnTypeDatabaseTypeName(index)
	}
	return ""
}

func (r *faultRows) ColumnTypeLength(index int) (length int64, ok bool) {
	if rows, ok := r.Rows.(driver.RowsColumnTypeLength); ok {
		return rows.ColumnTypeLength(index)
	}
	return 0, false
}

func (r *faultRows) ColumnTypeNullable(index int) (nullable, ok bool) {
	if rows, ok := r.Rows.(driver.RowsColumnTypeNullable); ok {
		return rows.ColumnTypeNullable(index)
	}
	return false, false
}

func (r *faultRows) ColumnTypePrecisionScale(index int) (precision, scale int64, ok bool) {
	if rows, ok := r.Rows.(driver.RowsColumnTypePrecisionScale); ok {
		return rows.ColumnTypePrecisionScale(index)
	}
	return 0, 0, false
}
