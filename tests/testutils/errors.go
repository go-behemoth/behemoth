package testutils

import "github.com/go-behemoth/behemoth/errs"

// HoldsCode reports whether err, or an error it wraps, is an
// *errs.DomainError with code. errs.IsCode reads only the first DomainError
// of the chain, so it can't see the cause a refusal wraps.
func HoldsCode(err error, code string) bool {
	if err == nil {
		return false
	}
	if de, ok := err.(*errs.DomainError); ok && de.Code == code {
		return true
	}
	switch e := err.(type) {
	case interface{ Unwrap() error }:
		return HoldsCode(e.Unwrap(), code)
	case interface{ Unwrap() []error }:
		for _, inner := range e.Unwrap() {
			if HoldsCode(inner, code) {
				return true
			}
		}
	}
	return false
}
