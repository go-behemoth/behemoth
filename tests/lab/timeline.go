package lab

import (
	"errors"
	"flag"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"
)

// timeline is what happened in a run, for whoever looks for the cause of a
// failure: the faults, the replicas' starts and ends, every request with its
// answer, and each failure. The zero value is ready to use, and starts with the
// first note.
type timeline struct {
	mu    sync.Mutex
	start time.Time
	lines []string
}

// note adds a line, with the time since the first one.
func (t *timeline) note(format string, args ...any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if t.start.IsZero() {
		t.start = now
		t.lines = append(t.lines, "the first line is from "+now.UTC().Format(time.RFC3339Nano))
	}
	text := strings.ReplaceAll(strings.TrimSpace(fmt.Sprintf(format, args...)), "\n", "\n            ")
	t.lines = append(t.lines, fmt.Sprintf("%10.3fs %s", now.Sub(t.start).Seconds(), text))
}

func (t *timeline) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.Join(t.lines, "\n") + "\n"
}

// Error, Errorf, Fatal, and Fatalf fail the test as those of testing.TB do. They
// also put the failure into the timeline, next to the requests around it. Once the
// scenario is over, they fail nothing.

func (l *Lab) Error(args ...any) {
	l.Helper()
	if l.over() {
		return
	}
	l.failure(fmt.Sprintln(args...))
	l.TB.Error(args...)
}

func (l *Lab) Errorf(format string, args ...any) {
	l.Helper()
	if l.over() {
		return
	}
	l.failure(fmt.Sprintf(format, args...))
	l.TB.Errorf(format, args...)
}

func (l *Lab) Fatal(args ...any) {
	l.Helper()
	if l.over() {
		runtime.Goexit()
	}
	l.failure(fmt.Sprintln(args...))
	l.TB.Fatal(args...)
}

func (l *Lab) Fatalf(format string, args ...any) {
	l.Helper()
	if l.over() {
		runtime.Goexit()
	}
	l.failure(fmt.Sprintf(format, args...))
	l.TB.Fatalf(format, args...)
}

func (l *Lab) failure(text string) {
	l.timeline.note("FAILURE in %s: %s", l.Name(), text)
}

// explain says how to repeat a run that failed. With go test -artifacts, it also
// writes the timeline and the logs of the replicas to the artifact folder of the
// run. Call it once the replicas have ended.
func (l *Lab) explain(components combination, seed uint64) {
	l.Helper()
	if !l.Failed() {
		return
	}
	command := commandOf(l.Name(), l.target, components, seed)
	l.Logf("to run it again: %s", command)
	if l.target != nil && l.limited.Load() {
		l.Log(limitedAdvice)
	}
	if kept := flag.Lookup("test.artifacts"); kept == nil || kept.Value.String() != "true" {
		return
	}
	folder := l.t.ArtifactDir()
	if err := l.saveArtifacts(folder, command); err != nil {
		l.Logf("the artifact folder: %v", err)
		return
	}
	l.Logf("the timeline and the logs of the replicas are in %s", folder)
}

// logs returns the log of each replica and of each migration, with its name.
func (l *Lab) logs() iter.Seq2[string, *logLines] {
	return func(yield func(string, *logLines) bool) {
		for _, replica := range l.replicas {
			if !yield(replica.name, replica.lines) {
				return
			}
		}
		for _, m := range l.migrations {
			if !yield(m.name, m.lines) {
				return
			}
		}
	}
}

// saveArtifacts writes the timeline and the logs of the replicas to folder.
// command starts the timeline.
func (l *Lab) saveArtifacts(folder, command string) error {
	files := map[string]string{"timeline.txt": command + "\n\n" + l.timeline.String()}
	for name, lines := range l.logs() {
		files[strings.ReplaceAll(name, " ", "-")+".log"] = strings.Join(lines.copy(), "\n") + "\n"
	}
	if l.gateway != nil {
		files[l.gateway.name+".log"] = strings.Join(l.gateway.log(), "\n") + "\n"
	}
	var failed []error
	for name, content := range files {
		failed = append(failed, os.WriteFile(filepath.Join(folder, name), []byte(content), 0o644))
	}
	return errors.Join(failed...)
}

// commandOf returns the command that runs the test called name again, on the
// same components, or on the deployment d when it isn't nil. It runs in the folder
// of the tests module.
func commandOf(name string, d *deployment, c combination, seed uint64) string {
	test, _, _ := strings.Cut(name, "/")
	command := "go test"
	if raceDetector() {
		command += " -race"
	}
	if d != nil {
		return command + fmt.Sprintf(" %s -run '^%s$' -count 1 -artifacts -target %s%s -target-base-url %s -target-is-a-test-system -seed %d",
			packagePath(), test, d.at, d.basePath, d.public, seed)
	}
	command += fmt.Sprintf(" %s -run '^%s$' -count 1 -artifacts -db %s -router %s -kv %s -replicas %d -in %s -gateway %s -seed %d",
		packagePath(), test, c.database.Name, c.router.name, c.kv, c.replicas, c.in, c.gateway, seed)
	if c.rotates {
		command += " -secrets " + c.secrets
	}
	return command
}

// raceDetector reports whether this binary has the race detector.
func raceDetector() bool {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, setting := range info.Settings {
		if setting.Key == "-race" {
			return setting.Value == "true"
		}
	}
	return false
}

// packagePath returns the path of the package under test in its module, as go
// test takes it. A test runs in the folder of its package.
func packagePath() string {
	folder, err := os.Getwd()
	if err != nil {
		return "."
	}
	for root := folder; root != filepath.Dir(root); root = filepath.Dir(root) {
		if _, err := os.Stat(filepath.Join(root, "go.mod")); err == nil {
			if path, err := filepath.Rel(root, folder); err == nil {
				return "./" + filepath.ToSlash(path)
			}
		}
	}
	return "."
}
