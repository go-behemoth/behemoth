//go:build windows

package secretsource

import "io/fs"

// othersCanRead reports false. Windows has no mode bits for other users: on
// Windows, a FileMode only says whether the file is read-only.
func othersCanRead(fs.FileMode) bool {
	return false
}
