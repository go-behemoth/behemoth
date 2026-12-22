package service

import (
	"errors"
	"io/fs"
	"math"
	"runtime"
	"runtime/debug"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/crypto"
)

const (
	mib = 1 << 20
	gib = 1 << 30
	// none is the Go runtime's memory limit when it has none.
	none = math.MaxInt64
)

// cgroupAt returns a file system at "/" where the process is in the cgroup
// group, and each of limits is the memory.max of a cgroup, by its path under
// /sys/fs/cgroup.
func cgroupAt(group string, limits map[string]string) fstest.MapFS {
	root := fstest.MapFS{"proc/self/cgroup": {Data: []byte("0::" + group + "\n")}}
	for dir, limit := range limits {
		root[cgroupRoot+dir+"/memory.max"] = &fstest.MapFile{Data: []byte(limit + "\n")}
	}
	return root
}

// inContainer is a container with a cgroup namespace of its own and a limit.
func inContainer(limit string) fstest.MapFS {
	return cgroupAt("/", map[string]string{"": limit})
}

func TestMemoryLimit(t *testing.T) {
	cases := []struct {
		name  string
		root  fstest.MapFS
		limit int64
	}{
		{"a container with a namespace of its own", inContainer("1073741824"), gib},
		{"the limit of a parent", cgroupAt("/kubepods.slice/pod1/app", map[string]string{
			"/kubepods.slice/pod1/app": "max",
			"/kubepods.slice/pod1":     "536870912",
			"/kubepods.slice":          "8589934592",
		}), 512 * mib},
		{"a child under its parent's", cgroupAt("/system.slice/behemoth.service", map[string]string{
			"/system.slice/behemoth.service": "268435456",
			"/system.slice":                  "1073741824",
		}), 256 * mib},
		{"a parent's limit under its child's", cgroupAt("/system.slice/behemoth.service", map[string]string{
			"/system.slice/behemoth.service": "1073741824",
			"/system.slice":                  "536870912",
		}), 512 * mib},
		{"the root of the hierarchy, which has no memory.max", cgroupAt("/user.slice", map[string]string{
			"/user.slice": "2147483648",
		}), 2 * gib},
		{"the line of cgroup v2 among those of cgroup v1", fstest.MapFS{
			"proc/self/cgroup":             {Data: []byte("12:memory:/docker/abc\n0::/\n1:name=systemd:/docker/abc\n")},
			"sys/fs/cgroup/memory.max":     {Data: []byte("4294967296\n")},
			"sys/fs/cgroup/memory.high":    {Data: []byte("max\n")},
			"sys/fs/cgroup/memory.current": {Data: []byte("1024\n")},
		}, 4 * gib},
		{"a last line without a newline", fstest.MapFS{
			"proc/self/cgroup":         {Data: []byte("0::/")},
			"sys/fs/cgroup/memory.max": {Data: []byte("1073741824")},
		}, gib},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			limit, err := memoryLimit(tc.root)
			require.NoError(t, err)
			assert.Equal(t, tc.limit, limit)
		})
	}
}

func TestMemoryLimitFindsNone(t *testing.T) {
	denied := fstest.MapFS{"proc/self/cgroup": {Data: []byte("0::/\n")}}
	cases := []struct {
		name   string
		root   fs.FS
		reason string
	}{
		{"no /proc", fstest.MapFS{}, "there is no /proc/self/cgroup"},
		{"cgroup v1 alone", fstest.MapFS{
			"proc/self/cgroup": {Data: []byte("12:memory:/docker/abc\n1:name=systemd:/docker/abc\n")},
		}, "the process isn't in a cgroup v2: /proc/self/cgroup has no line 0::"},
		{"max at every level", cgroupAt("/kubepods.slice/app", map[string]string{
			"/kubepods.slice/app": "max",
			"/kubepods.slice":     "max",
		}), "memory.max is max: the cgroup has no memory limit"},
		{"cgroup v2 mounted elsewhere", cgroupAt("/user.slice/session-2.scope", nil),
			"/sys/fs/cgroup has no memory.max for the cgroup /user.slice/session-2.scope: cgroup v2 isn't mounted there"},
		{"a cgroup outside the namespace", cgroupAt("/../other", map[string]string{"": "1073741824"}),
			"the process's cgroup /../other is outside /sys/fs/cgroup"},
		{"a limit that isn't a number", inContainer("1G"),
			`/sys/fs/cgroup/memory.max holds "1G", which isn't a size in bytes`},
		{"a limit of 0", inContainer("0"),
			`/sys/fs/cgroup/memory.max holds "0", which isn't a size in bytes`},
		{"a parent's limit that isn't a number", cgroupAt("/a", map[string]string{"/a": "1073741824", "": "-1"}),
			`/sys/fs/cgroup/memory.max holds "-1", which isn't a size in bytes`},
		{"/proc/self/cgroup that can't be read", failingFS{denied, "proc/self/cgroup"},
			"/proc/self/cgroup can't be read: permission denied"},
		{"memory.max that can't be read", failingFS{denied, "sys/fs/cgroup/memory.max"},
			"/sys/fs/cgroup/memory.max can't be read: permission denied"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			limit, err := memoryLimit(tc.root)
			assert.Zero(t, limit)
			require.Error(t, err)
			assert.Equal(t, tc.reason, err.Error())
		})
	}
}

// failingFS is fsys, where the file at path fails to open with
// fs.ErrPermission.
type failingFS struct {
	fsys fs.FS
	path string
}

func (f failingFS) Open(name string) (fs.File, error) {
	if name == f.path {
		return nil, fs.ErrPermission
	}
	return f.fsys.Open(name)
}

func TestFitMemory(t *testing.T) {
	cases := []struct {
		name          string
		root          fs.FS
		environ       []string
		cfg           Config
		procs         int
		runtimeLimit  int64
		maxConcurrent int
		goLimit       int64
	}{
		{"half of the limit for the hashes", inContainer("1073741824"), nil, Config{}, 16, none, 8, gib - gib/10},
		{"no more hashes than CPUs", inContainer("1073741824"), nil, Config{}, 2, none, 2, gib - gib/10},
		{"one hash in a small container", inContainer("100000000"), nil, Config{}, 16, none, 1, 90000000},
		{"the memory of the file's hashes", inContainer("1073741824"), nil,
			Config{Password: &crypto.Params{Memory: 19 * 1024}}, 64, none, 26, gib - gib/10},
		{"params without memory", inContainer("1073741824"), nil,
			Config{Password: &crypto.Params{Iterations: 4}}, 64, none, 8, gib - gib/10},
		{"max_concurrent of the file", inContainer("1073741824"), nil,
			Config{PasswordLimit: crypto.PasswordLimit{MaxConcurrent: 3}}, 16, none, 0, gib - gib/10},
		{"GOMEMLIMIT", inContainer("1073741824"), []string{"GOMEMLIMIT=700MiB"}, Config{}, 16, 700 * mib, 8, 0},
		{"GOMEMLIMIT=off", inContainer("1073741824"), []string{"PATH=/bin", "GOMEMLIMIT=off"}, Config{}, 16, none, 8, 0},
		{"GOMEMLIMIT without a value", inContainer("1073741824"), []string{"GOMEMLIMIT="}, Config{}, 16, none, 8, gib - gib/10},
		{"the first GOMEMLIMIT counts", inContainer("1073741824"), []string{"GOMEMLIMIT=", "GOMEMLIMIT=700MiB"}, Config{}, 16, none, 8, gib - gib/10},
		{"a variable that starts with GOMEMLIMIT", inContainer("1073741824"), []string{"GOMEMLIMITS=1"}, Config{}, 16, none, 8, gib - gib/10},
		{"no limit", inContainer("max"), nil, Config{}, 16, none, 16, 0},
		{"no limit, and max_concurrent of the file", fstest.MapFS{}, nil,
			Config{PasswordLimit: crypto.PasswordLimit{MaxConcurrent: 3}}, 16, none, 0, 0},
		{"no container limit, and Go's limit", inContainer("max"), []string{"GOMEMLIMIT=512MiB"}, Config{}, 16, 512 * mib, 4, 0},
		{"no container limit, and a small Go limit", fstest.MapFS{}, []string{"GOMEMLIMIT=100MiB"}, Config{}, 16, 100 * mib, 1, 0},
		{"no container limit, and Go's limit over the CPUs", inContainer("max"), []string{"GOMEMLIMIT=64GiB"}, Config{}, 16, 64 * gib, 16, 0},
		{"no container limit, Go's limit, and max_concurrent of the file", inContainer("max"), []string{"GOMEMLIMIT=512MiB"},
			Config{PasswordLimit: crypto.PasswordLimit{MaxConcurrent: 3}}, 16, 512 * mib, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fit := fitMemory(tc.root, tc.environ, &tc.cfg, tc.procs, tc.runtimeLimit)
			assert.Equal(t, tc.maxConcurrent, fit.maxConcurrent, "max_concurrent")
			assert.Equal(t, tc.goLimit, fit.goLimit, "the Go runtime's limit")
		})
	}
}

func TestMemoryFitApply(t *testing.T) {
	previous := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(previous) })

	cfg := Config{PasswordLimit: crypto.PasswordLimit{MaxConcurrent: 3}}
	memoryFit{}.apply(&cfg)
	assert.Equal(t, 3, cfg.PasswordLimit.MaxConcurrent, "a fit without values keeps the file's")
	assert.Equal(t, previous, debug.SetMemoryLimit(-1), "a fit without a Go limit leaves the runtime's")

	memoryFit{maxConcurrent: 5, goLimit: 900 * gib}.apply(&cfg)
	assert.Equal(t, 5, cfg.PasswordLimit.MaxConcurrent)
	assert.Equal(t, int64(900*gib), debug.SetMemoryLimit(-1))
}

func TestMemoryFitLog(t *testing.T) {
	cases := []struct {
		name  string
		fit   memoryFit
		lines []map[string]any
	}{
		{"a limit", memoryFit{limit: gib, hashMemory: 64 * mib, maxConcurrent: 8, goLimit: gib - gib/10}, []map[string]any{{
			"level": "INFO", "msg": logMemoryFitted,
			"memory_limit": float64(gib), "password_max_concurrent": 8.0, "go_memory_limit": float64(gib - gib/10),
		}}},
		{"values of the file and of GOMEMLIMIT", memoryFit{limit: gib, hashMemory: 64 * mib}, []map[string]any{{
			"level": "INFO", "msg": logMemoryFitted, "memory_limit": float64(gib),
		}}},
		{"no limit", memoryFit{noLimit: errors.New("memory.max is max: the cgroup has no memory limit"), hashMemory: 64 * mib, maxConcurrent: 16}, []map[string]any{{
			"level": "INFO", "msg": logNoMemoryLimit,
			"reason": "memory.max is max: the cgroup has no memory limit", "password_max_concurrent": 16.0,
		}}},
		{"half of the limit for one hash", memoryFit{limit: 128 * mib, hashMemory: 64 * mib, maxConcurrent: 1, goLimit: 120795955}, []map[string]any{{
			"level": "INFO", "msg": logMemoryFitted,
			"memory_limit": float64(128 * mib), "password_max_concurrent": 1.0, "go_memory_limit": 120795955.0,
		}}},
		{"more than half of the limit for one hash", memoryFit{limit: 128*mib - 1, hashMemory: 64 * mib, maxConcurrent: 1, goLimit: 120795955}, []map[string]any{{
			"level": "INFO", "msg": logMemoryFitted,
			"memory_limit": float64(128*mib - 1), "password_max_concurrent": 1.0, "go_memory_limit": 120795955.0,
		}, {
			"level": "WARN", "msg": logHashOverHalfMem,
			"memory_limit": float64(128*mib - 1), "password_memory_kib": 65536.0,
		}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := &logBuffer{}
			tc.fit.log(t.Context(), debugLog(out))
			lines := out.lines(t)
			for _, line := range lines {
				delete(line, "time")
			}
			assert.Equal(t, tc.lines, lines)
		})
	}
}

// serve sizes the password hashes and the Go runtime to the limit, before it
// serves.
func TestServeSizesToTheMemoryLimit(t *testing.T) {
	previous := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(previous) })

	db := &testDatabase{events: &events{}}
	cmd := serveInBackgroundOn(t, startFile(secretFiles(t), "https://m.example.com", map[string]string{
		"server": "{address: '127.0.0.1:0'}",
	}), db, inContainer("8589934592"))
	cmd.address(t)

	lines := cmd.stdout.withMessage(t, logMemoryFitted)
	require.Len(t, lines, 1)
	assert.Equal(t, float64(8*gib), lines[0]["memory_limit"])
	assert.Equal(t, float64(min(runtime.GOMAXPROCS(0), 64)), lines[0]["password_max_concurrent"])
	assert.Equal(t, float64(8*gib-8*gib/10), lines[0]["go_memory_limit"])
	assert.Equal(t, int64(8*gib-8*gib/10), debug.SetMemoryLimit(-1))

	cmd.signal()
	assert.Equal(t, exitOK, cmd.wait(t))
}

// A Go limit that GOMEMLIMIT sets stays.
func TestServeKeepsGOMEMLIMIT(t *testing.T) {
	previous := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(previous) })

	db := &testDatabase{events: &events{}}
	cmd := serveInBackgroundOn(t, startFile(secretFiles(t), "https://m.example.com", map[string]string{
		"server": "{address: '127.0.0.1:0'}",
	}), db, inContainer("8589934592"), "GOMEMLIMIT=7GiB")
	cmd.address(t)

	lines := cmd.stdout.withMessage(t, logMemoryFitted)
	require.Len(t, lines, 1)
	assert.Equal(t, float64(8*gib), lines[0]["memory_limit"])
	assert.NotContains(t, lines[0], "go_memory_limit")
	assert.Equal(t, previous, debug.SetMemoryLimit(-1))

	cmd.signal()
	assert.Equal(t, exitOK, cmd.wait(t))
}

// Without a limit, the line says why, and gives the bound that serve set.
func TestServeWithoutAMemoryLimit(t *testing.T) {
	db := &testDatabase{events: &events{}}
	cmd := serveInBackground(t, startFile(secretFiles(t), "https://m.example.com", map[string]string{
		"server": "{address: '127.0.0.1:0'}",
	}), db)
	cmd.address(t)

	lines := cmd.stdout.withMessage(t, logNoMemoryLimit)
	require.Len(t, lines, 1)
	assert.Equal(t, "there is no /proc/self/cgroup", lines[0]["reason"])
	want := runtime.GOMAXPROCS(0)
	if goLimit := debug.SetMemoryLimit(-1); goLimit != none {
		want = int(min(int64(want), max(1, goLimit/2/(64*mib)))) // the tests run with GOMEMLIMIT
	}
	assert.Equal(t, float64(want), lines[0]["password_max_concurrent"])

	cmd.signal()
	assert.Equal(t, exitOK, cmd.wait(t))
}
