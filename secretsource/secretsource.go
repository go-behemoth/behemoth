// Package secretsource holds secret sources that read what a platform mounts
// or sets: the master secrets behemoth derives its keys from, and single
// secrets such as an OAuth client secret.
//
//   - Dir reads a directory with one file per version and a file named
//     current, as Kubernetes mounts a Secret and Docker mounts secrets. Its
//     Watch loads the directory again every interval, so a rotation needs no
//     restart.
//   - Env reads the versions from one environment variable, as
//     "1:<hex>,2:<hex>", and the current version from another.
//   - File and Variable each hold one secret, as version 1.
//
// A configuration file names a source in one of two ways. Config is the
// section that says where the master secret is, in a Dir or an Env. Decode,
// for config.With, builds the source of a single secret from a key such as an
// OAuth provider's client_secret: a File, a Dir or a Variable.
//
// A source reads at each Load and at no other time, and returns what it read.
// The key manager checks a master secret's encoding and length. A source's
// error names the file or the variable, and the version when there is one,
// and never holds any part of a secret. Dir and File refuse a file that other
// users can read.
//
// Package crypto reads no file and no environment variable. A secret that
// lives in one reaches crypto through a source of this package.
package secretsource

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"

	"github.com/go-behemoth/behemoth/errs"
)

// configError returns a configuration error of op, whose detail is format
// with args. No caller passes a secret in args.
func configError(op, format string, args ...any) error {
	return errs.NewConfigurationError(op, fmt.Sprintf(format, args...), nil)
}

// fileError returns a configuration error for err, from opening or reading
// the file or directory name. The path that err may hold is dropped, since
// name says it.
func fileError(op, name string, err error) error {
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		err = pathErr.Err
	}
	return errs.NewConfigurationError(op, fmt.Sprintf("%s: %v", name, err), err)
}

// readSecret reads the secret in file, which name names in errors. It refuses
// a directory, a file whose mode lets other users read it, and an empty file.
// It removes one trailing "\n" or "\r\n" from the content.
func readSecret(op, name string, file fs.File) (string, error) {
	info, err := file.Stat()
	if err != nil {
		return "", fileError(op, name, err)
	}
	if info.IsDir() {
		return "", configError(op, "%s is a directory", name)
	}
	if othersCanRead(info.Mode()) {
		return "", configError(op, "%s has mode %04o, which lets other users read it: set 0400, or 0440 with a group the process is in",
			name, uint32(info.Mode().Perm()))
	}
	content, err := io.ReadAll(file)
	if err != nil {
		return "", fileError(op, name, err)
	}
	secret := trimNewline(string(content))
	if secret == "" {
		return "", configError(op, "%s is empty", name)
	}
	return secret, nil
}

// trimNewline removes one trailing "\n" or "\r\n" from s, which editors and
// echo add to a file. It keeps every other byte.
func trimNewline(s string) string {
	if t, ok := strings.CutSuffix(s, "\r\n"); ok {
		return t
	}
	return strings.TrimSuffix(s, "\n")
}

// parseVersion returns the version that s names: a positive integer in plain
// decimal, such as "3", with no sign and no leading zero.
func parseVersion(s string) (int, bool) {
	if s == "" || s[0] == '0' {
		return 0, false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	v, err := strconv.Atoi(s)
	return v, err == nil
}

// lookupOr returns lookup, or os.LookupEnv when lookup is nil.
func lookupOr(lookup func(string) (string, bool)) func(string) (string, bool) {
	if lookup == nil {
		return os.LookupEnv
	}
	return lookup
}
