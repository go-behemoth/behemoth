package lab

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

// KnownIssue runs a part of a scenario, as Part does, that fails because of an
// open entry in docs/ongoing.md, such as M45. Its failure becomes a skip that
// names the entry. Whoever fixes the entry changes the call to Part.
func (l *Lab) KnownIssue(entry, name string, part func(l *Lab)) {
	l.Helper()
	l.Part(name, func(l *Lab) {
		known := &knownIssue{TB: l.TB, entry: entry}
		part(&Lab{TB: known, t: l.t, running: l.running, only: l.only})
		if known.Failed() {
			known.skip()
		}
		known.Logf("%s did not occur in this run", entry)
	})
}

// KnownSessions leaves the ended sessions of u out of the checks at the end,
// because an open entry in docs/ongoing.md lets them work. Test them in a
// KnownIssue before it, so that someone notices when the entry is fixed.
func (l *Lab) KnownSessions(entry string, u *User) {
	l.record.mu.Lock()
	defer l.record.mu.Unlock()
	for _, s := range l.record.sessions {
		if s.user == u && s.ended != "" {
			s.known = entry
		}
	}
}

// knownIssue is a testing.TB that collects failures, and skips the test where it
// would fail.
type knownIssue struct {
	testing.TB
	entry string

	mu    sync.Mutex
	found []string
}

func (k *knownIssue) fail(text string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.found = append(k.found, strings.TrimSpace(text))
}

func (k *knownIssue) skip() {
	k.Helper()
	k.mu.Lock()
	found := strings.Join(k.found, "\n")
	k.mu.Unlock()
	k.Skipf("%s is open: %s", k.entry, found)
}

func (k *knownIssue) Failed() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.found) > 0
}

func (k *knownIssue) Fail()                             { k.fail("it failed") }
func (k *knownIssue) Error(args ...any)                 { k.fail(fmt.Sprintln(args...)) }
func (k *knownIssue) Errorf(format string, args ...any) { k.fail(fmt.Sprintf(format, args...)) }

func (k *knownIssue) FailNow() {
	k.Helper()
	k.skip()
}

func (k *knownIssue) Fatal(args ...any) {
	k.Helper()
	k.Error(args...)
	k.skip()
}

func (k *knownIssue) Fatalf(format string, args ...any) {
	k.Helper()
	k.Errorf(format, args...)
	k.skip()
}
