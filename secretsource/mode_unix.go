//go:build !windows

package secretsource

import "io/fs"

// othersCanRead reports whether mode lets users other than the file's owner
// and its group read the file.
func othersCanRead(mode fs.FileMode) bool {
	return mode.Perm()&0o004 != 0
}
