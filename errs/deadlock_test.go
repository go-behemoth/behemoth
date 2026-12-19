package errs

import (
	"errors"
	"fmt"
	"testing"
)

// A deadlock is told apart through every layer that wraps it, and is
// otherwise the database error it was before: a client gets the same code
// and message.
func TestDeadlock(t *testing.T) {
	cause := errors.New("Error 1213 (40001): Deadlock found")
	err := NewDeadlock("DeleteMany", cause)
	for name, e := range map[string]error{
		"as returned":    err,
		"through %w":     fmt.Errorf("store: purge tokens: %w", err),
		"joined":         errors.Join(errors.New("another"), err),
		"through WrapOp": WrapOp("Store.Purge", "token", err),
	} {
		if !IsDeadlock(e) {
			t.Errorf("%s: IsDeadlock is false", name)
		}
		if !errors.Is(e, cause) {
			t.Errorf("%s: the driver's error is not in the chain", name)
		}
	}

	got, _ := errors.AsType[*DomainError](err)
	want, _ := errors.AsType[*DomainError](NewDatabaseError("DeleteMany", cause))
	if got.Category != want.Category || got.Code != want.Code || got.PublicMessage != want.PublicMessage ||
		got.InternalMessage != want.InternalMessage || got.Retryable != want.Retryable {
		t.Errorf("NewDeadlock = %+v, want the fields of %+v", got, want)
	}

	for _, other := range []error{nil, cause, NewDatabaseError("DeleteMany", cause), NewNotFound("FindOne", "token", nil)} {
		if IsDeadlock(other) {
			t.Errorf("IsDeadlock(%v) is true", other)
		}
	}
}
