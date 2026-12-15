package store

import (
	"context"
	"fmt"
	"strconv"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
)

// DefaultResealBatchSize is the number of rows ResealColumn reads at a time
// when ResealOptions.BatchSize is 0.
const DefaultResealBatchSize = 500

// ResealOptions tunes a reseal.
type ResealOptions struct {
	// BatchSize is the number of rows read at a time. 0 means
	// DefaultResealBatchSize, and a negative value is a validation error.
	BatchSize int
	// DryRun counts the values sealed under the version, and changes
	// nothing.
	DryRun bool
}

// ResealReport says what a reseal did. Add sums the reports of several
// columns.
type ResealReport struct {
	// Resealed counts the values moved to the current version.
	Resealed int
	// Changed counts the values that another write replaced while the
	// reseal ran, such as a refreshed OAuth token. The newer value stays.
	Changed int
	// Failed lists the values that didn't open, and stay under the version.
	Failed []ResealFailure
	// Left counts the values still sealed under the version when the
	// reseal ended, those in Failed included. With DryRun, it counts the
	// values found. It stays 0 when the reseal returns an error.
	Left int
}

// Add adds the counts and failures of other to r.
func (r *ResealReport) Add(other ResealReport) {
	r.Resealed += other.Resealed
	r.Changed += other.Changed
	r.Failed = append(r.Failed, other.Failed...)
	r.Left += other.Left
}

// VersionCount counts the values of one column that depend on a key
// version. A plugin returns it from core.HashedValuesPlugin.CountHashed.
type VersionCount struct {
	// Table is the canonical name of the values' table.
	Table string
	// Column is the canonical name of their column.
	Column string
	// Count is the number of values.
	Count int
}

// ResealFailure names a value that didn't open: it isn't in the sealed
// form, it was changed, or the binding built from its row isn't the one it
// was sealed with. The value stays as it is.
type ResealFailure struct {
	// Table is the canonical name of the value's table.
	Table string
	// Key is the primary key of the value's row.
	Key string
	// Column is the canonical name of the value's column.
	Column string
	// Err is the error Open returned.
	Err error
}

// ResealColumn moves the values of column sealed under version to the
// current version, keeping their plaintext and their binding. model names
// the table, and binding builds a value's binding from its row (canonical
// column names), as the code that opens the value does.
//
// The rows are read in batches of opts.BatchSize, ordered by primary key.
// Each value is opened and sealed again, and written only while the row
// still holds the value that was read. A value that another write replaced
// in between is counted in Changed and left to that write. The write fires
// no data hooks and leaves updated_at as it is, since the value means the
// same thing.
//
// A value that doesn't open is listed in the report's Failed, and the
// reseal goes on. Every other error ends the reseal and is returned with
// the report so far. These include a version the encryptor doesn't hold
// (errs.CodeUnknownKeyVersion), a binding without a purpose or an owner,
// and a database error. Since only values still under the version are
// read, a reseal that ended early, or one that runs next to another, is
// safe to run again.
//
// It returns a validation error when version is below 1, when it is the
// version the encryptor seals with, when column isn't a column of model's
// table or is its primary key, and when opts.BatchSize is negative. A store
// without an encryptor returns a configuration error. With opts.DryRun it
// only counts the values, in Left.
//
// The store's own values go through Reseal. A plugin reseals the values it
// keeps with Seal by calling ResealColumn on its table.
func (s *Store) ResealColumn(ctx context.Context, model behemoth.Model, column string, version int,
	opts ResealOptions, binding func(row map[string]any) SealBinding) (ResealReport, error) {
	const op = "Store.ResealColumn"
	var report ResealReport
	table, pk := model.SchemaName(), model.PrimaryKeyName()
	if err := s.checkColumns(model, behemoth.M{column: nil}, op); err != nil {
		return report, err
	}
	switch {
	case column == pk:
		return report, errs.NewValidationError(op, table, fmt.Errorf("column %q is the primary key", column))
	case version < 1:
		return report, errs.NewValidationError(op, table, fmt.Errorf("key version %d is below 1", version))
	case opts.BatchSize < 0:
		return report, errs.NewValidationError(op, table, fmt.Errorf("batch size %d is negative", opts.BatchSize))
	case s.encryptor == nil:
		return report, errs.NewConfigurationError(op, "resealing a secret requires store.WithEncryptor", nil)
	}
	batchSize := opts.BatchSize
	if batchSize == 0 {
		batchSize = DefaultResealBatchSize
	}
	underVersion := clause.Condition{Field: column, Operator: clause.OpStartsWith, Value: sealPrefix + strconv.Itoa(version) + ":"}

	if !opts.DryRun {
		var cursor any
		for {
			where := clause.Expression{Logic: clause.OpAnd, Conditions: []clause.Condition{underVersion}}
			if cursor != nil {
				where.Conditions = append(where.Conditions, clause.Condition{Field: pk, Operator: clause.OpGreaterThan, Value: cursor})
			}
			rows, err := s.db.FindMany(ctx, model, where, &behemoth.QueryOptions{
				Limit: batchSize, OrderBy: behemoth.Order{Field: pk, Direction: behemoth.Asc}})
			if err != nil {
				return report, err
			}
			for _, found := range rows {
				row, err := rowOf(found)
				if err != nil {
					return report, err
				}
				cursor = row[pk]
				if err := s.resealValue(ctx, model, column, version, row, binding(row), &report); err != nil {
					return report, err
				}
			}
			if len(rows) < batchSize {
				break
			}
		}
	}

	left, err := s.db.Count(ctx, model, clause.Expression{Conditions: []clause.Condition{underVersion}})
	if err != nil {
		return report, err
	}
	report.Left = int(left)
	return report, nil
}

// resealValue seals the value of column in row (sealed under version) again
// under the current version, and writes it while the row still holds the
// old value. It records the outcome in report: Resealed, Changed when the
// row no longer holds the old value, or Failed when the value doesn't open.
// It returns the errors that end a reseal, described on ResealColumn.
func (s *Store) resealValue(ctx context.Context, model behemoth.Model, column string, version int,
	row map[string]any, binding SealBinding, report *ResealReport) error {
	const op = "Store.ResealColumn"
	table, pk := model.SchemaName(), model.PrimaryKeyName()
	sealed, _ := row[column].(string)
	plaintext, err := s.open(op, sealed, binding)
	if err != nil {
		if !unopenable(err) {
			return err
		}
		report.Failed = append(report.Failed, ResealFailure{Table: table, Key: fmt.Sprint(row[pk]), Column: column, Err: err})
		return nil
	}
	resealed, err := s.seal(op, plaintext, binding)
	if err != nil {
		return err
	}
	if current, _ := SealedKeyVersion(resealed); current == version {
		return errs.NewValidationError(op, table, fmt.Errorf("key version %d is the current version", version))
	}
	err = s.db.UpdateOne(ctx, model, clause.Expression{Logic: clause.OpAnd, Conditions: []clause.Condition{
		{Field: pk, Operator: clause.OpEqual, Value: row[pk]},
		{Field: column, Operator: clause.OpEqual, Value: sealed},
	}}, behemoth.M{column: resealed})
	switch {
	case errs.IsNotFound(err):
		report.Changed++
	case err != nil:
		return err
	default:
		report.Resealed++
	}
	return nil
}

// unopenable reports whether err, from open, is about the value itself: it
// isn't in the sealed form, it is too short, or it doesn't open with the
// binding. Every other error, such as a key version the encryptor doesn't
// hold, would fail every value alike.
func unopenable(err error) bool {
	return errs.IsCode(err, "invalid_sealed_value") || errs.IsCode(err, "invalid_payload") ||
		errs.IsCode(err, "short_cipher_length")
}

// rowOf returns the columns of m by canonical name.
func rowOf(m behemoth.Model) (map[string]any, error) {
	ser, ok := m.(behemoth.Serializable)
	if !ok {
		return nil, errs.SerializableNotImplemented()
	}
	return ser.ToMap()
}

// Reseal moves the store's own sealed values under version to the current
// version: the OAuth tokens of the accounts (models.AccountSecretColumns),
// each bound to its account and its column. It runs ResealColumn over each
// column, with the same options and errors, and returns the sum of their
// reports. A plugin's values go through the plugin's own reseal.
func (s *Store) Reseal(ctx context.Context, version int, opts ResealOptions) (ResealReport, error) {
	var report ResealReport
	for _, column := range models.AccountSecretColumns {
		columnReport, err := s.ResealColumn(ctx, &models.Account{}, column, version, opts, func(row map[string]any) SealBinding {
			id, _ := row[models.AccountID].(string)
			return accountBinding(id, column)
		})
		report.Add(columnReport)
		if err != nil {
			return report, err
		}
	}
	return report, nil
}
