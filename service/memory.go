package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/telemetry"
)

// The messages of the log lines about the container's memory limit.
const (
	logMemoryFitted    = "sized to the memory limit"
	logNoMemoryLimit   = "no memory limit found"
	logHashOverHalfMem = "a password hash needs more than half of the memory limit"
)

// cgroupRoot is where a process sees the cgroup v2 hierarchy, relative to the
// root of the file system.
const cgroupRoot = "sys/fs/cgroup"

// memoryFit is what serve does about the memory limit of its container. See
// fitMemory.
type memoryFit struct {
	// limit is the container's memory limit in bytes, 0 when none was found.
	limit int64
	// noLimit says why no limit was found.
	noLimit error
	// hashMemory is what one password hash holds, in bytes.
	hashMemory int64
	// maxConcurrent is password_limit.max_concurrent, or 0 when the file
	// sets it.
	maxConcurrent int
	// goLimit is the Go runtime's memory limit, in bytes, or 0 when the
	// variable GOMEMLIMIT sets it or there is no container limit.
	goLimit int64
}

// fitMemory sizes the service to the memory limit of its container, which it
// reads under root, the file system at "/" (memoryLimit). procs is
// GOMAXPROCS, and goLimit is the Go runtime's memory limit as the process
// started with it, math.MaxInt64 when it has none.
//
// When the file leaves password_limit.max_concurrent out, the password hashes
// that run at once hold at most half of the limit: max_concurrent is the
// limit divided by twice the memory of one hash, at least 1 and at most
// procs. The other half is for the rest of the process, and for the memory of
// finished hashes that the garbage collector hasn't freed yet. Without a
// container limit, max_concurrent comes from goLimit the same way, as the
// library's default does, and is procs when there is none. The container's
// limit counts first because the process is killed there, while Go's limit
// only makes the collector run sooner.
//
// When environ doesn't set GOMEMLIMIT, the Go runtime's limit is 90% of the
// container's. At the default GOGC, the collector lets the heap grow to twice
// what is live before it runs, and the hashes alone could then fill the
// container's limit. The runtime's limit makes it run sooner as the heap
// nears that limit. With GOMEMLIMIT=off, the runtime has no limit, and
// fitMemory sets none.
func fitMemory(root fs.FS, environ []string, cfg *Config, procs int, goLimit int64) memoryFit {
	fit := memoryFit{hashMemory: int64(crypto.DefaultParams.Memory) * 1024}
	if cfg.Password != nil && cfg.Password.Memory != 0 {
		fit.hashMemory = int64(cfg.Password.Memory) * 1024
	}
	fit.limit, fit.noLimit = memoryLimit(root)
	if cfg.PasswordLimit.MaxConcurrent == 0 {
		switch {
		case fit.noLimit == nil:
			fit.maxConcurrent = fit.hashesWithin(fit.limit, procs)
		case goLimit != math.MaxInt64:
			fit.maxConcurrent = fit.hashesWithin(goLimit, procs)
		default:
			fit.maxConcurrent = procs
		}
	}
	if fit.noLimit == nil && !setsVariable(environ, "GOMEMLIMIT") {
		fit.goLimit = fit.limit - fit.limit/10
	}
	return fit
}

// hashesWithin returns how many hashes fit in half of limit, at least 1 and
// at most procs.
func (fit memoryFit) hashesWithin(limit int64, procs int) int {
	return int(min(int64(procs), max(1, limit/2/fit.hashMemory)))
}

// apply sets the values of fit: max_concurrent in cfg, and the Go runtime's
// memory limit, which holds for the whole process.
func (fit memoryFit) apply(cfg *Config) {
	if fit.maxConcurrent != 0 {
		cfg.PasswordLimit.MaxConcurrent = fit.maxConcurrent
	}
	if fit.goLimit != 0 {
		debug.SetMemoryLimit(fit.goLimit)
	}
}

// log writes the line that names the limit and the values that serve set. A
// value that the file or GOMEMLIMIT sets is left out. A second line, at Warn,
// says when one hash holds more than half of the limit: the process then
// risks being killed at its first sign-ins, whatever max_concurrent is.
func (fit memoryFit) log(ctx context.Context, logger telemetry.Logger) {
	fields := behemoth.M{}
	if fit.maxConcurrent != 0 {
		fields["password_max_concurrent"] = fit.maxConcurrent
	}
	if fit.noLimit != nil {
		fields["reason"] = fit.noLimit.Error()
		logger.Info(ctx, logNoMemoryLimit, fields)
		return
	}
	fields["memory_limit"] = fit.limit
	if fit.goLimit != 0 {
		fields["go_memory_limit"] = fit.goLimit
	}
	logger.Info(ctx, logMemoryFitted, fields)
	if fit.hashMemory > fit.limit/2 {
		logger.Warn(ctx, logHashOverHalfMem, behemoth.M{
			"memory_limit":        fit.limit,
			"password_memory_kib": fit.hashMemory / 1024,
		})
	}
}

// memoryLimit returns the memory limit, in bytes, of the cgroup v2 that the
// process is in, reading the files under root, the file system at "/". It is
// the smallest memory.max of the process's cgroup and of the cgroups above it
// that root shows. A container usually has a cgroup namespace of its own,
// where its cgroup is /sys/fs/cgroup itself.
//
// It returns an error that says why when there is no limit: a process
// outside cgroup v2, such as one under cgroup v1 only, a cgroup v2 that isn't
// mounted at /sys/fs/cgroup, and a memory.max of "max" at every level.
func memoryLimit(root fs.FS) (int64, error) {
	data, err := fs.ReadFile(root, "proc/self/cgroup")
	if errors.Is(err, fs.ErrNotExist) {
		return 0, errors.New("there is no /proc/self/cgroup")
	}
	if err != nil {
		return 0, fmt.Errorf("/proc/self/cgroup can't be read: %w", err)
	}
	// The line of cgroup v2 is "0::" and the cgroup's path. Under cgroup v1
	// alone, each controller has a line with another number.
	group, found := "", false
	for line := range strings.Lines(string(data)) {
		if rest, ok := strings.CutPrefix(strings.TrimRight(line, "\n"), "0::"); ok {
			group, found = rest, true
			break
		}
	}
	if !found {
		return 0, errors.New("the process isn't in a cgroup v2: /proc/self/cgroup has no line 0::")
	}
	dir := path.Join(cgroupRoot, group)
	if dir != cgroupRoot && !strings.HasPrefix(dir, cgroupRoot+"/") {
		// A path that starts with /.. names a cgroup outside the namespace.
		return 0, fmt.Errorf("the process's cgroup %s is outside /sys/fs/cgroup", group)
	}

	var limit int64
	read := false
	for {
		file := dir + "/memory.max"
		data, err := fs.ReadFile(root, file)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			// The root of the hierarchy has no memory.max.
		case err != nil:
			return 0, fmt.Errorf("/%s can't be read: %w", file, err)
		default:
			read = true
			text := strings.TrimSpace(string(data))
			if text != "max" {
				n, err := strconv.ParseInt(text, 10, 64)
				if err != nil || n <= 0 {
					return 0, fmt.Errorf("/%s holds %q, which isn't a size in bytes", file, text)
				}
				if limit == 0 || n < limit {
					limit = n
				}
			}
		}
		if !strings.HasPrefix(dir, cgroupRoot+"/") {
			break // dir is cgroupRoot
		}
		dir = path.Dir(dir)
	}
	if !read {
		return 0, fmt.Errorf("/sys/fs/cgroup has no memory.max for the cgroup %s: cgroup v2 isn't mounted there", group)
	}
	if limit == 0 {
		return 0, errors.New("memory.max is max: the cgroup has no memory limit")
	}
	return limit, nil
}

// setsVariable reports whether environ, in the form of os.Environ, gives the
// variable name a value. An empty value counts as unset.
func setsVariable(environ []string, name string) bool {
	return variable(environ, name) != ""
}

// variable returns the value of the variable name in environ, in the form of
// os.Environ, or "" when environ doesn't set it. The first entry of a name
// counts, as for the Go runtime.
func variable(environ []string, name string) string {
	for _, entry := range environ {
		if value, ok := strings.CutPrefix(entry, name+"="); ok {
			return value
		}
	}
	return ""
}
