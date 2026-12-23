package secretsource_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/secretsource"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A Dir returns each version's file under its number, and the version that
// current names. It removes one trailing newline from each file, skips the
// names that start with a dot, and reads a file that its group can read.
func TestDirReadsEachVersionAndTheCurrentOne(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "1", secretV1+"\n", 0o400)
	writeFile(t, dir, "2", secretV2+"\r\n", 0o440)
	writeFile(t, dir, "7", "kept\n\n", 0o400)
	writeFile(t, dir, "current", "2\n", 0o644)
	writeFile(t, dir, ".hidden", pasted, 0o644)
	require.NoError(t, os.Mkdir(filepath.Join(dir, "..data"), 0o755))

	secrets, current, err := secretsource.Dir{Path: dir}.Load(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, current)
	assert.Equal(t, map[int]string{1: secretV1, 2: secretV2, 7: "kept\n"}, secrets, "one newline is removed, and only one")
}

// A Dir refuses a wrong setting, a directory it can't read whole, and a file
// that other users can read. Each error is a configuration error that names
// the file or the setting, and holds no part of a secret.
func TestDirRefuses(t *testing.T) {
	skipOnWindows(t)
	cases := []struct {
		name  string
		setup func(t *testing.T, dir string) secretsource.Dir
		want  []string
	}{
		{"an empty path", func(*testing.T, string) secretsource.Dir { return secretsource.Dir{} }, []string{"Path is empty"}},
		{"a negative interval", func(_ *testing.T, dir string) secretsource.Dir {
			return secretsource.Dir{Path: dir, Interval: -time.Second}
		}, []string{"Interval -1s is negative"}},
		{"a directory that doesn't exist", func(_ *testing.T, dir string) secretsource.Dir {
			return secretsource.Dir{Path: filepath.Join(dir, "missing")}
		}, []string{"missing", "no such file"}},
		{"no current file", func(t *testing.T, dir string) secretsource.Dir {
			writeFile(t, dir, "1", secretV1, 0o400)
			return secretsource.Dir{Path: dir}
		}, []string{"current", "no such file"}},
		{"a secret in current", func(t *testing.T, dir string) secretsource.Dir {
			writeFile(t, dir, "1", secretV1, 0o400)
			writeFile(t, dir, "current", pasted, 0o400)
			return secretsource.Dir{Path: dir}
		}, []string{"current must hold the current version's number"}},
		{"current naming a version without a file", func(t *testing.T, dir string) secretsource.Dir {
			writeFile(t, dir, "1", secretV1, 0o400)
			writeFile(t, dir, "current", "2", 0o400)
			return secretsource.Dir{Path: dir}
		}, []string{"names version 2, which has no file"}},
		{"no version", func(t *testing.T, dir string) secretsource.Dir {
			writeFile(t, dir, "current", "1", 0o400)
			return secretsource.Dir{Path: dir}
		}, []string{"holds no version's file"}},
		{"a name with a suffix", func(t *testing.T, dir string) secretsource.Dir {
			writeFile(t, dir, "current", "1", 0o400)
			writeFile(t, dir, "1.hex", secretV1, 0o400)
			return secretsource.Dir{Path: dir}
		}, []string{`"1.hex"`, "neither a version"}},
		{"a leading zero", func(t *testing.T, dir string) secretsource.Dir {
			writeFile(t, dir, "current", "1", 0o400)
			writeFile(t, dir, "01", secretV1, 0o400)
			return secretsource.Dir{Path: dir}
		}, []string{`"01"`}},
		{"version zero", func(t *testing.T, dir string) secretsource.Dir {
			writeFile(t, dir, "current", "1", 0o400)
			writeFile(t, dir, "0", secretV1, 0o400)
			return secretsource.Dir{Path: dir}
		}, []string{`"0"`}},
		{"a version that is a directory", func(t *testing.T, dir string) secretsource.Dir {
			writeFile(t, dir, "current", "1", 0o400)
			require.NoError(t, os.Mkdir(filepath.Join(dir, "1"), 0o700))
			return secretsource.Dir{Path: dir}
		}, []string{"1 is a directory"}},
		{"an empty version", func(t *testing.T, dir string) secretsource.Dir {
			writeFile(t, dir, "current", "1", 0o400)
			writeFile(t, dir, "1", "\n", 0o400)
			return secretsource.Dir{Path: dir}
		}, []string{"1 is empty"}},
		{"a version others can read", func(t *testing.T, dir string) secretsource.Dir {
			writeFile(t, dir, "current", "1", 0o400)
			writeFile(t, dir, "1", secretV1, 0o644)
			return secretsource.Dir{Path: dir}
		}, []string{"has mode 0644, which lets other users read it", "0400"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			_, _, err := c.setup(t, dir).Load(t.Context())
			assertConfigError(t, err, c.want, secretV1, pasted)
		})
	}
}

// updateAfterFirstRead is a file system that switches from before to after
// once its first file is opened, as if an update landed between two reads of
// one load.
type updateAfterFirstRead struct {
	before, after fstest.MapFS
	read          bool
}

func (u *updateAfterFirstRead) Open(name string) (fs.File, error) {
	fsys := u.before
	if u.read {
		fsys = u.after
	}
	if name != "." {
		u.read = true
	}
	return fsys.Open(name)
}

// secretFile is a file of an fstest.MapFS that only its owner can read.
func secretFile(content string) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte(content), Mode: 0o400}
}

// A Dir reads current before the versions. An update that lands after the
// first read then only adds versions, and the load holds the version that
// current named. In the other order, the load would read versions 1 and 2
// before the update and current after it, and find no file for version 3.
func TestDirReadsCurrentFirst(t *testing.T) {
	fsys := &updateAfterFirstRead{
		before: fstest.MapFS{"1": secretFile(secretV1), "2": secretFile(secretV2), "current": secretFile("2")},
		after:  fstest.MapFS{"1": secretFile(secretV1), "2": secretFile(secretV2), "3": secretFile(secretV1 + "c3"), "current": secretFile("3")},
	}
	secrets, current, err := secretsource.DirOn("/run/secrets/behemoth", fsys).Load(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, current)
	assert.Equal(t, []int{1, 2, 3}, slices.Sorted(maps.Keys(secrets)))
}

// kubeMount lays out a directory as the kubelet mounts a Secret: the files in
// a directory of their own, a ..data link to that directory, and a link per
// key through ..data. Each update writes a new directory and swaps ..data to
// it in one rename.
type kubeMount struct {
	t       *testing.T
	dir     string
	updates int
}

func (k *kubeMount) update(files map[string]string, mode fs.FileMode) {
	k.t.Helper()
	k.updates++
	data := fmt.Sprintf("..%d", k.updates)
	require.NoError(k.t, os.Mkdir(filepath.Join(k.dir, data), 0o755))
	for name, content := range files {
		writeFile(k.t, filepath.Join(k.dir, data), name, content, mode)
	}
	tmp := filepath.Join(k.dir, "..data_tmp")
	require.NoError(k.t, os.Symlink(data, tmp))
	require.NoError(k.t, os.Rename(tmp, filepath.Join(k.dir, "..data")))
	for name := range files {
		link := filepath.Join(k.dir, name)
		if _, err := os.Lstat(link); errors.Is(err, fs.ErrNotExist) {
			require.NoError(k.t, os.Symlink(filepath.Join("..data", name), link))
		}
	}
}

// A Dir reads a Kubernetes mount through its links, and checks the mode of
// the file a link leads to. The links themselves let everyone read them.
func TestDirReadsAKubernetesMount(t *testing.T) {
	skipOnWindows(t)
	open := &kubeMount{t: t, dir: t.TempDir()}
	open.update(map[string]string{"1": secretV1, "current": "1"}, 0o644)
	_, _, err := secretsource.Dir{Path: open.dir}.Load(t.Context())
	assertConfigError(t, err, []string{filepath.Join(open.dir, "1"), "has mode 0644"}, secretV1)

	closed := &kubeMount{t: t, dir: t.TempDir()}
	closed.update(map[string]string{"1": secretV1, "current": "1"}, 0o400)
	secrets, current, err := secretsource.Dir{Path: closed.dir}.Load(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, current)
	assert.Equal(t, map[int]string{1: secretV1}, secrets)
}

// The rotation test of ADR-0015's follow-up work: a key manager over a Dir
// mounted as Kubernetes mounts a Secret picks up a rotation without a
// restart. It signs with the new secret afterwards, and still
// verifies what the old one signed.
func TestDirRotatesWithoutARestart(t *testing.T) {
	skipOnWindows(t)
	mount := &kubeMount{t: t, dir: t.TempDir()}
	mount.update(map[string]string{"1": secretV1, "current": "1"}, 0o400)

	suite, err := crypto.New(t.Context(), crypto.Config{Secrets: secretsource.Dir{Path: mount.dir, Interval: time.Millisecond}}, nil)
	require.NoError(t, err)
	require.True(t, suite.Watchable())
	watch(t, suite.Watch)

	payload := []byte("an internal token")
	oldSignature, oldVersion, err := suite.JWTSign.Sign(payload)
	require.NoError(t, err)
	require.Equal(t, 1, oldVersion)

	// A rotation in two changes: stage version 2, then make it current.
	mount.update(map[string]string{"1": secretV1, "2": secretV2, "current": "1"}, 0o400)
	require.Eventually(t, func() bool { return len(suite.Keys.Versions()) == 2 }, 5*time.Second, time.Millisecond)
	assert.Equal(t, 1, suite.Keys.CurrentVersion(), "a staged version is not current yet")

	mount.update(map[string]string{"1": secretV1, "2": secretV2, "current": "2"}, 0o400)
	require.Eventually(t, func() bool { return suite.Keys.CurrentVersion() == 2 }, 5*time.Second, time.Millisecond)

	newSignature, newVersion, err := suite.JWTSign.Sign(payload)
	require.NoError(t, err)
	assert.Equal(t, 2, newVersion, "signs with the new secret")
	assert.NotEqual(t, oldSignature, newSignature)

	ok, err := suite.JWTSign.Verify(payload, oldSignature, oldVersion)
	require.NoError(t, err)
	assert.True(t, ok, "still verifies what the old secret signed")
	ok, err = suite.JWTSign.Verify(payload, newSignature, newVersion)
	require.NoError(t, err)
	assert.True(t, ok)
}

// watch runs fn in a goroutine until the test ends, and checks that it
// returns nil then.
func watch(t *testing.T, fn func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- fn(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("the watch did not return after its context ended")
		}
	})
}

// updates records the calls of a watch's callback.
type updates struct {
	mu  sync.Mutex
	got []int // the current version of each call
}

func (u *updates) record(_ map[int]string, current int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.got = append(u.got, current)
}

func (u *updates) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.got)
}

// Each load of a Dir's Watch that fails is logged at Warn through its
// Telemetry, with the error that names the file. The first load that works
// is reported.
func TestDirWatchLogsAFailedLoad(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "1", secretV1, 0o400)
	tel, rec := telemetrytest.New()
	src := secretsource.Dir{Path: dir, Interval: time.Millisecond, Telemetry: tel}
	var got updates
	watch(t, func(ctx context.Context) error { return src.Watch(ctx, got.record) })

	require.Eventually(t, func() bool { return len(rec.Logger.At(slog.LevelWarn)) > 0 }, 5*time.Second, time.Millisecond)
	line := rec.Logger.At(slog.LevelWarn)[0]
	assert.Contains(t, line.Fields[telemetry.FieldError], filepath.Join(dir, "current"))
	assert.Zero(t, got.count(), "a failed load reaches nobody")

	writeFile(t, dir, "current", "1", 0o400)
	require.Eventually(t, func() bool { return got.count() > 0 }, 5*time.Second, time.Millisecond)
}

// A Dir whose Interval is zero watches every DefaultInterval. Its Watch
// doesn't return an error at once, as a watcher given a zero interval
// would, and loads nothing before the first interval has passed.
func TestDirWatchUsesTheDefaultInterval(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "1", secretV1, 0o400)
	writeFile(t, dir, "current", "1", 0o400)
	var got updates
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- secretsource.Dir{Path: dir}.Watch(ctx, got.record) }()

	select {
	case err := <-done:
		t.Fatalf("Watch returned at once: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	require.NoError(t, <-done)
	assert.Zero(t, got.count())
}

// WithTelemetry gives a Dir without a Telemetry one, as a Dir from Decode
// needs, and leaves a Dir that has one as it is.
func TestDirWithTelemetry(t *testing.T) {
	own, _ := telemetrytest.New()
	given, _ := telemetrytest.New()
	decoded, err := secretsource.Decode(map[string]any{"dir": "/run/secrets/orders"})
	require.NoError(t, err)

	with := crypto.SourceWithTelemetry(decoded, given)
	assert.Same(t, given, with.(secretsource.Dir).Telemetry)
	assert.Equal(t, "/run/secrets/orders", with.(secretsource.Dir).Path)
	with = crypto.SourceWithTelemetry(secretsource.Dir{Telemetry: own}, given)
	assert.Same(t, own, with.(secretsource.Dir).Telemetry)
}
