package crypto_test

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pollInterval is short, so that a test sees many polls quickly. The tests
// wait for polls to happen, and never for a fixed number of them.
const pollInterval = time.Millisecond

// pollSource is a SecretSource whose test changes what it loads, or makes
// it fail. It counts its loads.
type pollSource struct {
	mu      sync.Mutex
	secrets map[int]string
	current int
	err     error
	loads   int
}

func newPollSource(secrets map[int]string, current int) *pollSource {
	return &pollSource{secrets: secrets, current: current}
}

func (s *pollSource) Load(context.Context) (map[int]string, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loads++
	if s.err != nil {
		return nil, 0, s.err
	}
	return maps.Clone(s.secrets), s.current, nil
}

func (s *pollSource) set(secrets map[int]string, current int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.secrets, s.current, s.err = secrets, current, err
}

func (s *pollSource) loadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loads
}

// waitForLoads waits until src has been loaded n more times.
func (s *pollSource) waitForLoads(t *testing.T, n int) {
	t.Helper()
	target := s.loadCount() + n
	require.Eventually(t, func() bool { return s.loadCount() >= target }, 5*time.Second, pollInterval)
}

// update is one call of a watcher's callback.
type update struct {
	secrets map[int]string
	current int
}

// updates records the calls of a watcher's callback.
type updates struct {
	mu  sync.Mutex
	got []update
}

func (u *updates) record(secrets map[int]string, current int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.got = append(u.got, update{secrets, current})
}

func (u *updates) all() []update {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]update(nil), u.got...)
}

// pollingWatch returns the Watch of a polling watcher that loads src every
// interval, logs through tel, and reports to onUpdate, ready for startWatch.
func pollingWatch(src crypto.SecretSource, interval time.Duration, tel *telemetry.Telemetry, onUpdate func(map[int]string, int)) func(context.Context) error {
	w := crypto.NewPollingWatcher(src, interval, tel)
	return func(ctx context.Context) error { return w.Watch(ctx, onUpdate) }
}

// The watcher loads its source every interval and reports each load, so a
// change reaches the callback within an interval.
func TestPollingWatcherReportsEachLoad(t *testing.T) {
	src := newPollSource(map[int]string{1: secretV1}, 1)
	var got updates
	watchUntilEnd(t, pollingWatch(src, pollInterval, nil, got.record))

	require.Eventually(t, func() bool { return len(got.all()) >= 3 }, 5*time.Second, pollInterval)
	for _, u := range got.all() {
		assert.Equal(t, update{map[int]string{1: secretV1}, 1}, u)
	}

	src.set(map[int]string{1: secretV1, 2: secretV2}, 2, nil)
	require.Eventually(t, func() bool {
		all := got.all()
		return all[len(all)-1].current == 2
	}, 5*time.Second, pollInterval)
	all := got.all()
	assert.Equal(t, map[int]string{1: secretV1, 2: secretV2}, all[len(all)-1].secrets)
}

// A load that fails is not reported, and polling goes on: the next load
// that works is.
func TestPollingWatcherSkipsAFailedLoad(t *testing.T) {
	src := newPollSource(nil, 0)
	src.set(nil, 0, errors.New("vault sealed"))
	var got updates
	watchUntilEnd(t, pollingWatch(src, pollInterval, nil, got.record))

	src.waitForLoads(t, 3)
	assert.Empty(t, got.all(), "a failed load reaches nobody")

	src.set(map[int]string{1: secretV1}, 1, nil)
	require.Eventually(t, func() bool { return len(got.all()) > 0 }, 5*time.Second, pollInterval)
	assert.Equal(t, update{map[int]string{1: secretV1}, 1}, got.all()[0])
}

// Each load that fails is logged at Warn, with its error and the interval,
// so a source that stays unreachable leaves a line at every poll. A load that
// works logs nothing.
func TestPollingWatcherLogsEachFailedLoad(t *testing.T) {
	src := newPollSource(nil, 0)
	src.set(nil, 0, errors.New("vault sealed"))
	tel, rec := telemetrytest.New()
	var got updates
	watchUntilEnd(t, pollingWatch(src, pollInterval, tel, got.record))

	require.Eventually(t, func() bool { return len(rec.Logger.At(slog.LevelWarn)) >= 3 }, 5*time.Second, pollInterval)
	for _, line := range rec.Logger.At(slog.LevelWarn) {
		assert.Equal(t, "secret source load failed; trying again at the next poll", line.Message)
		assert.Equal(t, "vault sealed", line.Fields[telemetry.FieldError])
		assert.Equal(t, "crypto", line.Fields[telemetry.FieldComponent])
		assert.Equal(t, pollInterval.String(), line.Fields["interval"])
	}

	// Loads run one after another, so every failed load has logged by the
	// time the first good one is reported.
	src.set(map[int]string{1: secretV1}, 1, nil)
	require.Eventually(t, func() bool { return len(got.all()) > 0 }, 5*time.Second, pollInterval)
	warned := len(rec.Logger.At(slog.LevelWarn))
	src.waitForLoads(t, 3)
	assert.Len(t, rec.Logger.At(slog.LevelWarn), warned, "a load that works logs nothing")
}

// Watch blocks while its context is live, and returns nil once it is done:
// a context that ends is how a watch stops, not an error.
func TestPollingWatcherReturnsWhenItsContextIsDone(t *testing.T) {
	src := newPollSource(map[int]string{1: secretV1}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	var got updates
	run := startWatch(ctx, pollingWatch(src, pollInterval, nil, got.record))

	src.waitForLoads(t, 2)
	require.False(t, isClosed(run.done), "Watch returned while its context was live")

	cancel()
	assert.NoError(t, run.wait(t))
}

// hangingSource is a SecretSource whose loads wait for their context to be
// done, like loads from a backend that does not answer. It closes loading
// when the first load starts.
type hangingSource struct {
	loading chan struct{}
	once    sync.Once
}

func (s *hangingSource) Load(ctx context.Context) (map[int]string, int, error) {
	s.once.Do(func() { close(s.loading) })
	<-ctx.Done()
	return nil, 0, ctx.Err()
}

// Watch gives its context to each load, so a load that hangs ends with the
// context, and Watch still returns nil soon after. The load that ended is
// not reported, and not logged: the end of the watch cut it short, and a
// warning would come with every shutdown.
func TestPollingWatcherEndsALoadInProgress(t *testing.T) {
	src := &hangingSource{loading: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	tel, rec := telemetrytest.New()
	var got updates
	run := startWatch(ctx, pollingWatch(src, pollInterval, tel, got.record))

	waitClosed(t, src.loading, "no load started")
	cancel()
	assert.NoError(t, run.wait(t))
	assert.Empty(t, got.all(), "a load that failed reaches nobody")
	assert.Empty(t, rec.Logger.Entries(), "a load the watch's end cut short is no failure to log")
}

// An interval that is not positive is a configuration error: Watch returns
// it at once and loads nothing. A ticker would panic on it, in the goroutine
// that runs the watch, where nothing recovers it.
func TestPollingWatcherRefusesAnIntervalThatIsNotPositive(t *testing.T) {
	for _, interval := range []time.Duration{0, -time.Second} {
		src := newPollSource(map[int]string{1: secretV1}, 1)
		err := startWatch(t.Context(), pollingWatch(src, interval, nil, func(map[int]string, int) {})).wait(t)
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "interval %s: %v", interval, err)
		assert.Zero(t, src.loadCount(), "interval %s: nothing polls", interval)
	}
}

// A key manager whose Watch runs over a polling watcher picks up a rotation
// within an interval, and keeps the old version. A poll that finds the same
// secrets is not a rotation: only the poll that found the new version is
// logged and audited.
func TestKeyManagerRotatesThroughAPollingWatcher(t *testing.T) {
	src := newPollSource(map[int]string{1: secretV1}, 1)
	tel, rec := telemetrytest.New()
	km, err := crypto.NewDefaultKeyManager(t.Context(), crypto.KeyManagerConfig{}, crypto.NewPollingWatcher(src, pollInterval, tel), tel)
	require.NoError(t, err)
	watchUntilEnd(t, km.Watch)
	old, err := km.GetByVersion(crypto.KeyPurposeTokenHash, 1)
	require.NoError(t, err)

	src.waitForLoads(t, 5)
	assert.Empty(t, rec.Audit.OfType(telemetry.AuditSecretRotated), "polls that found nothing new")
	assert.Equal(t, 1, km.CurrentVersion())

	src.set(map[int]string{1: secretV1, 2: secretV2}, 2, nil)
	require.Eventually(t, func() bool { return km.CurrentVersion() == 2 }, 5*time.Second, pollInterval)
	src.waitForLoads(t, 5)

	rotated := rec.Audit.OfType(telemetry.AuditSecretRotated)
	require.Len(t, rotated, 1, "one rotation, however many polls found it")
	assert.Equal(t, 2, rotated[0].Metadata["current_version"])
	applied := 0
	for _, line := range rec.Logger.Entries() {
		if line.Message == "secret rotation applied" {
			applied++
		}
	}
	assert.Equal(t, 1, applied)

	key, err := km.GetByVersion(crypto.KeyPurposeTokenHash, 1)
	require.NoError(t, err)
	assert.Equal(t, old, key, "the old version still verifies what it signed")
	assert.Equal(t, []int{1, 2}, km.Versions())
}
