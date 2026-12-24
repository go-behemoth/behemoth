package engine_test

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests of core.BackgroundPlugin: when Boot starts the work of a plugin, and
// how Close stops it.

// worker is a plugin with background work, run. started is closed when the
// work begins, and returned when it ends. Without a run, the work waits until
// its context ends.
type worker struct {
	name              string
	run               func(ctx context.Context)
	started, returned chan struct{}
}

func newWorker(name string, run func(ctx context.Context)) *worker {
	if run == nil {
		run = func(ctx context.Context) { <-ctx.Done() }
	}
	return &worker{name: name, run: run, started: make(chan struct{}), returned: make(chan struct{})}
}

func (w *worker) Meta() core.PluginMeta               { return core.PluginMeta{Name: w.name} }
func (*worker) Version() string                       { return "1.0.0" }
func (*worker) Declare(*core.PluginInitContext) error { return nil }
func (*worker) Register(core.HookRegistry) error      { return nil }
func (*worker) Init(*core.AuthContext) error          { return nil }

// RunBackground panics when it is called a second time: the work of a plugin
// runs once for each instance.
func (w *worker) RunBackground(ctx context.Context) {
	close(w.started)
	defer close(w.returned)
	w.run(ctx)
}

// initFunc is a plugin without background work whose Init is the function.
type initFunc func() error

func (initFunc) Meta() core.PluginMeta                 { return core.PluginMeta{Name: "init-func"} }
func (initFunc) Version() string                       { return "1.0.0" }
func (initFunc) Declare(*core.PluginInitContext) error { return nil }
func (initFunc) Register(core.HookRegistry) error      { return nil }
func (f initFunc) Init(*core.AuthContext) error        { return f() }

// notStarted checks that the work of w hasn't begun, a moment after a Boot
// that shouldn't start it: the work would begin in a goroutine.
func notStarted(t *testing.T, w *worker) {
	t.Helper()
	select {
	case <-w.started:
		t.Error("the work of the plugin was started")
	case <-time.After(100 * time.Millisecond):
	}
}

// The work of a plugin starts once every plugin's Init has returned. It keeps
// the values of Boot's context, goes on when that context is cancelled, and
// ends with Close, which waits for it.
func TestBackgroundWorkRunsUntilClose(t *testing.T) {
	contexts := make(chan context.Context, 1)
	initialized, sawInit := false, false
	w := newWorker("worker", func(ctx context.Context) {
		sawInit = initialized
		contexts <- ctx
		<-ctx.Done()
	})
	bootCtx, cancelBoot := context.WithCancel(context.WithValue(t.Context(), ctxKey{}, "boot"))
	defer cancelBoot()
	inst, err := boot(t, bootCtx, engine.BootConfig{}, w, initFunc(func() error { initialized = true; return nil }))
	require.NoError(t, err)

	var workCtx context.Context
	select {
	case workCtx = <-contexts:
	case <-time.After(waitLimit):
		t.Fatal("Boot did not start the work of the plugin")
	}
	assert.True(t, sawInit, "the work starts after the Init of every plugin")
	assert.Equal(t, "boot", workCtx.Value(ctxKey{}))
	cancelBoot()
	assert.NoError(t, workCtx.Err(), "the work goes on when Boot's context is cancelled")
	assert.False(t, isClosed(w.returned))

	require.NoError(t, inst.Close(withinLimit(t)))
	assert.ErrorIs(t, workCtx.Err(), context.Canceled)
	assert.True(t, isClosed(w.returned), "the work has returned when Close does")
}

// Close names the plugins whose work it stopped waiting for, and none whose
// work has returned, even when its context has already ended. A later Close
// waits for the rest.
func TestCloseNamesThePluginsStillWorking(t *testing.T) {
	h := newHold()
	held := func(context.Context) { <-h.released }
	first, quick, second := newWorker("first", held), newWorker("quick", nil), newWorker("second", held)
	inst, err := boot(t, t.Context(), engine.BootConfig{}, first, quick, second)
	require.NoError(t, err)
	t.Cleanup(h.release) // before the instance's own Close

	// Long enough for the quick one to return.
	soon, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	err = inst.Close(soon)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.EqualError(t, err, "background work of first: context deadline exceeded\nbackground work of second: context deadline exceeded")

	named := partsNamed(func() error { return inst.Close(soon) })
	assert.Equal(t, map[string]int{"background work of first": closeRuns, "background work of second": closeRuns}, named)

	h.release()
	require.NoError(t, inst.Close(withinLimit(t)), "a second Close waits for the work to return")
	assert.True(t, isClosed(first.returned) && isClosed(second.returned))
	assert.Empty(t, partsNamed(func() error { return inst.Close(soon) }))
}

// A Boot that fails, in the Init of a later plugin or in the last of its
// checks, starts no work.
func TestFailedBootStartsNoBackgroundWork(t *testing.T) {
	w := newWorker("worker", nil)
	_, err := boot(t, t.Context(), engine.BootConfig{}, w, initFunc(func() error { return errors.New("no such file") }))
	require.ErrorContains(t, err, "no such file")
	notStarted(t, w)

	w = newWorker("worker", nil)
	_, err = boot(t, t.Context(), engine.BootConfig{AllowMissingSecretVersions: []int{0}}, w)
	require.ErrorContains(t, err, "AllowMissingSecretVersions")
	assert.NotContains(t, err.Error(), "background work")
	notStarted(t, w)
}

// With CheckOnly, Boot starts no work. Its summary names the plugins that
// have some, as it does for a start.
func TestCheckOnlyStartsNoBackgroundWork(t *testing.T) {
	summary := func(t *testing.T, cfg engine.BootConfig, plugins ...core.Plugin) any {
		t.Helper()
		tel, rec := telemetrytest.New()
		cfg.Telemetry = tel
		_, err := boot(t, t.Context(), cfg, plugins...)
		require.NoError(t, err)
		infos := rec.Logger.At(slog.LevelInfo)
		require.NotEmpty(t, infos)
		return infos[len(infos)-1].Fields["background_plugins"]
	}
	none := initFunc(func() error { return nil })

	w := newWorker("worker", nil)
	assert.Equal(t, []string{"worker"}, summary(t, engine.BootConfig{CheckOnly: true}, none, w))
	notStarted(t, w)
	assert.Equal(t, []string{"a", "b"}, summary(t, engine.BootConfig{}, newWorker("a", nil), none, newWorker("b", nil)))
	assert.Equal(t, []string{}, summary(t, engine.BootConfig{}, none), "a list in a JSON log line, and not null")
}

// A panic in the work of a plugin is logged with the plugin's name. The
// process, the instance and the work of the other plugins go on, and Close
// takes the work as ended.
func TestAPanicInBackgroundWorkIsLogged(t *testing.T) {
	tel, rec := telemetrytest.New()
	broken := newWorker("broken", func(context.Context) { panic("index out of range") })
	healthy := newWorker("healthy", nil)
	inst, err := boot(t, t.Context(), engine.BootConfig{Telemetry: tel}, broken, healthy)
	require.NoError(t, err)

	require.Eventually(t, func() bool { return len(rec.Logger.At(slog.LevelError)) > 0 }, waitLimit, time.Millisecond)
	waitClosed(t, healthy.started, "Boot did not start the work of the other plugin")
	assert.False(t, isClosed(healthy.returned))
	assert.NoError(t, inst.Ready(t.Context()))
	require.NoError(t, inst.Close(withinLimit(t)))

	lines := rec.Logger.At(slog.LevelError)
	require.Len(t, lines, 1)
	assert.Contains(t, lines[0].Message, "background work panicked")
	assert.Equal(t, "broken", lines[0].Fields[telemetry.FieldPlugin])
	assert.Equal(t, "background", lines[0].Fields[telemetry.FieldComponent])
	assert.Contains(t, lines[0].Fields[telemetry.FieldError], "index out of range")
}

// Work that has nothing to do returns at once. That is no error, and Close
// doesn't wait for it.
func TestBackgroundWorkMayReturnEarly(t *testing.T) {
	tel, rec := telemetrytest.New()
	w := newWorker("worker", func(context.Context) {})
	inst, err := boot(t, t.Context(), engine.BootConfig{Telemetry: tel}, w)
	require.NoError(t, err)
	waitClosed(t, w.returned, "Boot did not start the work of the plugin")
	assert.NoError(t, inst.Close(withinLimit(t)))
	assert.Empty(t, rec.Logger.At(slog.LevelError))
}
