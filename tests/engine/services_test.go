package engine_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/identity"
	"github.com/go-behemoth/behemoth/secretsource"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
)

// Tests of BootConfig.Services: what Boot refuses, and how the keys of a
// service follow their source.

const (
	noteDelete core.Permission = "note:delete" // an admin permission of notesPlugin
	noteRead   core.Permission = "note:read"   // a self-service one
)

// notesPlugin declares noteDelete and noteRead.
type notesPlugin struct{}

func (notesPlugin) Meta() core.PluginMeta            { return core.PluginMeta{Name: "notes"} }
func (notesPlugin) Version() string                  { return "1.0.0" }
func (notesPlugin) Register(core.HookRegistry) error { return nil }
func (notesPlugin) Init(*core.AuthContext) error     { return nil }
func (notesPlugin) Declare(ic *core.PluginInitContext) error {
	return errors.Join(
		ic.Permissions.Declare(core.PermissionDef{Name: noteDelete, Kind: core.PermissionAdmin, Description: "Delete any note"}),
		ic.Permissions.Declare(core.PermissionDef{Name: noteRead, Kind: core.PermissionSelf, Description: "Read your notes"}),
	)
}

// serviceKey returns the service key whose digits are all digit.
func serviceKey(digit string) string { return core.ServiceKeyPrefix + strings.Repeat(digit, 64) }

// staticKeys is a source that can't be watched and holds keys, numbered from
// 1.
func staticKeys(keys ...string) crypto.StaticSecretSource {
	secrets := map[int]string{}
	for i, key := range keys {
		secrets[i+1] = key
	}
	return crypto.StaticSecretSource{Secrets: secrets, Current: 1}
}

// watchedKeys is a source that holds keys and reports what report tells it to.
func watchedKeys(keys ...string) *rotatingSource {
	return &rotatingSource{StaticSecretSource: staticKeys(keys...), rotations: make(chan rotation)}
}

// report makes src report that it holds keys, and returns once Boot's watch
// has taken the update.
func report(t *testing.T, src *rotatingSource, keys ...string) {
	t.Helper()
	r := rotation{secrets: staticKeys(keys...).Secrets, current: 1, applied: make(chan struct{})}
	select {
	case src.rotations <- r:
	case <-time.After(waitLimit):
		t.Fatal("no watch follows the source")
	}
	<-r.applied
}

// calling returns the name of the service that a call with key is, or the
// code of the error that the key is refused with.
func calling(inst *engine.Instance, key string) string {
	caller, _ := inst.Auth.Authenticator.Authenticate(context.Background(), &core.Credential{Kind: core.CredentialService, Value: key}, identity.Peer{Transport: "test"})
	if caller.IsAnonymous() {
		var domain *errs.DomainError
		if errors.As(caller.AuthError(), &domain) {
			return domain.Code
		}
		return "no code"
	}
	return caller.Principal().ID
}

// messagesOf returns the lines of rec with message, at any level.
func messagesOf(rec *telemetrytest.Recorder, message string) []telemetrytest.LogEntry {
	return slices.DeleteFunc(rec.Logger.Entries(), func(e telemetrytest.LogEntry) bool { return e.Message != message })
}

// noKeyIn checks that text holds no run of digits that keys are made of here.
func noKeyIn(t *testing.T, text string) {
	t.Helper()
	for _, digit := range []string{"a", "b", "c", "d", "z"} {
		assert.NotContains(t, text, strings.Repeat(digit, 16))
	}
}

const (
	keysChanged  = "the keys of a service changed"
	keysRejected = "rejected an invalid update of a service's keys; the service keeps the keys it had"
	watchStopped = "the watch of a service's keys stopped; a change to them will require a restart"
)

// Boot loads the keys of each service, and a service may do what is listed for
// it and nothing else.
func TestBootLoadsTheServices(t *testing.T) {
	inst, err := boot(t, t.Context(), engine.BootConfig{Services: map[string]core.ServiceConfig{
		"orders":  {Key: staticKeys(serviceKey("a"), serviceKey("b")), Permissions: []core.Permission{noteDelete}},
		"billing": {Key: staticKeys(serviceKey("c")), Permissions: []core.Permission{noteDelete}},
	}}, notesPlugin{})
	require.NoError(t, err)
	assert.Equal(t, "orders", calling(inst, serviceKey("a")))
	assert.Equal(t, "orders", calling(inst, serviceKey("b")), "a version that isn't current")
	assert.Equal(t, "billing", calling(inst, serviceKey("c")))
	assert.Equal(t, errs.CodeServiceKeyInvalid, calling(inst, serviceKey("d")))

	caller, _ := inst.Auth.Authenticator.Authenticate(t.Context(), &core.Credential{Kind: core.CredentialService, Value: serviceKey("a")}, identity.Peer{})
	ctx := identity.WithCaller(t.Context(), caller)
	assert.NoError(t, inst.Auth.Access.RequireAdmin(ctx, noteDelete))
	_, err = inst.Auth.Access.RequireUser(ctx, noteRead)
	assert.True(t, errs.IsCode(err, errs.CodeInsufficientScope), "%v", err)
}

// Boot refuses each setting that ADR-0020 lists, with a configuration error
// that names the service and holds no key.
func TestBootRefusesAService(t *testing.T) {
	good := core.ServiceConfig{Key: staticKeys(serviceKey("a")), Permissions: []core.Permission{noteDelete}}
	with := func(change func(*core.ServiceConfig)) core.ServiceConfig {
		c := good
		change(&c)
		return c
	}
	key := func(source crypto.SecretSource) core.ServiceConfig {
		return with(func(c *core.ServiceConfig) { c.Key = source })
	}
	permissions := func(p ...core.Permission) core.ServiceConfig {
		return with(func(c *core.ServiceConfig) { c.Permissions = p })
	}
	for name, tc := range map[string]struct {
		services map[string]core.ServiceConfig
		want     string
	}{
		"a name in capitals":         {map[string]core.ServiceConfig{"Orders": good}, `BootConfig.Services["Orders"]: a service's name is lowercase snake case`},
		"no key":                     {map[string]core.ServiceConfig{"orders": key(nil)}, `BootConfig.Services["orders"]: Key is not set`},
		"no permission":              {map[string]core.ServiceConfig{"orders": permissions()}, `BootConfig.Services["orders"]: Permissions is empty`},
		"an undeclared permission":   {map[string]core.ServiceConfig{"orders": permissions(noteDelete, "note:purge")}, `"note:purge", which no plugin in use declares`},
		"a self-service permission":  {map[string]core.ServiceConfig{"orders": permissions(noteRead)}, `"note:read", a self-service permission`},
		"a source that can't load":   {map[string]core.ServiceConfig{"orders": key(secretsource.File{Path: "/no/such/file"})}, `BootConfig.Services["orders"]: loading its key failed: secretsource.File: /no/such/file`},
		"a source without a key":     {map[string]core.ServiceConfig{"orders": key(staticKeys())}, `service "orders" has no key`},
		"a malformed key":            {map[string]core.ServiceConfig{"orders": key(staticKeys(serviceKey("z")))}, `a key of service "orders" isn't bhsvc_`},
		"a malformed second version": {map[string]core.ServiceConfig{"orders": key(staticKeys(serviceKey("a"), strings.Repeat("b", 64)))}, `a key of service "orders" isn't bhsvc_`},
		"one key in two services":    {map[string]core.ServiceConfig{"orders": good, "billing": good}, `services "billing" and "orders" have the same key`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := boot(t, t.Context(), engine.BootConfig{Services: tc.services}, notesPlugin{})
			require.ErrorContains(t, err, tc.want)
			assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
			noKeyIn(t, err.Error())
		})
	}
}

// Boot checks the settings of every service before it reads the first key.
func TestBootChecksTheServicesBeforeItLoadsAKey(t *testing.T) {
	_, err := boot(t, t.Context(), engine.BootConfig{Services: map[string]core.ServiceConfig{
		"billing": {Key: secretsource.File{Path: "/no/such/file"}, Permissions: []core.Permission{noteDelete}},
		"orders":  {Key: staticKeys(serviceKey("a"))},
	}}, notesPlugin{})
	require.ErrorContains(t, err, `BootConfig.Services["orders"]: Permissions is empty`)
}

// writeKeys fills dir as secretsource.Dir reads it, with versions, the highest
// being current. It replaces one file at a time, each at once, and in the
// order that leaves the directory readable throughout: a version is added
// before it is made current, and removed after.
func writeKeys(t *testing.T, dir string, versions map[int]string) {
	t.Helper()
	write := func(name, content string) {
		staged := filepath.Join(dir, ".staged")
		require.NoError(t, os.WriteFile(staged, []byte(content+"\n"), 0o600))
		require.NoError(t, os.Rename(staged, filepath.Join(dir, name)))
	}
	for version, key := range versions {
		write(fmt.Sprint(version), key)
	}
	write("current", fmt.Sprint(slices.Max(slices.Collect(maps.Keys(versions)))))
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, file := range files {
		var version int
		if _, err := fmt.Sscan(file.Name(), &version); err == nil && versions[version] == "" {
			require.NoError(t, os.Remove(filepath.Join(dir, file.Name())))
		}
	}
}

// A service changes its key without a restart and without a refused call: the
// new key works once it is in the directory, next to the old one, and the old
// one stops working once it is removed. Each change is one log line, however
// often the directory is read.
func TestServiceKeysFollowTheirDirectory(t *testing.T) {
	dir := t.TempDir()
	first, second := serviceKey("a"), serviceKey("b")
	writeKeys(t, dir, map[int]string{1: first})
	tel, rec := telemetrytest.New()
	inst, err := boot(t, t.Context(), engine.BootConfig{Telemetry: tel, Services: map[string]core.ServiceConfig{
		"orders": {Key: secretsource.Dir{Path: dir, Interval: time.Millisecond}, Permissions: []core.Permission{noteDelete}},
	}}, notesPlugin{})
	require.NoError(t, err)
	require.Equal(t, "orders", calling(inst, first))
	require.Equal(t, errs.CodeServiceKeyInvalid, calling(inst, second))

	writeKeys(t, dir, map[int]string{1: first, 2: second})
	require.Eventually(t, func() bool { return calling(inst, second) == "orders" }, waitLimit, time.Millisecond, "the added key")
	assert.Equal(t, "orders", calling(inst, first), "the old key still works")

	writeKeys(t, dir, map[int]string{2: second})
	require.Eventually(t, func() bool { return calling(inst, first) == errs.CodeServiceKeyInvalid }, waitLimit, time.Millisecond, "the removed key")
	assert.Equal(t, "orders", calling(inst, second))

	require.NoError(t, inst.Close(withinLimit(t)))
	changes := messagesOf(rec, keysChanged)
	require.Len(t, changes, 2)
	for i, held := range []int{2, 1} {
		assert.Equal(t, slog.LevelInfo, changes[i].Level)
		assert.Equal(t, "orders", changes[i].Fields["service"])
		assert.Equal(t, held, changes[i].Fields["keys"])
	}
	noKeyIn(t, fmt.Sprint(rec.Logger.Entries()))
}

// An update that can't be taken is logged, and the service keeps the keys it
// had. A correct one works again afterwards.
func TestABrokenUpdateKeepsTheServicesKeys(t *testing.T) {
	src := watchedKeys(serviceKey("a"))
	tel, rec := telemetrytest.New()
	inst, err := boot(t, t.Context(), engine.BootConfig{Telemetry: tel, Services: map[string]core.ServiceConfig{
		"orders":  {Key: src, Permissions: []core.Permission{noteDelete}},
		"billing": {Key: staticKeys(serviceKey("c")), Permissions: []core.Permission{noteDelete}},
	}}, notesPlugin{})
	require.NoError(t, err)

	for i, tc := range []struct {
		name, want string
		keys       []string
	}{
		{"no key", `service "orders" has no key`, nil},
		{"a malformed key", `a key of service "orders" isn't`, []string{serviceKey("b"), serviceKey("z")}},
		{"another service's key", `services "billing" and "orders" have the same key`, []string{serviceKey("b"), serviceKey("c")}},
	} {
		report(t, src, tc.keys...)
		lines := messagesOf(rec, keysRejected)
		require.Len(t, lines, i+1, tc.name)
		assert.Equal(t, slog.LevelError, lines[i].Level)
		assert.Equal(t, "orders", lines[i].Fields["service"])
		assert.Equal(t, "auth", lines[i].Fields["component"])
		assert.Contains(t, lines[i].Fields["error"], tc.want)
		assert.Equal(t, "orders", calling(inst, serviceKey("a")), tc.name)
		assert.Equal(t, errs.CodeServiceKeyInvalid, calling(inst, serviceKey("b")), tc.name)
		assert.Equal(t, "billing", calling(inst, serviceKey("c")), tc.name)
	}
	assert.Empty(t, messagesOf(rec, keysChanged))

	report(t, src, serviceKey("b"))
	assert.Equal(t, "orders", calling(inst, serviceKey("b")))
	assert.Equal(t, errs.CodeServiceKeyInvalid, calling(inst, serviceKey("a")))
	noKeyIn(t, fmt.Sprint(rec.Logger.Entries()))
}

// A directory that a configuration file names has no telemetry of its own. A
// read that fails is logged through Boot's, for a service's key and for the
// master secret, and the keys stay.
func TestAFailedReadIsLoggedThroughBootsTelemetry(t *testing.T) {
	// decoded returns the source for {dir: <a new directory>}, holding value
	// as version 1, polled often enough for a test.
	decoded := func(value string) (secretsource.Dir, string) {
		dir := t.TempDir()
		writeKeys(t, dir, map[int]string{1: value})
		source, err := secretsource.Decode(map[string]any{"dir": dir})
		require.NoError(t, err)
		d := source.(secretsource.Dir)
		require.Nil(t, d.Telemetry)
		d.Interval = time.Millisecond
		return d, dir
	}
	master, masterDir := decoded(testSecret)
	key, keyDir := decoded(serviceKey("a"))
	tel, rec := telemetrytest.New()
	inst, err := boot(t, t.Context(), engine.BootConfig{
		Telemetry: tel,
		Crypto:    crypto.Config{Secrets: master},
		Services:  map[string]core.ServiceConfig{"orders": {Key: key, Permissions: []core.Permission{noteDelete}}},
	}, notesPlugin{})
	require.NoError(t, err)

	for _, dir := range []string{masterDir, keyDir} {
		require.NoError(t, os.Remove(filepath.Join(dir, "current")))
		require.Eventually(t, func() bool {
			return slices.ContainsFunc(rec.Logger.At(slog.LevelWarn), func(e telemetrytest.LogEntry) bool {
				return strings.Contains(fmt.Sprint(e.Fields["error"]), filepath.Join(dir, "current"))
			})
		}, waitLimit, time.Millisecond, dir)
	}
	assert.Equal(t, "orders", calling(inst, serviceKey("a")))
	noKeyIn(t, fmt.Sprint(rec.Logger.Entries()))
}

// stoppingSource is a source whose watch stops at once with an error.
type stoppingSource struct{ crypto.StaticSecretSource }

func (stoppingSource) Watch(context.Context, func(map[int]string, int)) error {
	return errors.New("the vault refused the subscription")
}

// A watch that stops on its own is logged, and the keys stay.
func TestAStoppedServiceWatchIsLogged(t *testing.T) {
	tel, rec := telemetrytest.New()
	inst, err := boot(t, t.Context(), engine.BootConfig{Telemetry: tel, Services: map[string]core.ServiceConfig{
		"orders": {Key: stoppingSource{staticKeys(serviceKey("a"))}, Permissions: []core.Permission{noteDelete}},
	}}, notesPlugin{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(messagesOf(rec, watchStopped)) == 1 }, waitLimit, time.Millisecond)
	line := messagesOf(rec, watchStopped)[0]
	assert.Equal(t, slog.LevelWarn, line.Level)
	assert.Equal(t, "orders", line.Fields["service"])
	assert.Equal(t, "the vault refused the subscription", line.Fields["error"])
	assert.Equal(t, "orders", calling(inst, serviceKey("a")))
}

// Close ends the watch of a service's keys and waits for it. A Close whose
// deadline passes first names it.
func TestCloseWaitsForTheServiceWatches(t *testing.T) {
	src := newWatchProbe()
	src.Secrets = map[int]string{1: serviceKey("a")}
	src.hold = newHold()
	inst, err := boot(t, t.Context(), engine.BootConfig{Services: map[string]core.ServiceConfig{
		"orders":  {Key: src, Permissions: []core.Permission{noteDelete}},
		"billing": {Key: watchedKeys(serviceKey("b")), Permissions: []core.Permission{noteDelete}},
	}}, notesPlugin{})
	require.NoError(t, err)
	t.Cleanup(src.hold.release)
	waitClosed(t, src.started, "Boot did not start the watch")

	expired, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	err = inst.Close(expired)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.ErrorContains(t, err, "service key watch: ")
	assert.NotContains(t, err.Error(), "secret watch")

	src.hold.release()
	require.NoError(t, inst.Close(withinLimit(t)))
	assert.True(t, isClosed(src.returned))
}

// With CheckOnly, Boot loads and checks the keys and starts no watch. A Boot
// that fails after the keys were loaded starts none either.
func TestNoServiceWatchWithoutAStart(t *testing.T) {
	src := newWatchProbe()
	services := map[string]core.ServiceConfig{"orders": {Key: src, Permissions: []core.Permission{noteDelete}}}
	_, err := boot(t, t.Context(), engine.BootConfig{CheckOnly: true, Services: services}, notesPlugin{})
	require.ErrorContains(t, err, `a key of service "orders" isn't`, "the probe holds a master secret")

	src.Secrets = map[int]string{1: serviceKey("a")}
	inst, err := boot(t, t.Context(), engine.BootConfig{CheckOnly: true, Services: services}, notesPlugin{})
	require.NoError(t, err)
	require.NoError(t, inst.Close(withinLimit(t)))
	_, err = boot(t, t.Context(), engine.BootConfig{Services: services}, notesPlugin{}, &queuingPlugin{})
	require.Error(t, err)
	assert.False(t, isClosed(src.started))
}

// Boot's summary line names the services, and those whose keys can change
// without a restart.
func TestBootSummaryNamesTheServices(t *testing.T) {
	tel, rec := telemetrytest.New()
	_, err := boot(t, t.Context(), engine.BootConfig{Telemetry: tel, Services: map[string]core.ServiceConfig{
		"orders":  {Key: watchedKeys(serviceKey("a")), Permissions: []core.Permission{noteDelete}},
		"billing": {Key: staticKeys(serviceKey("b")), Permissions: []core.Permission{noteDelete}},
	}}, notesPlugin{})
	require.NoError(t, err)
	summary := messagesOf(rec, "behemoth booted")
	require.Len(t, summary, 1)
	assert.Equal(t, []string{"billing", "orders"}, summary[0].Fields["services"])
	assert.Equal(t, []string{"orders"}, summary[0].Fields["services_watched"])
}
