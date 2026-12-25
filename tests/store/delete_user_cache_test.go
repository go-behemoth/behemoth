package store_test

import (
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/go-behemoth/behemoth/tests/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deletingReplica is one of two instances that share a database and a session
// cache. It records what its hooks and its telemetry hear.
type deletingReplica struct {
	*core.AuthContext
	rec *telemetrytest.Recorder
	// deleted and ended count data.user.deleted and auth.session.afterRevoke.
	deleted, ended int
}

// deletingReplicas boots two replicas over one database, both with cfg.
// healthy reaches mem, the cache the two share. A network fault separates
// cutOff from the cache, so every call it makes to the cache fails. versioned
// is as in cacheReplicas.
func deletingReplicas(t *testing.T, versioned bool, cfg core.SessionConfig) (healthy, cutOff *deletingReplica, mem *memoryKV) {
	t.Helper()
	mem = &memoryKV{}
	var reachable, unreachable behemoth.KeyValueStorage = mem, brokenKV{}
	if !versioned {
		reachable, unreachable = plainKV{mem}, plainKV{brokenKV{}}
	}
	file := filepath.Join(t.TempDir(), "replicas.db")
	return bootDeletingReplica(t, file, true, reachable, cfg), bootDeletingReplica(t, file, false, unreachable, cfg), mem
}

// bootDeletingReplica boots one replica on the SQLite database in file, and
// creates the tables when it is the first.
func bootDeletingReplica(t *testing.T, file string, first bool, kv behemoth.KeyValueStorage, cfg core.SessionConfig) *deletingReplica {
	t.Helper()
	app, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	sqlDB, err := sql.Open("sqlite3", "file:"+file+"?_foreign_keys=on&_busy_timeout=10000&_txlock=immediate")
	require.NoError(t, err)
	t.Cleanup(func() { sqlDB.Close() })
	if first {
		createTables(t, sqliteAdapter.NewSQLiteDriver(sqlDB, app.Resolver), app.Schemas.All())
	}
	tel, rec := telemetrytest.New()
	r := &deletingReplica{rec: rec}
	inst, err := testutils.Boot(t, context.Background(), app, sqliteAdapter.NewSQLiteAdapter(sqlDB, app.Resolver), engine.BootConfig{
		Crypto: crypto.Config{
			Secrets: crypto.StaticSecretSource{Secrets: map[int]string{1: strings.Repeat("ab", 32)}, Current: 1},
		},
		Session:   cfg,
		KV:        kv,
		Telemetry: tel,
		Hooks: func(reg core.HookRegistry) error {
			for point, count := range map[core.HookPoint]*int{hooks.HookUserDeleted: &r.deleted, hooks.HookSessionAfterRevoke: &r.ended} {
				if err := reg.OnAfter(point, func(*core.HookContext, any) error { *count++; return nil }, nil); err != nil {
					return err
				}
			}
			return nil
		},
	})
	require.NoError(t, err)
	r.AuthContext = inst.Auth
	return r
}

// userWithCachedSession creates a user with an account and an active session
// through r, and reads the session once, so that r's cache holds its copy.
func userWithCachedSession(t *testing.T, r *deletingReplica) (*models.User, string) {
	t.Helper()
	ctx := context.Background()
	u := &models.User{Email: "ada@example.com"}
	require.NoError(t, r.Store.CreateUser(ctx, u))
	require.NoError(t, r.Store.CreateAccount(ctx, &models.Account{UserID: u.ID, ProviderID: models.ProviderCredential, AccountID: u.ID}))
	_, raw, err := r.SessionManager.Create(ctx, u.ID, core.SessionMeta{State: models.SessionActive})
	require.NoError(t, err)
	_, err = r.SessionManager.Validate(ctx, raw)
	require.NoError(t, err)
	return u, raw
}

// Under FailClosed, the default, a replica that can't reach the session cache
// refuses to delete a user with sessions, and changes nothing. Once the user
// is gone, nothing could end the copies in the cache. The same call to a
// replica that reaches the cache then deletes the user, and the token works
// nowhere. See ADR-0023.
func TestDeleteUserWhileTheCacheIsUnreachable(t *testing.T) {
	ctx := context.Background()
	for _, versioned := range []bool{true, false} {
		t.Run(cacheKind(versioned), func(t *testing.T) {
			healthy, cutOff, _ := deletingReplicas(t, versioned, core.SessionConfig{ExpiresIn: time.Hour})
			u, raw := userWithCachedSession(t, healthy)
			before, err := healthy.Store.FindUserByID(ctx, u.ID)
			require.NoError(t, err)

			err = cutOff.Store.DeleteUser(ctx, u.ID)
			require.True(t, errs.IsCode(err, errs.CodeServerBusy), "the deletion reports the cache it couldn't clear: %v", err)
			assert.ErrorIs(t, err, errUnreachable, "with its cause")

			after, err := healthy.Store.FindUserByID(ctx, u.ID)
			require.NoError(t, err, "the user is still there")
			assert.Equal(t, before, after)
			sessions, err := healthy.Store.ListSessionsForUser(ctx, u.ID)
			require.NoError(t, err)
			require.Len(t, sessions, 1)
			assert.Equal(t, models.SessionActive, sessions[0].State)
			assert.Empty(t, sessions[0].RevokedReason)
			accounts, err := healthy.Store.ListAccountsForUser(ctx, u.ID)
			require.NoError(t, err)
			assert.Len(t, accounts, 1)
			for name, r := range map[string]*deletingReplica{"healthy": healthy, "cutOff": cutOff} {
				_, err := r.SessionManager.Validate(ctx, raw)
				assert.NoError(t, err, "the session still works on %s", name)
			}
			assert.Zero(t, cutOff.deleted, "data.user.deleted")
			assert.Zero(t, cutOff.ended, "auth.session.afterRevoke")
			assert.Empty(t, cutOff.rec.Audit.OfType(telemetry.AuditUserDeleted))

			require.NoError(t, healthy.Store.DeleteUser(ctx, u.ID))
			for name, r := range map[string]*deletingReplica{"healthy": healthy, "cutOff": cutOff} {
				_, err := r.SessionManager.Validate(ctx, raw)
				assert.True(t, errs.IsNotFound(err), "the deleted user's token on %s: %v", name, err)
			}
			assert.Equal(t, 1, healthy.deleted)
			assert.Equal(t, 1, healthy.ended)
		})
	}
}

// Under FailOpen, the same deletion succeeds. The copy it leaves in the cache
// validates the session on the other replica until the copy expires.
func TestDeleteUserUnderFailOpenLeavesTheCopyForTheCap(t *testing.T) {
	ctx := context.Background()
	for versioned, ttl := range map[bool]time.Duration{true: core.DefaultVersionedCacheTTL, false: core.DefaultUnversionedCacheTTL} {
		t.Run(cacheKind(versioned), func(t *testing.T) {
			healthy, cutOff, mem := deletingReplicas(t, versioned, core.SessionConfig{ExpiresIn: time.Hour, CacheFailureMode: core.FailOpen})
			u, raw := userWithCachedSession(t, healthy)
			cutOff.rec.Logger.Reset()

			require.NoError(t, cutOff.Store.DeleteUser(ctx, u.ID))
			_, err := cutOff.Store.FindUserByID(ctx, u.ID)
			assert.True(t, errs.IsNotFound(err), "%v", err)
			assert.Equal(t, 1, cutOff.deleted)
			assert.NotEmpty(t, cutOff.rec.Logger.At(slog.LevelWarn), "the failure is logged")

			copied, err := healthy.SessionManager.Validate(ctx, raw)
			require.NoError(t, err, "the copy still validates the session")
			assert.Equal(t, ttl, mem.ttl(copied.LookupHash), "until the cap runs out")
		})
	}
}

// While the cache is down, a user without a session can still be deleted. So
// can one whose sessions have all expired, because a lookup refuses their
// copies.
func TestDeleteUserWithoutALiveSessionWhileTheCacheIsUnreachable(t *testing.T) {
	ctx := context.Background()
	_, cutOff, _ := deletingReplicas(t, true, core.SessionConfig{ExpiresIn: time.Hour, PendingExpiresIn: 50 * time.Millisecond})
	for _, email := range []string{"none@example.com", "expired@example.com"} {
		u := &models.User{Email: email}
		require.NoError(t, cutOff.Store.CreateUser(ctx, u))
		if email == "expired@example.com" {
			_, _, err := cutOff.SessionManager.Create(ctx, u.ID, core.SessionMeta{State: models.SessionPending})
			require.NoError(t, err)
			time.Sleep(60 * time.Millisecond)
		}
		assert.NoError(t, cutOff.Store.DeleteUser(ctx, u.ID), email)
	}
}

// A revoked session that has not expired stops the deletion, as an active one
// does. Its revoke may have failed to reach the cache, and left the active copy
// there.
func TestDeleteUserClearsTheCopyThatAFailedRevokeLeft(t *testing.T) {
	ctx := context.Background()
	healthy, cutOff, _ := deletingReplicas(t, true, core.SessionConfig{ExpiresIn: time.Hour})
	u, raw := userWithCachedSession(t, healthy)
	require.True(t, errs.IsCode(cutOff.SessionManager.RevokeAllForUser(ctx, u.ID, "admin", ""), errs.CodeServerBusy))
	_, err := healthy.SessionManager.Validate(ctx, raw)
	require.NoError(t, err, "the revoke left the active copy")

	assert.True(t, errs.IsCode(cutOff.Store.DeleteUser(ctx, u.ID), errs.CodeServerBusy))
	require.NoError(t, healthy.Store.DeleteUser(ctx, u.ID))
	_, err = healthy.SessionManager.Validate(ctx, raw)
	assert.True(t, errs.IsNotFound(err), "%v", err)
}
