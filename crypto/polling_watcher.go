package crypto

import (
	"context"
	"fmt"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/telemetry"
)

// PollingWatcher makes a SecretSource that can't report a change watchable:
// it loads the source again every interval. A key manager over it picks up
// a rotation within one interval while its Watch runs.
type PollingWatcher struct {
	SecretSource
	interval time.Duration
	tel      *telemetry.Telemetry
}

// NewPollingWatcher returns a watcher that loads source every interval. It
// logs each load that fails through tel. With a nil tel, it logs through the
// telemetry of the key manager built over it (see [LoggingSecretSource]), and
// a Watch that you call yourself logs nothing.
func NewPollingWatcher(source SecretSource, interval time.Duration, tel *telemetry.Telemetry) *PollingWatcher {
	return &PollingWatcher{SecretSource: source, interval: interval, tel: tel}
}

// WithTelemetry returns a copy of p that logs through tel, or p itself when it
// was built with a telemetry.
func (p *PollingWatcher) WithTelemetry(tel *telemetry.Telemetry) SecretSource {
	if p.tel != nil {
		return p
	}
	with := *p
	with.tel = tel
	return &with
}

// Watch loads the source every interval until ctx is done, and then returns
// nil. It blocks, and starts no goroutine of its own. It calls onUpdate with
// the result of every load, changed or not; the key manager ignores an update
// that changes nothing.
//
// A load that fails is logged at Warn with its error, and tried again at the
// next tick. While loads fail, the key manager keeps the secrets it has, and
// a rotation waits for the first load that works. A load that fails after
// ctx is done ends the watch without a line.
//
// An interval that is not positive is a configuration error, which Watch
// returns at once.
func (p *PollingWatcher) Watch(ctx context.Context, onUpdate func(map[int]string, int)) error {
	if p.interval <= 0 {
		return errs.NewConfigurationError("PollingWatcher.Watch", fmt.Sprintf("the interval must be positive, not %s", p.interval), nil)
	}
	log := telemetry.OrDefault(p.tel).Named("crypto").Logger

	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			secrets, current, err := p.Load(ctx)
			if err != nil {
				// The watch is ending, and the load was likely cut short
				// by it. A warning would report a failure at every
				// shutdown.
				if ctx.Err() != nil {
					return nil
				}
				log.Warn(ctx, "secret source load failed; trying again at the next poll",
					telemetry.ErrorFields(err, behemoth.M{"interval": p.interval.String()}))
				continue
			}
			onUpdate(secrets, current)
		}
	}
}

// Compile-time checks that PollingWatcher can be watched and takes a telemetry.
var (
	_ WatchableSecretSource = (*PollingWatcher)(nil)
	_ LoggingSecretSource   = (*PollingWatcher)(nil)
)
