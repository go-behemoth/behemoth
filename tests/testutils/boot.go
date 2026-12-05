package testutils

import (
	"context"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/engine"
)

// closeLimit bounds the Close that Boot registers. The work an instance
// runs in a test ends at once, so only a send or a watch that does not end
// reaches it.
const closeLimit = 10 * time.Second

// Boot calls engine.Boot and closes the instance when the test ends, so
// that no test leaves a secret watch or a send queue running. A Boot that
// fails has already stopped what it started, and nothing is registered.
//
// The Close gets a context of its own, because the test's context is done
// by the time cleanups run. The test fails if the instance has not stopped
// within closeLimit.
func Boot(t testing.TB, ctx context.Context, app *engine.PreparedApp, db behemoth.Database, cfg engine.BootConfig) (*engine.Instance, error) {
	t.Helper()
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
