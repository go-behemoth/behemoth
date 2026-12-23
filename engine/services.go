package engine

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/auth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/telemetry"
)

// callingServices is the services of BootConfig.Services: the keys that the
// authenticator looks calls up in, and the sources that keep the keys up to
// date. See ADR-0020.
type callingServices struct {
	keys    *auth.ServiceKeys
	names   []string // every service, in ascending order
	watched []serviceWatch
}

// serviceWatch is a service whose source of keys reports changes.
type serviceWatch struct {
	name        string
	permissions []core.Permission
	source      crypto.WatchableSecretSource
}

// loadServices checks services, which is BootConfig.Services, and loads the
// keys of each one. It checks every service before it loads the first key.
// declared is the permissions of core and the plugins. A source that logs and
// has no telemetry of its own gets tel.
//
// It starts no watch: callingServices.watch does. It returns a configuration
// error that names the service, and that holds no key.
func loadServices(ctx context.Context, services map[string]core.ServiceConfig, declared core.PermissionCatalog, tel *telemetry.Telemetry) (*callingServices, error) {
	loaded := &callingServices{keys: auth.NewServiceKeys(), names: slices.Sorted(maps.Keys(services))}
	for _, name := range loaded.names {
		err := services[name].Validate(name)
		if err == nil {
			err = services[name].CheckPermissions(declared)
		}
		if err != nil {
			return nil, serviceError(name, err)
		}
	}
	for _, name := range loaded.names {
		permissions := services[name].Permissions
		source := crypto.SourceWithTelemetry(services[name].Key, tel)
		versions, _, err := source.Load(ctx)
		if err != nil {
			return nil, serviceError(name, fmt.Errorf("loading its key failed: %w", err))
		}
		if _, err := loaded.keys.Set(name, permissions, keysOf(versions)); err != nil {
			return nil, serviceError(name, err)
		}
		if watchable, ok := source.(crypto.WatchableSecretSource); ok {
			loaded.watched = append(loaded.watched, serviceWatch{name, permissions, watchable})
		}
	}
	return loaded, nil
}

// serviceError returns Boot's configuration error for err, a problem of the
// service called name.
func serviceError(name string, err error) error {
	return errs.NewConfigurationError("Boot", fmt.Sprintf("BootConfig.Services[%q]: %v", name, err), err)
}

// keysOf returns the keys of every version that a source gave. Which version
// is current doesn't matter, since a service may use any of them.
func keysOf(versions map[int]string) []string {
	return slices.Collect(maps.Values(versions))
}

// watchedNames returns the names of the services whose keys can change without
// a restart, in ascending order.
func (s *callingServices) watchedNames() []string {
	names := make([]string, len(s.watched))
	for i, w := range s.watched {
		names[i] = w.name
	}
	return names
}

// watch follows the source of each watched service until ctx is done, and
// returns once every watch has.
func (s *callingServices) watch(ctx context.Context, log telemetry.Logger) {
	var wg sync.WaitGroup
	for _, w := range s.watched {
		wg.Go(func() { w.run(ctx, s.keys, log) })
	}
	wg.Wait()
}

// run gives keys what the service's source reports, until ctx is done. It
// refuses an update without a key, with a malformed key, or with a key of
// another service, and logs it. The service then keeps the keys it had. A
// source that is polled reports the same state at each poll, so a line for a
// change is written only when the keys changed, and a refused update is logged
// at each poll until it is corrected. No line holds a key.
func (w serviceWatch) run(ctx context.Context, keys *auth.ServiceKeys, log telemetry.Logger) {
	err := w.source.Watch(ctx, func(versions map[int]string, _ int) {
		changed, err := keys.Set(w.name, w.permissions, keysOf(versions))
		switch {
		case err != nil:
			log.Error(ctx, "rejected an invalid update of a service's keys; the service keeps the keys it had",
				telemetry.ErrorFields(err, behemoth.M{"service": w.name}))
		case changed:
			log.Info(ctx, "the keys of a service changed", behemoth.M{"service": w.name, "keys": len(versions)})
		}
	})
	if err != nil {
		log.Warn(ctx, "the watch of a service's keys stopped; a change to them will require a restart",
			telemetry.ErrorFields(err, behemoth.M{"service": w.name}))
	}
}
