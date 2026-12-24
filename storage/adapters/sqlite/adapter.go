package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/storage/adapters"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/utils"
	"github.com/mattn/go-sqlite3"
)

// SQLiteAdapter implements behemoth.Database for SQLite.
//
// Models are addressed by canonical names; every table and column name in the
// generated SQL goes through Resolver first. A nil Resolver maps every name to
// itself.
type SQLiteAdapter struct {
	DB       adapters.Querier
	Resolver behemoth.SchemaResolver

	// Logger receives the text of every statement at Debug. nil = none.
	// Set it with WithLogger.
	Logger telemetry.Logger
}

func NewSQLiteAdapter(db adapters.Querier, resolver behemoth.SchemaResolver) *SQLiteAdapter {
	return &SQLiteAdapter{DB: db, Resolver: resolver}
}

var _ behemoth.ForeignKeyChecker = (*SQLiteAdapter)(nil)

// CheckForeignKeys implements behemoth.ForeignKeyChecker. It asks the
// connection it gets from the pool whether it enforces foreign keys, and
// returns a configuration error that says how to switch them on when it does
// not. Boot calls it.
func (sqlt *SQLiteAdapter) CheckForeignKeys(ctx context.Context) error {
	var enabled int
	if err := sqlt.DB.QueryRowContext(ctx, adapters.SQLiteForeignKeysPragma).Scan(&enabled); err != nil {
		return fmt.Errorf("SQLiteAdapter.CheckForeignKeys: %w", err)
	}
	return adapters.SQLiteForeignKeysError("SQLiteAdapter.CheckForeignKeys", enabled)
}

// WithLogger makes the adapter write the text of every statement it runs to
// logger at Debug, and returns the adapter. Argument values are never
// logged: they hold password hashes and token hashes. Adapters bound to a
// transaction (see Transaction) log to the same logger.
func (sqlt *SQLiteAdapter) WithLogger(logger telemetry.Logger) *SQLiteAdapter {
	sqlt.Logger = logger
	return sqlt
}

// q is the connection statements run on: DB, logging each statement when a
// Logger is set.
func (sqlt *SQLiteAdapter) q() adapters.Querier {
	return adapters.LogQueries(sqlt.DB, sqlt.Logger, "storage.sqlite")
}

func (sqlt *SQLiteAdapter) names() behemoth.SchemaResolver {
	return adapters.ResolverOrIdentity(sqlt.Resolver)
}

// where renders expr with its fields resolved to physical columns.
func (sqlt *SQLiteAdapter) where(m behemoth.Model, expr *clause.Expression) (string, []any) {
	return adapters.BuildSQLWhereClause(adapters.PhysicalExpression(sqlt.names(), m, expr), adapters.DefaultClauseOption)
}

func (sqlt *SQLiteAdapter) Create(ctx context.Context, m behemoth.Model) error {
	_, ok := m.(behemoth.Serializable)
	if !ok {
		return errs.SerializableNotImplemented()
	}

	columns, values, _ := models.GenerateColumnValuePairs(m)
	placeholders := adapters.GeneratePlaceholdersSlice(
		adapters.DefaultClauseOption.Number,
		len(columns),
		adapters.DefaultClauseOption.Placeholder,
		adapters.DefaultClauseOption.UseNumberedPlaceholder,
	)

	query := fmt.Sprintf(
		"INSERT INTO %s (%s) VALUES %s",
		adapters.PhysicalTable(sqlt.names(), m),
		strings.Join(adapters.PhysicalColumns(sqlt.names(), m, columns), ", "),
		placeholders,
	)

	_, err := sqlt.q().ExecContext(ctx, query, values...)
	return adapters.WrapWithCaller(err, m.SchemaName(), sqlt.mapErrors)
}

func (sqlt *SQLiteAdapter) FindOne(
	ctx context.Context,
	m behemoth.Model,
	whereExpression clause.Expression,
) (behemoth.Model, error) {
	_, ok := m.(behemoth.Serializable)
	if !ok {
		return nil, errs.SerializableNotImplemented()
	}

	// columns stay canonical: they key the map handed to FromMap.
	columns := adapters.ReadColumns(sqlt.names(), m, nil)
	values, valuePtrs := adapters.ScanTargets(len(columns))

	query := fmt.Sprintf(
		"SELECT %s FROM %s",
		strings.Join(adapters.PhysicalColumns(sqlt.names(), m, columns), ", "),
		adapters.PhysicalTable(sqlt.names(), m),
	)
	whereClause, args := sqlt.where(m, &whereExpression)
	if whereClause != "" {
		query += " WHERE " + whereClause
	}
	query += " LIMIT 1"

	row := sqlt.q().QueryRowContext(ctx, query, args...)

	if err := row.Scan(valuePtrs...); err != nil {
		return nil, adapters.WrapWithCaller(err, m.SchemaName(), sqlt.mapErrors)
	}

	return models.GenerateModelFromRows(m, columns, values)
}

func (sqlt *SQLiteAdapter) FindMany(
	ctx context.Context,
	m behemoth.Model,
	whereExpression clause.Expression,
	options *behemoth.QueryOptions,
) ([]behemoth.Model, error) {
	if _, ok := m.(behemoth.Serializable); !ok {
		return nil, errs.SerializableNotImplemented()
	}
	var (
		columns        []string
		values         []any
		valuePtrs      []any
		distinctClause string
		query          string
	)

	// columns stay canonical: they key the map handed to FromMap.
	var selected []string
	if options != nil {
		selected = options.Select
	}
	columns = adapters.ReadColumns(sqlt.names(), m, selected)
	values, valuePtrs = adapters.ScanTargets(len(columns))

	if options != nil && options.Distinct {
		distinctClause = "DISTINCT "
	}

	whereClause, args := sqlt.where(m, &whereExpression)

	query = fmt.Sprintf(
		"SELECT %s%s FROM %s",
		distinctClause,
		strings.Join(adapters.PhysicalColumns(sqlt.names(), m, columns), ", "),
		adapters.PhysicalTable(sqlt.names(), m),
	)
	if whereClause != "" {
		query += " WHERE " + whereClause
	}

	if options != nil {
		if options.OrderBy.Field != "" {
			query += fmt.Sprintf(" ORDER BY %s %s", adapters.PhysicalColumn(sqlt.names(), m, options.OrderBy.Field), options.OrderBy.Direction)
		}
		if options.Limit != 0 {
			query += fmt.Sprintf(" LIMIT %d", options.Limit)
		}
		if options.Offset != 0 {
			query += fmt.Sprintf(" OFFSET %d", options.Offset)
		}

	}

	rows, err := sqlt.q().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, adapters.WrapWithCaller(err, m.SchemaName(), sqlt.mapErrors)
	}

	defer rows.Close()

	var results []behemoth.Model
	for rows.Next() {
		err := rows.Scan(valuePtrs...)
		if err != nil {
			return nil, adapters.WrapWithCaller(err, m.SchemaName(), sqlt.mapErrors)
		}
		result, err := models.GenerateModelFromRows(m, columns, values)
		if err != nil {
			return nil, err
		}
		results = append(results, result)
	}
	if err := rows.Err(); err != nil {
		return nil, adapters.WrapWithCaller(err, m.SchemaName(), sqlt.mapErrors)
	}

	return results, nil
}

func (sqlt *SQLiteAdapter) Update(ctx context.Context, m behemoth.Model) error {
	_, ok := m.(behemoth.Serializable)
	if !ok {
		return errs.SerializableNotImplemented()
	}

	columns, values, _ := models.GenerateColumnValuePairs(m)
	query := fmt.Sprintf(
		"UPDATE %s SET %s WHERE %s = ?",
		adapters.PhysicalTable(sqlt.names(), m),
		adapters.GenerateSQLSETClause(
			adapters.PhysicalColumns(sqlt.names(), m, columns),
			adapters.DefaultClauseOption.Number,
			adapters.DefaultClauseOption.Placeholder,
			adapters.DefaultClauseOption.UseNumberedPlaceholder,
		),
		adapters.PhysicalColumn(sqlt.names(), m, m.PrimaryKeyName()),
	)

	res, err := sqlt.q().ExecContext(ctx, query, append(values, m.PrimaryKeyField())...)
	if err != nil {
		return adapters.WrapWithCaller(err, m.SchemaName(), sqlt.mapErrors)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return adapters.WrapWithCaller(err, m.SchemaName(), sqlt.mapErrors)
	}
	return adapters.ExpectOneRow("Update", m, n, nil)
}

func (sqlt *SQLiteAdapter) UpdateOne(
	ctx context.Context,
	m behemoth.Model,
	expr clause.Expression,
	updates behemoth.M,
) error {
	if len(updates) == 0 {
		return nil
	}

	columns, values := utils.MapToSlice(updates)
	whereClause, args := sqlt.where(m, &expr)
	table := adapters.PhysicalTable(sqlt.names(), m)
	pk := adapters.PhysicalColumn(sqlt.names(), m, m.PrimaryKeyName())

	// SQLite has no LIMIT on UPDATE in its default build, so a subquery picks
	// the row. A write locks the whole database, so concurrent updates run
	// one after another. The MySQL and SQL Server adapters don't use this
	// form: there the subquery's read takes a shared row lock and two
	// statements deadlock.
	selectQuery := fmt.Sprintf(
		"SELECT %s FROM %s WHERE %s LIMIT 1",
		pk,
		table,
		whereClause,
	)

	query := fmt.Sprintf(
		"UPDATE %s SET %s WHERE %s = (%s)",
		table,
		adapters.GenerateSQLSETClause(
			adapters.PhysicalColumns(sqlt.names(), m, columns),
			adapters.DefaultClauseOption.Number,
			adapters.DefaultClauseOption.Placeholder,
			adapters.DefaultClauseOption.UseNumberedPlaceholder,
		),
		pk,
		selectQuery,
	)
	// expr is repeated in the outer WHERE so it holds for the row as written
	// (the UpdateOne convention); SQLite reports matched rows.
	query += " AND (" + whereClause + ")"
	queryArgs := append(append(values, args...), args...)

	res, err := sqlt.q().ExecContext(ctx, query, queryArgs...)
	if err != nil {
		return adapters.WrapWithCaller(err, m.SchemaName(), sqlt.mapErrors)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return adapters.WrapWithCaller(err, m.SchemaName(), sqlt.mapErrors)
	}
	return adapters.ExpectOneRow("UpdateOne", m, n, nil)
}

func (sqlt *SQLiteAdapter) UpdateMany(
	ctx context.Context,
	m behemoth.Model,
	expr clause.Expression,
	updates behemoth.M,
) error {

	if len(updates) == 0 {
		return nil
	}

	columns, values := utils.MapToSlice(updates)
	whereExpression, args := sqlt.where(m, &expr)

	query := fmt.Sprintf(
		"UPDATE %s SET %s WHERE %s",
		adapters.PhysicalTable(sqlt.names(), m),
		adapters.GenerateSQLSETClause(
			adapters.PhysicalColumns(sqlt.names(), m, columns),
			adapters.DefaultClauseOption.Number,
			adapters.DefaultClauseOption.Placeholder,
			adapters.DefaultClauseOption.UseNumberedPlaceholder,
		),
		whereExpression,
	)

	_, err := sqlt.q().ExecContext(ctx, query, append(values, args...)...)

	return adapters.WrapWithCaller(err, m.SchemaName(), sqlt.mapErrors)
}

func (sqlt *SQLiteAdapter) Delete(ctx context.Context, m behemoth.Model) error {
	query := fmt.Sprintf(
		"DELETE FROM %s WHERE %s = ?",
		adapters.PhysicalTable(sqlt.names(), m),
		adapters.PhysicalColumn(sqlt.names(), m, m.PrimaryKeyName()),
	)
	res, err := sqlt.q().ExecContext(ctx, query, m.PrimaryKeyField())
	if err != nil {
		return adapters.WrapWithCaller(err, m.SchemaName(), sqlt.mapErrors)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return adapters.WrapWithCaller(err, m.SchemaName(), sqlt.mapErrors)
	}
	return adapters.ExpectOneRow("Delete", m, n, nil)
}

func (sqlt *SQLiteAdapter) DeleteOne(ctx context.Context, m behemoth.Model, expr clause.Expression) error {

	whereClause, args := sqlt.where(m, &expr)
	if whereClause == "" {
		return errs.NewValidationError(adapters.OpDeleteOne, "clause", nil)
	}

	table := adapters.PhysicalTable(sqlt.names(), m)
	pk := adapters.PhysicalColumn(sqlt.names(), m, m.PrimaryKeyName())

	selectQuery := fmt.Sprintf(
		"SELECT %s FROM %s WHERE %s LIMIT 1",
		pk,
		table,
		whereClause,
	)

	query := fmt.Sprintf(
		"DELETE FROM %s WHERE %s = (%s)",
		table,
		pk,
		selectQuery,
	)

	// expr is repeated in the outer WHERE so it holds for the row as deleted.
	query += " AND (" + whereClause + ")"
	res, err := sqlt.q().ExecContext(ctx, query, append(args, args...)...)
	if err != nil {
		return adapters.WrapWithCaller(err, m.SchemaName(), sqlt.mapErrors)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return adapters.WrapWithCaller(err, m.SchemaName(), sqlt.mapErrors)
	}
	return adapters.ExpectOneRow("DeleteOne", m, n, nil)
}

func (sqlt *SQLiteAdapter) DeleteMany(ctx context.Context, m behemoth.Model, expr clause.Expression) error {
	whereClause, args := sqlt.where(m, &expr)

	if whereClause == "" {
		return errs.NewValidationError(adapters.OpDeleteMany, "clause", nil)
	}

	query := fmt.Sprintf(
		"DELETE FROM %s WHERE %s",
		adapters.PhysicalTable(sqlt.names(), m),
		whereClause,
	)

	_, err := sqlt.q().ExecContext(ctx, query, args...)
	return adapters.WrapWithCaller(err, m.SchemaName(), sqlt.mapErrors)
}

func (sqlt *SQLiteAdapter) DeleteAll(ctx context.Context, m behemoth.Model) error {
	query := fmt.Sprintf(
		"DELETE FROM %s",
		adapters.PhysicalTable(sqlt.names(), m),
	)

	_, err := sqlt.q().ExecContext(ctx, query)
	return adapters.WrapWithCaller(err, m.SchemaName(), sqlt.mapErrors)
}

func (sqlt *SQLiteAdapter) Count(ctx context.Context, m behemoth.Model, expr clause.Expression) (int64, error) {
	whereClause, args := sqlt.where(m, &expr)

	query := fmt.Sprintf(
		"SELECT COUNT(*) FROM %s",
		adapters.PhysicalTable(sqlt.names(), m),
	)
	if whereClause != "" {
		query += " WHERE " + whereClause
	}

	var count int64
	if err := sqlt.q().QueryRowContext(ctx, query, args...).Scan(&count); err != nil {
		return 0, adapters.WrapWithCaller(err, m.SchemaName(), sqlt.mapErrors)
	}

	return count, nil
}

// Transaction runs fn with an adapter bound to one database transaction. fn's
// error rolls the transaction back and is returned as-is.
//
// Called on an adapter that is already bound to a transaction (the one
// Transaction hands to fn), it runs fn in that same transaction: nothing is
// begun, committed or rolled back here, and fn's error is returned for the
// outer call to roll back on. Code that is handed an adapter, such as a hook
// handler, can therefore call Transaction without knowing whether one is open.
func (sqlt *SQLiteAdapter) Transaction(ctx context.Context, fn behemoth.TransactionFunc) error {
	var db *sql.DB
	switch q := sqlt.DB.(type) {
	case *sql.DB:
		db = q
	case *sql.Tx:
		_, err := fn(ctx, sqlt)
		return err
	default:
		return errs.NewTransactionError("Transaction",
			fmt.Errorf("cannot begin a transaction on a %T; the adapter needs a *sql.DB", sqlt.DB))
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}

	defer func() {
		if p := recover(); p != nil {
			tx.Rollback()
			panic(p)
		}
	}()

	txAdapter := NewSQLiteAdapter(tx, sqlt.Resolver).WithLogger(sqlt.Logger)
	_, err = fn(ctx, txAdapter)

	if err != nil {
		if rollbackErr := tx.Rollback(); rollbackErr != nil {
			return errs.NewTransactionError("Transaction", rollbackErr)
		}
		return err
	}

	return tx.Commit()
}

// mapErrors classifies mattn/go-sqlite3 errors by result code. A unique
// violation names its columns, which the error gets.
func (sqlt *SQLiteAdapter) mapErrors(op, entity string, err error) error {
	if classified, ok := adapters.MapStdSQLErrors(op, entity, err); ok {
		return classified
	}

	switch {
	case isSQLiteMissingTable(err):
		return adapters.Classify(op, entity, adapters.SentinelUndefinedTable, err)
	case isSQLiteConstraintViolation(err):
		if isUniqueConstraint(err) {
			return adapters.KeyFinder{Dialect: adapters.DialectSQLite, Resolver: sqlt.names()}.DuplicateKey(op, entity, err)
		}
		if isForeignKeyConstraint(err) {
			return adapters.Classify(op, entity, adapters.SentinelForeignKey, err)
		}
		return adapters.Classify(op, entity, adapters.SentinelConstraintViolation, err)
	default:
		return adapters.Classify(op, entity, adapters.SentinelUnknown, err)
	}

}

// isSQLiteMissingTable matches "no such table: x". SQLite reports it with the
// generic SQLITE_ERROR code, so the message is the only distinguishing signal.
func isSQLiteMissingTable(err error) bool {
	if sqliteErr, ok := errors.AsType[sqlite3.Error](err); ok {
		return sqliteErr.Code == sqlite3.ErrError && strings.HasPrefix(sqliteErr.Error(), "no such table")
	}
	return false
}

func isSQLiteConstraintViolation(err error) bool {
	if sqliteErr, ok := errors.AsType[sqlite3.Error](err); ok { // mattn returns sqlite3.Error by value
		return sqliteErr.Code == sqlite3.ErrConstraint
	}
	return false
}

func isUniqueConstraint(err error) bool {
	if sqliteErr, ok := errors.AsType[sqlite3.Error](err); ok { // mattn returns sqlite3.Error by value
		return sqliteErr.ExtendedCode == sqlite3.ErrConstraintUnique ||
			sqliteErr.ExtendedCode == sqlite3.ErrConstraintPrimaryKey
	}
	return false
}

func isForeignKeyConstraint(err error) bool {
	if sqliteErr, ok := errors.AsType[sqlite3.Error](err); ok {
		return sqliteErr.ExtendedCode == sqlite3.ErrConstraintForeignKey
	}
	return false
}
