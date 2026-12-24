//go:build !go1.27

package testutils

import "database/sql/driver"

// newFaultRows returns rows that break after left of them.
func newFaultRows(rows driver.Rows, left int) driver.Rows { return &faultRows{rows, left} }
