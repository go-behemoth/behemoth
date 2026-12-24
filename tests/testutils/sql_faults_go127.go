//go:build go1.27

package testutils

import "database/sql/driver"

// newFaultRows returns rows that end after left of them. From Go 1.27 on,
// database/sql reads rows that have the methods of driver.RowsColumnScanner
// through them, as MySQL's do.
func newFaultRows(rows driver.Rows, left int) driver.Rows {
	wrapped := &faultRows{rows, left}
	if scanner, ok := rows.(driver.RowsColumnScanner); ok {
		return &faultScannedRows{wrapped, scanner}
	}
	return wrapped
}

type faultScannedRows struct {
	*faultRows
	scanner driver.RowsColumnScanner
}

func (r *faultScannedRows) NextRow() error { return r.next(r.scanner.NextRow) }

func (r *faultScannedRows) ScanColumn(ctx driver.ScanContext, index int, dest any) error {
	return r.scanner.ScanColumn(ctx, index, dest)
}
