package secretsource

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/telemetry"
)

// DefaultInterval is how often a Dir loads its directory again when its
// Interval is zero.
const DefaultInterval = 30 * time.Second

// currentFile is the name of the file in a Dir that holds the current
// version's number.
const currentFile = "current"

// Dir reads versioned secrets from the directory at Path: one file per
// version, named by its number, such as 3, and a file named current that
// holds the current version's number. Its Watch loads the directory again
// every Interval, so a key manager over it picks up a rotation without a
// restart.
//
// A rotation takes two changes. First add the new version's file, and wait
// until every replica holds it: Interval, plus the platform's own delay,
// such as the kubelet's for a Kubernetes Secret. Then write the new version's
// number in current. A replica that made a version current before another
// replica held it would sign what the other replica refuses.
//
// The directory holds the source's files only. Names that start with a dot
// are skipped, such as the ..data link of a Kubernetes Secret. Any other name
// that is neither a version nor current is an error.
type Dir struct {
	// Path is the directory's path. Required.
	Path string

	// Interval is how often Watch loads the directory. Zero means
	// DefaultInterval, and a negative interval is an error.
	Interval time.Duration

	// Telemetry logs each load of Watch that fails. Nil means the telemetry
	// of what watches the Dir, which is engine.Boot's for the master secret
	// and for a service's key. A Watch that you call yourself then logs
	// nothing.
	Telemetry *telemetry.Telemetry

	fsys fs.FS // nil: the directory at Path; a test sets it
}

// Load reads current, then each version's file. Every change in a rotation
// adds a version, or moves current to a version the directory already holds,
// so an update that lands between the reads only adds versions: the version
// that current named is among those read.
//
// A version's file is refused when other users can read it, and so is an
// empty one. One trailing "\n" or "\r\n" is removed from each file. A wrong
// setting is a configuration error, so a key manager built over the Dir
// fails at its first load.
func (d Dir) Load(context.Context) (map[int]string, int, error) {
	const op = "secretsource.Dir"
	if d.Path == "" {
		return nil, 0, configError(op, "Path is empty")
	}
	if d.Interval < 0 {
		return nil, 0, configError(op, "Interval %s is negative", d.Interval)
	}
	fsys := d.fsys
	if fsys == nil {
		fsys = os.DirFS(d.Path)
	}

	current, err := d.readCurrent(op, fsys)
	if err != nil {
		return nil, 0, err
	}

	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, 0, fileError(op, d.Path, err)
	}
	secrets := make(map[int]string, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || name == currentFile {
			continue
		}
		version, ok := parseVersion(name)
		if !ok {
			return nil, 0, configError(op, "%s holds %q, which is neither a version, such as 3, nor %s", d.Path, name, currentFile)
		}
		secret, err := d.readVersion(op, fsys, name)
		if err != nil {
			return nil, 0, err
		}
		secrets[version] = secret
	}

	if len(secrets) == 0 {
		return nil, 0, configError(op, "%s holds no version's file", d.Path)
	}
	if _, ok := secrets[current]; !ok {
		return nil, 0, configError(op, "%s names version %d, which has no file in %s", d.at(currentFile), current, d.Path)
	}
	return secrets, current, nil
}

// readCurrent reads the version that the current file names. An error never
// quotes the file: a secret written there by mistake would end up in a log.
func (d Dir) readCurrent(op string, fsys fs.FS) (int, error) {
	content, err := fs.ReadFile(fsys, currentFile)
	if err != nil {
		return 0, fileError(op, d.at(currentFile), err)
	}
	version, ok := parseVersion(trimNewline(string(content)))
	if !ok {
		return 0, configError(op, "%s must hold the current version's number, such as 3", d.at(currentFile))
	}
	return version, nil
}

// readVersion reads the secret in the version's file name.
func (d Dir) readVersion(op string, fsys fs.FS, name string) (string, error) {
	file, err := fsys.Open(name)
	if err != nil {
		return "", fileError(op, d.at(name), err)
	}
	defer file.Close()
	return readSecret(op, d.at(name), file)
}

// at returns the path of the file name in the directory, for an error.
func (d Dir) at(name string) string {
	return filepath.Join(d.Path, name)
}

// Watch loads the directory every Interval until ctx is done, through a
// crypto.PollingWatcher, and reports each load to onUpdate. A load that
// fails is logged at Warn through Telemetry, and tried again at the next
// interval. Watch returns nil once ctx is done.
func (d Dir) Watch(ctx context.Context, onUpdate func(map[int]string, int)) error {
	interval := d.Interval
	if interval == 0 {
		interval = DefaultInterval
	}
	return crypto.NewPollingWatcher(d, interval, d.Telemetry).Watch(ctx, onUpdate)
}

// A compile-time check that Dir implements crypto.WatchableSecretSource.
// WithTelemetry returns d with tel as its Telemetry, or d as it is when it has
// one. The key manager calls it, so that a Dir from [Decode] logs too.
func (d Dir) WithTelemetry(tel *telemetry.Telemetry) crypto.SecretSource {
	if d.Telemetry == nil {
		d.Telemetry = tel
	}
	return d
}

var _ crypto.WatchableSecretSource = Dir{}
