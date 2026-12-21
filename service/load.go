package service

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/secretsource"
)

// fileVersion is the version of the configuration file's format that this
// service reads.
const fileVersion = 1

// defaultPurgeInterval is how often the service deletes old rows when the
// file doesn't say. The library's default is never: an application can run
// the purges from a schedule of its own, and a service has nothing else that
// would.
const defaultPurgeInterval = time.Hour

// defaultConfig returns the settings of a file that sets nothing: the
// defaults of the server section, which Server documents, and those that
// differ from the defaults of the library's structs. The zero value of a
// library struct means the library's own defaults.
func defaultConfig() Config {
	var cfg Config
	cfg.Purge.Interval = defaultPurgeInterval
	cfg.Server = Server{
		Address:           ":8080",
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxBodyBytes:      1 << 20,
		ShutdownTimeout:   8 * time.Second,
	}
	return cfg
}

// load reads the configuration file at path, and the variables of the
// environment (environ, in the form of os.Environ) that override its keys,
// into a Config over the service's defaults. It checks the format's version,
// the keys, and the kind of each value. It doesn't check that the settings
// work, and reads none of the secrets that the file names.
//
// The source says which place set each key. load's errors are configuration
// errors that start with that place: the file's path, or a variable's name.
// When several values are wrong, it joins an error for each with errors.Join.
func load(path string, environ []string) (*Config, source, error) {
	src := source{file: path}
	data, err := os.ReadFile(path)
	if err != nil {
		reason := err
		if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
			reason = pathErr.Err // without the path, which the message has
		}
		return nil, src, errs.NewConfigurationError(path, fmt.Sprintf("the configuration file can't be read: %v", reason), err)
	}
	file, err := parse(data)
	if err == nil {
		// The version says how the file is written, so it is checked before
		// the overrides, which can't change it.
		err = checkVersion(file)
	}
	if err != nil {
		return nil, src, errors.Join(src.problems(err)...)
	}

	var problems []error
	src.vars, problems = applyOverrides(file, environ)
	cfg := defaultConfig()
	if err := config.Decode(file, &cfg, config.With(secretsource.Decode)); err != nil {
		problems = append(problems, src.problems(err)...)
	}
	if len(problems) > 0 {
		return nil, src, errors.Join(problems...)
	}
	return &cfg, src, nil
}

// parse reads a configuration file (data), which is one YAML document with a
// map at its top level, and returns the map. JSON works too, since YAML
// includes it. A file that holds nothing, another kind of value, a key twice
// in one map, or a second document is an error.
//
// parse doesn't know the file's keys: the caller decodes the map into a
// Config.
func parse(data []byte) (map[string]any, error) {
	top, err := decodeYAML(data)
	if err != nil {
		return nil, err
	}
	switch top := top.(type) {
	case nil:
		return nil, errors.New("the file is empty")
	case map[string]any:
		return top, nil
	case map[any]any: // what the decoder returns for a map with another kind of key
		return nil, errors.New("a key at the top level of the file is not a string")
	default:
		return nil, errors.New("the top level of the file is not a map of sections")
	}
}

// errSecondDocument is the error of decodeYAML for data with more than one
// YAML document.
var errSecondDocument = errors.New(`there is a second YAML document: remove the "---" line that starts it, and keep everything in one document`)

// decodeYAML returns the value of the one YAML document in data, or nil when
// data holds none.
func decodeYAML(data []byte) (any, error) {
	d := yaml.NewDecoder(bytes.NewReader(data))
	var v any
	if err := d.Decode(&v); err != nil && !errors.Is(err, io.EOF) {
		return nil, yamlError(err)
	}
	// The decoder stops after the first document, so without this check
	// everything below a "---" would be ignored.
	switch err := d.Decode(new(any)); {
	case err == nil:
		return nil, errSecondDocument
	case !errors.Is(err, io.EOF):
		return nil, yamlError(err)
	}
	return v, nil
}

// checkVersion returns an error unless the version key of the file's top map
// (file) is fileVersion. The caller checks it before any other key: a file in
// a newer format then gets this one error, and not one for each key that this
// service doesn't know.
func checkVersion(file map[string]any) error {
	var top struct {
		Version *int `config:"version"` // nil when the file has none
	}
	if err := config.Decode(map[string]any{"version": file["version"]}, &top); err != nil {
		return err
	}
	switch {
	case top.Version == nil:
		return fmt.Errorf(`version is missing: add "version: %d" to the file`, fileVersion)
	case *top.Version != fileVersion:
		return fmt.Errorf("version is %d, and this service reads files of version %d only", *top.Version, fileVersion)
	}
	return nil
}

// yamlError returns a decoder's error (err) on one line. The library puts
// the problems it finds while it builds the values, such as a key that a map
// has twice, on a line each.
func yamlError(err error) error {
	if typeErr, ok := errors.AsType[*yaml.TypeError](err); ok {
		return fmt.Errorf("yaml: %s", strings.Join(typeErr.Errors, "; "))
	}
	return err
}
