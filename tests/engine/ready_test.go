package engine_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	"github.com/go-behemoth/behemoth/tests/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests of Instance.Ready: what it reads, what makes it fail, and that it
// fails from the start of Close.

// readyKV is a key-value storage whose reads a test controls. It holds
// nothing: Get answers every key as missing, with a not-found error, or
// with an empty value when emptyForMissing is set. Once failWith holds an
// error, Get returns it.
type readyKV struct {
	emptyForMissing bool
	failWith        atomic.Pointer[error]
}

func (kv *readyKV) Get(context.Context, string) (string, error) {
	if err := kv.failWith.Load(); err != nil {
		return "", *err
	}
	if kv.emptyForMissing {
		return "", nil
	}
	return "", errs.NewKeyNotFound("readyKV.Get", nil)
}

func (kv *readyKV) Set(context.Context, string, string, int) error { return nil }
func (kv *readyKV) Delete(context.Context, string) error           { return nil }

// fail makes every later Get return err.
func (kv *readyKV) fail(err error) { kv.failWith.Store(&err) }

// slowFindDB is a Database whose FindOne, once armed, waits until its
// context ends, like a database that stops answering.
type slowFindDB struct {
	behemoth.Database
	armed atomic.Bool
}

func (d *slowFindDB) FindOne(ctx context.Context, m behemoth.Model, expr clause.Expression) (behemoth.Model, error) {
	if !d.armed.Load() {
		return d.Database.FindOne(ctx, m, expr)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(waitLimit): // only a failing test gets here
		return nil, errors.New("the read was never cut short")
	}
}

// readyInstance is an instance booted for a Ready test, with the SQLite
// database under it.
type readyInstance struct {
	*engine.Instance
	sqlDB *sql.DB
}

// bootForReady boots core over a new SQLite database, with kv as the
// key-value storage when it isn't nil. wrap, when it isn't nil, wraps the
// adapter Boot gets. The instance is closed when the test ends.
func bootForReady(t *testing.T, kv behemoth.KeyValueStorage, wrap func(behemoth.Database) behemoth.Database, cfg engine.BootConfig) readyInstance {
	t.Helper()
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	sqlDB, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "ready.db")+"?_foreign_keys=on")
	require.NoError(t, err)
	t.Cleanup(func() { sqlDB.Close() })
	testutils.MigrateApp(t, sqlDB, prepared)
	var db behemoth.Database = sqliteAdapter.NewSQLiteAdapter(sqlDB, prepared.Resolver)
	if wrap != nil {
		db = wrap(db)
	}
	cfg.Crypto.Secrets = crypto.StaticSecretSource{Secrets: map[int]string{1: testSecret}, Current: 1}
	if kv != nil {
		cfg.KV = kv
	}
	inst, err := testutils.Boot(t, t.Context(), prepared, db, cfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
		defer cancel()
		_ = inst.Close(ctx)
	})
	return readyInstance{Instance: inst, sqlDB: sqlDB}
}

// Ready returns nil while the database answers, and the key-value storage
// when there is one. A storage that answers a missing key with an empty
// value answers too.
func TestReadyWhileTheStorageAnswers(t *testing.T) {
	for name, kv := range map[string]behemoth.KeyValueStorage{
		"without a key-value storage":        nil,
		"with a storage that says not found": &readyKV{},
		"with a storage that returns empty":  &readyKV{emptyForMissing: true},
	} {
		t.Run(name, func(t *testing.T) {
			inst := bootForReady(t, kv, nil, engine.BootConfig{})
			assert.NoError(t, inst.Ready(withinLimit(t)))
		})
	}
}

// With the database closed, Ready fails and names the database.
func TestReadyFailsWithTheDatabaseClosed(t *testing.T) {
	inst := bootForReady(t, nil, nil, engine.BootConfig{})
	require.NoError(t, inst.sqlDB.Close())

	err := inst.Ready(withinLimit(t))
	require.Error(t, err)
	assert.ErrorContains(t, err, "database: ")
	assert.NotErrorIs(t, err, engine.ErrInstanceClosed)
}

// Ready reads a table, so a missing users table fails it, which a ping of
// the connection would not.
func TestReadyFailsWithoutTheUsersTable(t *testing.T) {
	inst := bootForReady(t, nil, nil, engine.BootConfig{})
	_, err := inst.sqlDB.Exec("PRAGMA foreign_keys = OFF; DROP TABLE users")
	require.NoError(t, err)

	err = inst.Ready(withinLimit(t))
	require.Error(t, err)
	assert.ErrorContains(t, err, "database: ")
}

// A key-value storage that fails is named. When the database fails too,
// both are.
func TestReadyNamesAKeyValueStorageThatFails(t *testing.T) {
	kv := &readyKV{}
	inst := bootForReady(t, kv, nil, engine.BootConfig{})
	kv.fail(errors.New("connection refused"))

	err := inst.Ready(withinLimit(t))
	require.Error(t, err)
	assert.ErrorContains(t, err, "key-value storage: connection refused")
	assert.NotContains(t, err.Error(), "database: ")

	require.NoError(t, inst.sqlDB.Close())
	err = inst.Ready(withinLimit(t))
	assert.ErrorContains(t, err, "key-value storage: connection refused")
	assert.ErrorContains(t, err, "database: ")
}

// The caller's context bounds Ready: a database that stops answering fails
// it at the deadline, named.
func TestReadyStopsAtTheCallersDeadline(t *testing.T) {
	var slow *slowFindDB
	inst := bootForReady(t, nil, func(db behemoth.Database) behemoth.Database {
		slow = &slowFindDB{Database: db}
		return slow
	}, engine.BootConfig{})
	slow.armed.Store(true)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	err := inst.Ready(ctx)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.ErrorContains(t, err, "database: ")
	assert.Less(t, time.Since(started), waitLimit)
}

// Ready returns ErrInstanceClosed from the start of Close, while Close
// still waits for the queued mail, and after it returns.
func TestReadyFailsFromTheStartOfClose(t *testing.T) {
	senders := newHeldSenders()
	var cfg engine.BootConfig
	senders.configure(&cfg)
	inst := bootForReady(t, nil, nil, cfg)
	t.Cleanup(senders.release)
	require.NoError(t, inst.Ready(withinLimit(t)))
	require.NoError(t, inst.Auth.Mailer.SendAsync(t.Context(), testMail))

	closed := make(chan error, 1)
	go func() { closed <- inst.Close(withinLimit(t)) }()
	require.Eventually(t, func() bool {
		return errors.Is(inst.Ready(withinLimit(t)), engine.ErrInstanceClosed)
	}, waitLimit, time.Millisecond, "Ready fails once Close has started")
	select {
	case <-closed:
		t.Fatal("Close returned while the mail was held")
	default:
	}

	senders.release()
	require.NoError(t, <-closed)
	assert.ErrorIs(t, inst.Ready(withinLimit(t)), engine.ErrInstanceClosed, "and after Close")
}
