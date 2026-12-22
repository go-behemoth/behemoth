package testutils

import (
	"context"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/telemetry"
)

// closeLimit bounds the Close that Boot registers. The work an instance
// runs in a test ends at once, so only a send or a watch that does not end
// reaches it.
const closeLimit = 10 * time.Second

// countLimit is the RateLimitConfig.Timeout of a Boot that sets none. The
// tests count in a database file, and a count waits for the disk. A CI
// runner's disk can stall for longer than core.DefaultRateLimitTimeout, and
// the rule then refuses a request that the test expects to pass.
const countLimit = time.Minute

// Boot calls engine.Boot and closes the instance when the test ends, so
// that no test leaves a secret watch or a send queue running. A Boot that
// fails has already stopped what it started, and nothing is registered.
//
// A nil cfg.Telemetry becomes Quiet(). Without a logger, Boot writes its
// warnings to standard error, and a failing package's output would repeat
// them for every Boot in it.
//
// A zero cfg.RateLimit.Timeout becomes countLimit. A test of the timeout sets
// its own.
//
// The Close gets a context of its own, because the test's context is done
// by the time cleanups run. The test fails if the instance has not stopped
// within closeLimit.
func Boot(t testing.TB, ctx context.Context, app *engine.PreparedApp, db behemoth.Database, cfg engine.BootConfig) (*engine.Instance, error) {
	t.Helper()
	if cfg.Telemetry == nil {
		cfg.Telemetry = Quiet()
	}
	if cfg.RateLimit.Timeout == 0 {
		cfg.RateLimit.Timeout = countLimit
	}
	inst, err := engine.Boot(ctx, app, db, cfg)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), closeLimit)
		defer cancel()
		if err := inst.Close(ctx); err != nil {
			t.Errorf("closing the instance: %v", err)
		}
	})
	return inst, nil
}

// Quiet returns a Telemetry whose logger drops every line, for a Boot whose
// lines the test does not read. Boot sees a logger there, so it writes
// nothing to standard error. A test that reads Boot's lines uses a recorder
// from telemetrytest.New instead.
func Quiet() *telemetry.Telemetry {
	return &telemetry.Telemetry{Logger: quietLogger{}}
}

// quietLogger drops every line, as telemetry.NoOpLogger does. Boot reads a
// NoOpLogger as no logger, and quietLogger as a logger.
type quietLogger struct{}

func (quietLogger) Debug(context.Context, string, behemoth.M) {}
func (quietLogger) Info(context.Context, string, behemoth.M)  {}
func (quietLogger) Warn(context.Context, string, behemoth.M)  {}
func (quietLogger) Error(context.Context, string, behemoth.M) {}
