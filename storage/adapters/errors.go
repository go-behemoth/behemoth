package adapters

import (
	"database/sql"
	"errors"
	"strings"

	"github.com/go-behemoth/behemoth/errs"
)

// SentinelKind is an adapter-level failure kind; Classify turns it into the
// matching errs category. Exported for adapters in their own modules.
type SentinelKind int

const (
	SentinelNotFound SentinelKind = iota
	SentinelDuplicateKey
	SentinelForeignKey
	SentinelConstraintViolation
	SentinelTxDone
	SentinelUndefinedTable
	SentinelUnknown
	SentinelDeadlock
)

// Classify is the one place "what kind of failure is this" gets decided.
// All adapters should use this function to return classified errors, rather than returning errs directly.
// The main reason for this is to maintain consistency across different adapters
func Classify(op, entity string, sentinel SentinelKind, cause error) error {
	switch sentinel {
	case SentinelNotFound:
		return errs.NewNotFound(op, entity, cause)
	case SentinelDuplicateKey:
		return errs.NewDuplicateKey(op, entity, cause)
	case SentinelForeignKey:
		return errs.NewForeignKeyViolation(op, entity, cause)
	case SentinelTxDone:
		return errs.NewTransactionError(op, cause)
	case SentinelUndefinedTable:
		return errs.NewUndefinedTable(op, entity, cause)
	case SentinelDeadlock:
		return errs.NewDeadlock(op, cause)
	default:
		return errs.NewDatabaseError(op, cause)
	}
}

// MapStdSQLErrors classifies the errors database/sql itself returns, the same
// for every SQL adapter. ok is false when err needs driver-specific mapping.
func MapStdSQLErrors(op, entity string, err error) (classified error, ok bool) {
	switch {
	case err == nil:
		return nil, true
	case errors.Is(err, sql.ErrNoRows):
		return Classify(op, entity, SentinelNotFound, err), true
	case errors.Is(err, sql.ErrTxDone):
		return Classify(op, entity, SentinelTxDone, err), true
	default:
		return nil, false
	}
}

// MissingTable reports whether err says that a table doesn't exist. Like
// ConstraintKind, it works without knowing the driver, for the adapters over
// an application's connection (GORM, bun). It reads the SQLSTATE where the
// driver exposes one (42P01 on PostgreSQL), SQL Server's error number where
// the driver exposes it (208), and otherwise the engine's own text (SQLite,
// MySQL's 1146, SQL Server).
func MissingTable(err error) bool {
	if err == nil {
		return false
	}
	var withState interface{ SQLState() string }
	var withField interface{ Field(byte) string }
	var withNumber interface{ SQLErrorNumber() int32 }
	switch {
	case errors.As(err, &withState):
		return withState.SQLState() == "42P01" // undefined_table
	case errors.As(err, &withField):
		return withField.Field('C') == "42P01"
	case errors.As(err, &withNumber):
		return withNumber.SQLErrorNumber() == 208 // invalid object name
	}
	msg := err.Error()
	for _, substr := range []string{
		"no such table",       // SQLite
		"Error 1146",          // MySQL ER_NO_SUCH_TABLE
		"Invalid object name", // SQL Server 208
	} {
		if strings.Contains(msg, substr) {
			return true
		}
	}
	return false
}

// Deadlock reports whether err says that the database ended a statement to
// break a deadlock. Like MissingTable, it works without knowing the driver:
// it reads the SQLSTATE (40P01 on PostgreSQL) or SQL Server's error number
// (1205) where the driver exposes one, and otherwise the engine's own text
// (MySQL's 1213, SQL Server). A lock that timed out is not a deadlock:
// MySQL's error for that is also numbered 1205.
func Deadlock(err error) bool {
	if err == nil {
		return false
	}
	var withState interface{ SQLState() string }
	var withField interface{ Field(byte) string }
	var withNumber interface{ SQLErrorNumber() int32 }
	switch {
	case errors.As(err, &withState):
		return withState.SQLState() == "40P01" // deadlock_detected
	case errors.As(err, &withField):
		return withField.Field('C') == "40P01"
	case errors.As(err, &withNumber):
		return withNumber.SQLErrorNumber() == 1205
	}
	msg := err.Error()
	return strings.Contains(msg, "Error 1213") || // MySQL ER_LOCK_DEADLOCK
		strings.Contains(msg, "was deadlocked on") // SQL Server 1205
}

// ConstraintKind classifies a constraint violation without knowing the
// driver — for adapters over an application's connection (bun), whose driver
// is the application's choice. It reads the SQLSTATE where the driver exposes
// one (lib/pq, pgx, bun's pgdriver) and otherwise the engines' own codes in
// the message (SQLite, MySQL, SQL Server). SentinelUnknown: not a constraint
// violation it recognizes.
func ConstraintKind(err error) SentinelKind {
	if err == nil {
		return SentinelUnknown
	}
	var state string
	var withState interface{ SQLState() string }
	var withField interface{ Field(byte) string }
	switch {
	case errors.As(err, &withState):
		state = withState.SQLState()
	case errors.As(err, &withField):
		state = withField.Field('C')
	}
	switch state {
	case "23505":
		return SentinelDuplicateKey
	case "23503":
		return SentinelForeignKey
	}

	msg := err.Error()
	for _, m := range []struct {
		substr string
		kind   SentinelKind
	}{
		{"UNIQUE constraint failed", SentinelDuplicateKey},      // SQLite
		{"FOREIGN KEY constraint failed", SentinelForeignKey},   // SQLite
		{"Error 1062", SentinelDuplicateKey},                    // MySQL ER_DUP_ENTRY
		{"Error 1452", SentinelForeignKey},                      // MySQL ER_NO_REFERENCED_ROW_2
		{"Cannot insert duplicate key", SentinelDuplicateKey},   // SQL Server 2601 / 2627
		{"conflicted with the FOREIGN KEY", SentinelForeignKey}, // SQL Server 547
	} {
		if strings.Contains(msg, m.substr) {
			return m.kind
		}
	}
	return SentinelUnknown
}
