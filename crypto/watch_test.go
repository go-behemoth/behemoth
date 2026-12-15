package crypto_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests of the secret watch: the key manager's Watch, and Services.Watch,
// which Boot runs. The polling watcher's own tests are in
// polling_watcher_test.go.

// watchProbe is a WatchableSecretSource whose Watch closes started when it
// begins and returned when it ends, and waits for its context in between.
type watchProbe struct {
	crypto.StaticSecretSource
	started, returned chan struct{}
}

func newWatchProbe() *watchProbe {
	return &watchProbe{
		StaticSecretSource: crypto.StaticSecretSource{Secrets: map[int]string{1: secretV1}, Current: 1},
		started:            make(chan struct{}),
		returned:           make(chan struct{}),
	}
}

// Watch panics when it is called a second time: a key manager runs one
// watch.
func (p *watchProbe) Watch(ctx context.Context, _ func(map[int]string, int)) error {
	close(p.started)
	defer close(p.returned)
	<-ctx.Done()
	return nil
}

// A rotation that the source's watch reports reaches the functions given to
// OnRotation, through the key manager's Watch, before the watch takes the
// next update.
func TestKeyManagerWatchReportsARotation(t *testing.T) {
	km, src := newKeys(t, map[int]string{1: secretV1}, 1)
	type call struct {
		added   []int
		current int
	}
	var calls []call
	km.OnRotation(func(added []int, current int) { calls = append(calls, call{added, current}) })

	rotateToV2(src)
	assert.Equal(t, []call{{[]int{2}, 2}}, calls)
	src.rotate(map[int]string{1: secretV1, 2: secretV2}, 1)
	assert.Equal(t, []call{{[]int{2}, 2}, {nil, 1}}, calls, "a rollback adds no version")
}

// The constructor loads the source and starts nothing. Watch runs the
// source's Watch and blocks while it runs. It returns nil once its context is
// done, and the source's Watch has returned by then.
func TestKeyManagerWatchRunsTheSourcesWatch(t *testing.T) {
	src := newWatchProbe()
	km, err := crypto.NewDefaultKeyManager(t.Context(), crypto.KeyManagerConfig{}, src, nil)
	require.NoError(t, err)
	assert.False(t, isClosed(src.started), "the constructor starts no watch")

	ctx, cancel := context.WithCancel(t.Context())
	run := startWatch(ctx, km.Watch)
	waitClosed(t, src.started, "Watch did not start the source's watch")
	assert.False(t, isClosed(run.done), "Watch blocks while the source's watch runs")

	cancel()
	require.NoError(t, run.wait(t))
	assert.True(t, isClosed(src.returned), "the source's watch has returned when Watch does")
}

// Over a source that can't be watched, Watch has nothing to run, and returns
// nil at once.
func TestKeyManagerWatchReturnsAtOnceOverAPlainSource(t *testing.T) {
	src := crypto.StaticSecretSource{Secrets: map[int]string{1: secretV1}, Current: 1}
	km, err := crypto.NewDefaultKeyManager(t.Context(), crypto.KeyManagerConfig{}, src, nil)
	require.NoError(t, err)
	assert.NoError(t, startWatch(t.Context(), km.Watch).wait(t))
}

// A source whose Watch stops with an error ends the key manager's watch:
// Watch returns the error, and logs one warning, since rotation then needs a
// restart.
func TestKeyManagerWatchReturnsTheSourcesError(t *testing.T) {
	tel, rec := telemetrytest.New()
	src := crypto.NewPollingWatcher(newPollSource(map[int]string{1: secretV1}, 1), 0, nil)
	km, err := crypto.NewDefaultKeyManager(t.Context(), crypto.KeyManagerConfig{}, src, tel)
	require.NoError(t, err)

	err = startWatch(t.Context(), km.Watch).wait(t)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "the source's error: %v", err)
	assert.Len(t, rec.Logger.At(slog.LevelWarn), 1, "one warning for the watch that stopped")
}

// New loads the secrets and starts nothing. Services.Watch runs the watch of
// the key manager New built, as Boot does, until its context is done.
func TestServicesWatchRunsTheKeyManagersWatch(t *testing.T) {
	src := newWatchProbe()
	suite, err := crypto.New(t.Context(), crypto.Config{Secrets: src}, nil)
	require.NoError(t, err)
	assert.False(t, isClosed(src.started), "New starts no watch")

	ctx, cancel := context.WithCancel(t.Context())
	run := startWatch(ctx, suite.Watch)
	waitClosed(t, src.started, "Services.Watch did not start the source's watch")

	cancel()
	require.NoError(t, run.wait(t))
	assert.True(t, isClosed(src.returned), "the source's watch has returned when Services.Watch does")
}

// With a key manager New did not build, Services.Watch has nothing to run,
// and returns nil at once.
func TestServicesWatchReturnsAtOnceWithAnotherKeyManager(t *testing.T) {
	suite := crypto.Services{Keys: fixedKeys{}}
	assert.NoError(t, startWatch(t.Context(), suite.Watch).wait(t))
}

// Watchable is true only for the key manager New built, over a source that
// can be watched.
func TestServicesWatchableOnlyOverAWatchableSource(t *testing.T) {
	plain := crypto.StaticSecretSource{Secrets: map[int]string{1: secretV1}, Current: 1}
	watched, err := crypto.New(t.Context(), crypto.Config{Secrets: crypto.NewPollingWatcher(plain, time.Hour, nil)}, nil)
	require.NoError(t, err)
	assert.True(t, watched.Watchable())

	static, err := crypto.New(t.Context(), crypto.Config{Secrets: plain}, nil)
	require.NoError(t, err)
	assert.False(t, static.Watchable())
	assert.False(t, crypto.Services{Keys: fixedKeys{}}.Watchable())
}
