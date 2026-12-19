package adapters

import (
	"errors"
	"fmt"
	"testing"
)

type stateErr string // an error with a SQLSTATE, as lib/pq's and pgx's have

func (e stateErr) Error() string    { return "state " + string(e) }
func (e stateErr) SQLState() string { return string(e) }

type fieldErr string // an error with fields, as bun's pgdriver's has

func (e fieldErr) Error() string { return "field " + string(e) }
func (e fieldErr) Field(f byte) string {
	if f == 'C' {
		return string(e)
	}
	return ""
}

type numberErr int32 // an error with a number, as go-mssqldb's has

func (e numberErr) Error() string         { return fmt.Sprintf("number %d", int32(e)) }
func (e numberErr) SQLErrorNumber() int32 { return int32(e) }

// MissingTable recognizes a missing table by the SQLSTATE, by SQL Server's
// number, or by the engine's text, through wrapping, and nothing else.
func TestMissingTable(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{stateErr("42P01"), true},
		{fmt.Errorf("query: %w", stateErr("42P01")), true},
		{fieldErr("42P01"), true},
		{numberErr(208), true},
		{errors.New("no such table: absent_rows"), true},
		{errors.New("Error 1146 (42S02): Table 'db.absent_rows' doesn't exist"), true},
		{errors.New("mssql: Invalid object name 'absent_rows'."), true},

		{nil, false},
		{stateErr("23505"), false},
		{stateErr("42703"), false}, // undefined_column
		{fieldErr("23503"), false},
		{numberErr(2627), false},
		{errors.New("UNIQUE constraint failed: users.email"), false},
		{errors.New("Error 1062 (23000): Duplicate entry"), false},
		{errors.New("connection refused"), false},
	} {
		if got := MissingTable(tc.err); got != tc.want {
			t.Errorf("MissingTable(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// Deadlock recognizes a deadlock by the SQLSTATE, by SQL Server's number, or
// by the engine's text, through wrapping. A lock timeout is not one.
func TestDeadlock(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{stateErr("40P01"), true},
		{fmt.Errorf("query: %w", stateErr("40P01")), true},
		{fieldErr("40P01"), true},
		{numberErr(1205), true},
		{errors.New("Error 1213 (40001): Deadlock found when trying to get lock; try restarting transaction"), true},
		{errors.New("mssql: Transaction (Process ID 52) was deadlocked on lock resources with another process and has been chosen as the deadlock victim."), true},

		{nil, false},
		{stateErr("40001"), false}, // serialization_failure
		{fieldErr("55P03"), false}, // lock_not_available
		{numberErr(1222), false},   // lock request time out
		{errors.New("Error 1205 (HY000): Lock wait timeout exceeded; try restarting transaction"), false},
		{errors.New("database is locked"), false},
	} {
		if got := Deadlock(tc.err); got != tc.want {
			t.Errorf("Deadlock(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
