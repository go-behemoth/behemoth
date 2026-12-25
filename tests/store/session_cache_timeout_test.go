package store_test

import (
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/auth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// frozenKV is a memoryKV that stops answering while it is frozen, like a Redis
// whose process hangs.
type frozenKV struct {
	memoryKV
	// honorsContext makes a call end with its context, as a go-redis client
	// with ContextTimeoutEnabled does. Without it, only the end of the test
	// ends the call.
	honorsContext bool
	frozen        atomic.Bool
	calls         atomic.Int64 // made while frozen
	over          chan struct{}
}

func (k *frozenKV) wait(ctx context.Context) error {
	if !k.frozen.Load() {
		return nil
	}
	k.calls.Add(1)
	if k.honorsContext {
		<-ctx.Done()
		return ctx.Err()
	}
	<-k.over
	return errUnreachable
}

func (k *frozenKV) Get(ctx context.Context, key string) (string, error) {
	if err := k.wait(ctx); err != nil {
		return "", err
	}
	return k.memoryKV.Get(ctx, key)
}

func (k *frozenKV) Set(ctx context.Context, key, value string, ttl int) error {
	if err := k.wait(ctx); err != nil {
		return err
	}
	return k.memoryKV.Set(ctx, key, value, ttl)
}

func (k *frozenKV) Delete(ctx context.Context, key string) error {
	if err := k.wait(ctx); err != nil {
		return err
	}
	return k.memoryKV.Delete(ctx, key)
}

func (k *frozenKV) SetIfNewer(ctx context.Context, key, value string, version int64, ttl time.Duration) (bool, error) {
	if err := k.wait(ctx); err != nil {
		return false, err
	}
	return k.memoryKV.SetIfNewer(ctx, key, value, version, ttl)
}

func (k *frozenKV) GetVersioned(ctx context.Context, key string) (string, int64, error) {
	if err := k.wait(ctx); err != nil {
		return "", 0, err
	}
	return k.memoryKV.GetVersioned(ctx, key)
}

// frozenCache returns a session manager whose cache the test can freeze. It
// keeps the default CacheTimeout, which takes no real time on synctest's fake
// clock.
func frozenCache(t *testing.T, versioned, honorsContext bool, cfg core.SessionConfig) (core.SessionManager, *frozenKV, *passDispatcher, *telemetrytest.Recorder) {
	t.Helper()
	cache := &frozenKV{honorsContext: honorsContext, over: make(chan struct{})}
	t.Cleanup(func() { close(cache.over) })
	var kv behemoth.KeyValueStorage = cache
	if !versioned {
		kv = plainKV{cache}
	}
	tel, rec := telemetrytest.New()
	d := &passDispatcher{}
	return auth.NewSessionManager(store.New(sessionsTokensDB(t)), kv, testCrypto(t), cfg, d, tel, managersAuth), cache, d, rec
}

// inBubble runs a subtest on synctest's fake clock.
func inBubble(t *testing.T, name string, test func(*testing.T)) {
	t.Run(name, func(t *testing.T) { synctest.Test(t, test) })
}

// Each method waits once for a cache that doesn't answer, for CacheTimeout, and
// goes on with the database. The number of sessions makes no difference.
func TestSessionCacheThatDoesNotAnswer(t *testing.T) {
	ctx := context.Background()
	active := core.SessionMeta{State: models.SessionActive}
	for _, versioned := range []bool{true, false} {
		for client, honorsContext := range map[string]bool{"honors the context": true, "ignores the context": false} {
			inBubble(t, cacheKind(versioned)+"/"+client, func(t *testing.T) {
				sm, cache, d, rec := frozenCache(t, versioned, honorsContext, core.SessionConfig{ExpiresIn: time.Hour, UpdateAge: 2 * time.Hour})
				var sessions []*models.Session
				var raws []string
				for range 3 {
					sess, raw, err := sm.Create(ctx, "u1", active)
					require.NoError(t, err)
					sessions, raws = append(sessions, sess), append(raws, raw)
				}
				pending, _, err := sm.Create(ctx, "u2", core.SessionMeta{State: models.SessionPending})
				require.NoError(t, err)
				require.Empty(t, rec.Logger.At(slog.LevelWarn))

				cache.frozen.Store(true)
				waits := func(name string, operation func()) {
					t.Helper()
					before, start := cache.calls.Load(), time.Now()
					operation()
					assert.EqualValues(t, 1, cache.calls.Load()-before, "%s: calls to a cache that doesn't answer", name)
					assert.Equal(t, core.DefaultSessionCacheTimeout, time.Since(start), name)
				}

				waits("Get", func() {
					sess, err := sm.Get(ctx, raws[0])
					require.NoError(t, err)
					assert.Equal(t, sessions[0].ID, sess.ID)
				})
				warnings := rec.Logger.At(slog.LevelWarn)
				require.Len(t, warnings, 1, "one line for one lookup")
				assert.True(t, strings.HasPrefix(warnings[0].Message, "session cache read timed out"), warnings[0].Message)
				assert.Equal(t, "500ms", warnings[0].Fields["timeout"])

				waits("Touch", func() {
					touched, err := sm.Touch(ctx, sessions[0])
					require.NoError(t, err)
					assert.NotNil(t, touched)
				})
				waits("Create", func() {
					_, _, err := sm.Create(ctx, "u3", active)
					require.NoError(t, err)
				})
				waits("Promote", func() {
					_, _, err := sm.Promote(ctx, pending.ID, "totp")
					require.NoError(t, err)
				})
				waits("Revoke", func() {
					err := sm.Revoke(ctx, sessions[0].ID, "user_logout")
					assert.True(t, errs.IsCode(err, errs.CodeServerBusy), "%v", err)
				})
				rec.Logger.Reset()
				waits("RevokeAllForUser", func() {
					err := sm.RevokeAllForUser(ctx, "u1", "password_reset", "")
					assert.True(t, errs.IsCode(err, errs.CodeServerBusy), "%v", err)
				})
				assert.Len(t, rec.Logger.At(slog.LevelWarn), 3, "a line for each copy that is left, although only one write was tried")
				for id, state := range sessionStates(t, sm, "u1") {
					assert.Equal(t, models.SessionRevoked, state, "the row of %s", id)
				}
				waits("Evict", func() {
					err := sm.Evict(ctx, sessions)
					assert.True(t, errs.IsCode(err, errs.CodeServerBusy), "%v", err)
				})
				fired := d.fired(hooks.HookSessionAfterRevoke)
				waits("Discard", func() { require.NoError(t, sm.Discard(ctx, sessions, core.SessionRevokedUserDeleted)) })
				assert.Equal(t, 3, d.fired(hooks.HookSessionAfterRevoke)-fired, "each session is reported")

				// The cache still has the active copies. A repeated revoke replaces
				// them once it answers again.
				cache.frozen.Store(false)
				require.NoError(t, sm.RevokeAllForUser(ctx, "u1", "password_reset", ""))
				for _, raw := range raws {
					_, err := sm.Get(ctx, raw)
					assert.True(t, errs.IsCode(err, errs.CodeSessionRevoked), "%v", err)
				}
			})
		}
	}
}

// A Create that ends an older session to make room writes the cache for both
// sessions, and still waits only once.
func TestSessionLimitWaitsOnceForACacheThatDoesNotAnswer(t *testing.T) {
	synctest.Test(t, testSessionLimitWaitsOnce)
}

func testSessionLimitWaitsOnce(t *testing.T) {
	ctx := context.Background()
	sm, cache, _, _ := frozenCache(t, true, false, core.SessionConfig{ExpiresIn: time.Hour, MaxConcurrent: 1, EvictOldestOnLimit: true})
	first, _, err := sm.Create(ctx, "u1", core.SessionMeta{State: models.SessionActive})
	require.NoError(t, err)
	cache.frozen.Store(true)
	second, _, err := sm.Create(ctx, "u1", core.SessionMeta{State: models.SessionActive})
	require.NoError(t, err)
	assert.EqualValues(t, 1, cache.calls.Load())
	assert.Equal(t, map[string]models.SessionState{first.ID: models.SessionRevoked, second.ID: models.SessionActive}, sessionStates(t, sm, "u1"))
}

// Under FailOpen, a revoke whose cache write times out succeeds, as it does
// when the cache refuses the write.
func TestSessionRevokeUnderFailOpenIgnoresACacheThatDoesNotAnswer(t *testing.T) {
	synctest.Test(t, testSessionRevokeUnderFailOpen)
}

func testSessionRevokeUnderFailOpen(t *testing.T) {
	ctx := context.Background()
	sm, cache, _, rec := frozenCache(t, true, false, core.SessionConfig{ExpiresIn: time.Hour, CacheFailureMode: core.FailOpen})
	sess, _, err := sm.Create(ctx, "u1", core.SessionMeta{State: models.SessionActive})
	require.NoError(t, err)
	cache.frozen.Store(true)
	require.NoError(t, sm.Revoke(ctx, sess.ID, "user_logout"))
	assert.Equal(t, map[string]models.SessionState{sess.ID: models.SessionRevoked}, sessionStates(t, sm, "u1"))
	assert.NotEmpty(t, rec.Logger.At(slog.LevelWarn))
}

// A caller that leaves ends the wait. That is not a timeout of the cache, so
// nothing is logged.
func TestSessionCacheWaitEndsWithTheCaller(t *testing.T) {
	for client, honorsContext := range map[string]bool{"honors the context": true, "ignores the context": false} {
		inBubble(t, client, func(t *testing.T) {
			sm, cache, _, rec := frozenCache(t, true, honorsContext, core.SessionConfig{ExpiresIn: time.Hour})
			_, raw, err := sm.Create(context.Background(), "u1", core.SessionMeta{State: models.SessionActive})
			require.NoError(t, err)
			cache.frozen.Store(true)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			_, err = sm.Get(ctx, raw)
			require.ErrorIs(t, err, context.Canceled)
			assert.Empty(t, rec.Logger.At(slog.LevelWarn))
		})
	}
}

// panickingKV panics when it is read.
type panickingKV struct{ memoryKV }

func (*panickingKV) GetVersioned(context.Context, string) (string, int64, error) {
	panic("a bug in the storage")
}

// A panic of the storage reaches the caller, where the router recovers it. On
// a goroutine of its own, it would end the process.
func TestSessionCachePanicReachesTheCaller(t *testing.T) {
	sm := auth.NewSessionManager(store.New(sessionsTokensDB(t)), &panickingKV{}, testCrypto(t),
		core.SessionConfig{ExpiresIn: time.Hour}, &passDispatcher{}, nil, managersAuth)
	assert.PanicsWithValue(t, "a bug in the storage", func() { sm.Get(context.Background(), "token") })
}
