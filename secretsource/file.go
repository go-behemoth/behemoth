package secretsource

import (
	"context"
	"os"

	"github.com/go-behemoth/behemoth/crypto"
)

// File holds one secret, as version 1: the content of the file at Path, read
// at each Load. It suits a secret without versions, such as an OAuth client
// secret. The OAuth plugin loads its client secret at each use, so a replaced
// file takes effect at the next request. A master secret held in a File
// can't be rotated: the key manager refuses a new secret for version 1.
type File struct {
	// Path is the file's path. Required.
	Path string
}

// Load reads the file and returns its content as version 1, the current
// version. It removes one trailing "\n" or "\r\n". A missing or empty file is
// an error, and so is one whose mode lets other users read it.
func (f File) Load(context.Context) (map[int]string, int, error) {
	const op = "secretsource.File"
	if f.Path == "" {
		return nil, 0, configError(op, "Path is empty")
	}
	file, err := os.Open(f.Path)
	if err != nil {
		return nil, 0, fileError(op, f.Path, err)
	}
	defer file.Close()
	secret, err := readSecret(op, f.Path, file)
	if err != nil {
		return nil, 0, err
	}
	return map[int]string{1: secret}, 1, nil
}

// A compile-time check that File implements crypto.SecretSource.
var _ crypto.SecretSource = File{}
