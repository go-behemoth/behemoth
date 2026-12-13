package secretsource

import "io/fs"

// DirOn returns a Dir that reads fsys, and names path in its errors. A test
// uses it to change the files between two reads of one load.
func DirOn(path string, fsys fs.FS) Dir {
	return Dir{Path: path, fsys: fsys}
}
