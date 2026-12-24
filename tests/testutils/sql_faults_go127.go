//go:build go1.27

package testutils

import "database/sql/driver"

// newFaultRows returns rows that break after left of them. From Go 1.27 on,
// database/sql reads through driver.RowsColumnScanner when the driver's rows
// have it, as MySQL's do. The wrapped rows then have it too.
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
