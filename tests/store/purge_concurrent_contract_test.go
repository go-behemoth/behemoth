package store_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	concurrentPurgeRounds = 30 // each round writes old rows, then races the purges over them
	concurrentPurgeRows   = 40 // the old rows of each table in a round
	concurrentPurges      = 4  // the replicas that purge at the same moment
	concurrentWriters     = 3  // the requests that write live rows meanwhile
	// concurrentWriteSets bounds the sets of live rows a writer adds in a
	// round. SQLite has one writer at a time and no fair queue for it, so
	// writers that never stop can hold a purge up past the busy timeout.
	concurrentWriteSets = 10
)

// concurrentPurgesContract runs several purges over the same rows at the
// same moment, as replicas that each run one on a timer do, while other
// goroutines write rows that are still in use. Every purge and every write
// succeeds, no old row is left, and no live row is lost. On MySQL and SQL
// Server the purges deadlock with each other and with the writes, and the
// statement that loses runs again.
func concurrentPurgesContract(t *testing.T, name string, db behemoth.Database, resolver behemoth.SchemaResolver) {
	ctx := context.Background()
	counted := &deadlockDB{Database: db}
	st := store.New(counted, store.WithSchema(resolver))
	now := st.Now()
	old, live := now.Add(-2*time.Hour), now.Add(time.Hour)
	cutoff := now.Add(-time.Hour)
	past := store.New(db, store.WithSchema(resolver), store.WithClock(func() time.Time { return old }))
	const codeKind models.CodeKind = "contract.purges"

	// write adds a row named name to each table Purge covers.
	write := func(ctx context.Context, s *store.Store, name string, expires time.Time) error {
		steps := []struct {
			table string
			run   func() error
		}{
			{models.SessionTable, func() error {
				return s.CreateSession(ctx, &models.Session{UserID: "u-" + name, LookupHash: name, TokenHash: "h", KeyVersion: 1, State: models.SessionActive, ExpiresAt: expires, LastActiveAt: s.Now(), FreshAt: s.Now()})
			}},
			{models.TokenTable, func() error {
				return s.CreateToken(ctx, &models.Token{Kind: kindReset, Subject: name, LookupHash: name, TokenHash: "h", KeyVersion: 1, ExpiresAt: expires})
			}},
			{models.AuditLogTable, func() error {
				return s.RecordAuditEvent(ctx, telemetry.AuditEvent{Type: "contract.purges", Outcome: telemetry.OutcomeSuccess, ActorType: telemetry.ActorSystem, RequestID: name, Timestamp: s.Now()})
			}},
			{models.RateLimitTable, func() error {
				_, _, err := s.IncrementRateLimit(ctx, name, time.Hour)
				return err
			}},
			{models.VerificationCodeTable, func() error {
				return s.ReplaceVerificationCode(ctx, &models.VerificationCode{Kind: codeKind, Subject: name, CodeHash: "h", AttemptsLeft: 1, ExpiresAt: expires})
			}},
			{models.ReservedValueTable, func() error {
				return s.ReserveValue(ctx, models.UserEmail, name+"@example.com", "u-"+name, expires)
			}},
		}
		for _, step := range steps {
			if err := step.run(); err != nil {
				return fmt.Errorf("write %s: %w", step.table, err)
			}
		}
		return nil
	}

	// reuse writes over the old rows named name, as a request does: it starts
	// a new window on a counter, asks for another code, and reserves a value
	// again.
	reuse := func(name string) error {
		if _, _, err := st.IncrementRateLimit(ctx, name, time.Hour); err != nil {
			return fmt.Errorf("reuse %s: %w", models.RateLimitTable, err)
		}
		if err := st.ReplaceVerificationCode(ctx, &models.VerificationCode{Kind: codeKind, Subject: name, CodeHash: "h", AttemptsLeft: 1, ExpiresAt: live}); err != nil {
			return fmt.Errorf("reuse %s: %w", models.VerificationCodeTable, err)
		}
		if err := st.ReserveValue(ctx, models.UserEmail, name+"@example.com", "u-"+name, live); err != nil {
			return fmt.Errorf("reuse %s: %w", models.ReservedValueTable, err)
		}
		return nil
	}

	var mu sync.Mutex
	failed := map[string]int{} // each error's text, and how often it came
	note := func(err error) {
		if err != nil {
			mu.Lock()
			defer mu.Unlock()
			failed[err.Error()]++
		}
	}
	var written []string // the live rows
	rounds := concurrentPurgeRounds
	if strings.HasSuffix(name, "sqlite") {
		rounds = 5 // writes take turns there, so more rounds only take longer
	}
	for round := range rounds {
		// In one transaction, which leaves the time for more rounds.
		require.NoError(t, past.Transaction(ctx, func(ctx context.Context, tx *store.Store) error {
			for i := range concurrentPurgeRows {
				if err := write(ctx, tx, fmt.Sprintf("old-%d-%d", round, i), old); err != nil {
					return err
				}
			}
			return nil
		}))

		start, purged := make(chan struct{}), make(chan struct{})
		var purges, writers sync.WaitGroup
		for range concurrentPurges {
			purges.Go(func() {
				<-start
				note(st.Purge(ctx, store.PurgeOptions{SessionsBefore: cutoff, TokensBefore: cutoff, AuditEventsBefore: cutoff}))
			})
		}
		for w := range concurrentWriters {
			writers.Go(func() {
				<-start
				for i := range concurrentWriteSets {
					name := fmt.Sprintf("live-%d-%d-%d", round, w, i)
					if err := write(ctx, st, name, live); err != nil {
						note(err)
					} else {
						mu.Lock()
						written = append(written, name)
						mu.Unlock()
					}
					// A request can also write a row that the purges are about
					// to delete.
					note(reuse(fmt.Sprintf("old-%d-%d", round, (w+i*concurrentWriters)%concurrentPurgeRows)))
					select {
					case <-purged:
						return
					default:
					}
				}
			})
		}
		close(start)
		purges.Wait()
		close(purged)
		writers.Wait()
	}
	t.Logf("%d deletes lost a deadlock, of the purges and of the code replacements", counted.seen.Load())
	assert.Empty(t, failed, "a purge or a write failed, of %d purges and %d sets of live rows", rounds*concurrentPurges, len(written))

	count := func(m behemoth.Model, conds ...clause.Condition) int64 {
		n, err := db.Count(ctx, m, clause.Expression{Conditions: conds, Logic: clause.OpAnd})
		require.NoError(t, err)
		return n
	}
	names, emails := make([]any, len(written)), make([]any, len(written))
	for i, name := range written {
		names[i], emails[i] = name, name+"@example.com"
	}
	for _, c := range []struct {
		table      string
		model      behemoth.Model
		time, name string
		written    []any
	}{
		{models.SessionTable, &models.Session{}, models.SessionExpiresAt, models.SessionLookupHash, names},
		{models.TokenTable, &models.Token{}, models.TokenExpiresAt, models.TokenLookupHash, names},
		{models.AuditLogTable, &models.AuditLog{}, models.AuditLogCreatedAt, models.AuditLogRequestID, names},
		{models.RateLimitTable, &models.RateLimit{}, models.RateLimitExpiresAt, models.RateLimitKey, names},
		{models.VerificationCodeTable, &models.VerificationCode{}, models.VerificationCodeExpiresAt, models.VerificationCodeSubject, names},
		{models.ReservedValueTable, &models.ReservedValue{}, models.ReservedValueExpiresAt, models.ReservedValueValue, emails},
	} {
		assert.Zero(t, count(c.model, clause.Condition{Field: c.time, Operator: clause.OpLessThan, Value: cutoff}), "old rows left in %s", c.table)
		var kept int64
		for _, name := range c.written {
			kept += count(c.model, clause.Condition{Field: c.name, Operator: clause.OpEqual, Value: name})
		}
		assert.EqualValues(t, len(written), kept, "live rows kept in %s", c.table)
	}
}

// deadlockDB counts the deletes that lost a deadlock. fail, when set, makes
// that many deletes lose one without reaching the database, after the first
// skip deletes.
//
// lose does the same for the statements of other kinds: the next statement
// named in it ("find", "create", "update") loses one deadlock.
type deadlockDB struct {
	behemoth.Database
	lose                    map[string]bool
	skip, fail, calls, seen atomic.Int64
}

func (d *deadlockDB) DeleteMany(ctx context.Context, m behemoth.Model, expr clause.Expression) error {
	d.calls.Add(1)
	err := func() error {
		if d.skip.Add(-1) < 0 && d.fail.Add(-1) >= 0 {
			return errs.NewDeadlock("DeleteMany", errors.New("deadlock found"))
		}
		return d.Database.DeleteMany(ctx, m, expr)
	}()
	if errs.IsDeadlock(err) {
		d.seen.Add(1)
	}
	return err
}

func (d *deadlockDB) Transaction(ctx context.Context, fn behemoth.TransactionFunc) error {
	return d.Database.Transaction(ctx, func(ctx context.Context, tx behemoth.Database) (any, error) {
		inner := &deadlockDB{Database: tx}
		inner.fail.Store(d.fail.Load())
		defer func() { d.calls.Add(inner.calls.Load()) }()
		return fn(ctx, inner)
	})
}

// A purge runs a delete that lost a deadlock again, up to three times, and
// then returns the error. It runs no other failed delete again, and none
// inside a transaction, which the deadlock has ended.
func TestPurgeRetriesAfterADeadlock(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T, deadlocks int64) (*deadlockDB, *store.Store, *models.Session) {
		db := &deadlockDB{Database: sessionsTokensDB(t)}
		db.fail.Store(deadlocks)
		st := store.New(db)
		past := st.Now().Add(-time.Hour)
		sess := &models.Session{UserID: "u1", LookupHash: "l", TokenHash: "h", KeyVersion: 1, State: models.SessionActive, ExpiresAt: past, LastActiveAt: past, FreshAt: past}
		require.NoError(t, st.CreateSession(ctx, sess))
		return db, st, sess
	}

	t.Run("a delete that loses three times", func(t *testing.T) {
		db, st, sess := setup(t, 3)
		require.NoError(t, st.PurgeExpiredSessions(ctx, st.Now()))
		assert.EqualValues(t, 4, db.calls.Load())
		_, err := st.FindSessionByID(ctx, sess.ID)
		assert.True(t, errs.IsNotFound(err), "the session was purged: %v", err)
	})
	t.Run("one that always loses", func(t *testing.T) {
		db, st, _ := setup(t, 100)
		assert.True(t, errs.IsDeadlock(st.PurgeExpiredSessions(ctx, st.Now())))
		assert.EqualValues(t, 4, db.calls.Load())
	})
	t.Run("the second delete of the tokens", func(t *testing.T) {
		db, st, _ := setup(t, 1)
		db.skip.Store(1)
		require.NoError(t, st.PurgeExpiredTokens(ctx, st.Now()))
		assert.EqualValues(t, 3, db.calls.Load(), "two deletes, and the second one again")
	})
	t.Run("inside a transaction", func(t *testing.T) {
		db, st, _ := setup(t, 1)
		err := st.Transaction(ctx, func(ctx context.Context, tx *store.Store) error {
			return tx.PurgeExpiredSessions(ctx, tx.Now())
		})
		assert.True(t, errs.IsDeadlock(err), "the deadlock is returned: %v", err)
		assert.EqualValues(t, 1, db.calls.Load())
	})
	t.Run("another error", func(t *testing.T) {
		db, st, _ := setup(t, 0) // this database has no rate_limits table
		assert.Error(t, st.PurgeExpiredRateLimits(ctx))
		assert.EqualValues(t, 1, db.calls.Load())
	})
	t.Run("every purge", func(t *testing.T) {
		for table, purge := range map[string]func(*store.Store) error{
			models.SessionTable:          func(st *store.Store) error { return st.PurgeExpiredSessions(ctx, st.Now()) },
			models.TokenTable:            func(st *store.Store) error { return st.PurgeExpiredTokens(ctx, st.Now()) },
			models.AuditLogTable:         func(st *store.Store) error { return st.PurgeAuditEvents(ctx, st.Now()) },
			models.RateLimitTable:        func(st *store.Store) error { return st.PurgeExpiredRateLimits(ctx) },
			models.VerificationCodeTable: func(st *store.Store) error { return st.PurgeExpiredVerificationCodes(ctx) },
			models.ReservedValueTable:    func(st *store.Store) error { return st.PurgeExpiredReservedValues(ctx) },
		} {
			db, st, _ := setup(t, 100)
			assert.True(t, errs.IsDeadlock(purge(st)), table)
			assert.EqualValues(t, 4, db.calls.Load(), "%s is retried", table)
		}
	})
}

// deadlockContract makes two transactions each update a row and then the
// other's row. The database ends one of them, and its error is a deadlock
// through the adapter and the store. SQLite and MongoDB have none: SQLite
// has one writer at a time, and MongoDB refuses the second write at once.
func deadlockContract(t *testing.T, name string, st *store.Store) {
	if strings.HasSuffix(name, "sqlite") || name == "mongo" {
		t.Skip("no deadlock between two writes")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	ids := make([]string, 2)
	for i := range ids {
		u := &models.User{Email: fmt.Sprintf("deadlock-%d@example.com", i)}
		require.NoError(t, st.CreateUser(ctx, u))
		ids[i] = u.ID
	}

	var first, done sync.WaitGroup // first: both hold their own row
	first.Add(2)
	failures := make([]error, 2)
	for i := range 2 {
		done.Go(func() {
			failures[i] = st.Transaction(ctx, func(ctx context.Context, tx *store.Store) error {
				_, err := tx.UpdateUser(ctx, ids[i], behemoth.M{models.UserFirstname: fmt.Sprintf("own-%d", i)})
				first.Done()
				if err != nil {
					return err
				}
				first.Wait()
				_, err = tx.UpdateUser(ctx, ids[1-i], behemoth.M{models.UserFirstname: fmt.Sprintf("other-%d", i)})
				return err
			})
		})
	}
	done.Wait()
	if failures[0] == nil {
		failures[0], failures[1] = failures[1], failures[0]
	}
	require.Error(t, failures[0], "the database ended one of the transactions")
	assert.True(t, errs.IsDeadlock(failures[0]), "want a deadlock, got %v", failures[0])
	assert.NoError(t, failures[1], "and let the other commit")
}

func (d *deadlockDB) loses(op string) error {
	if !d.lose[op] {
		return nil
	}
	delete(d.lose, op)
	return errs.NewDeadlock(op, errors.New("deadlock found"))
}

func (d *deadlockDB) FindOne(ctx context.Context, m behemoth.Model, expr clause.Expression) (behemoth.Model, error) {
	if err := d.loses("find"); err != nil {
		return nil, err
	}
	return d.Database.FindOne(ctx, m, expr)
}

func (d *deadlockDB) Create(ctx context.Context, m behemoth.Model) error {
	if err := d.loses("create"); err != nil {
		return err
	}
	return d.Database.Create(ctx, m)
}

func (d *deadlockDB) UpdateOne(ctx context.Context, m behemoth.Model, expr clause.Expression, updates behemoth.M) error {
	if err := d.loses("update"); err != nil {
		return err
	}
	return d.Database.UpdateOne(ctx, m, expr, updates)
}

// The writes that can meet a purge on an expired row start again when one of
// their statements loses a deadlock, and return it inside a transaction. So
// does RecordSecretVersions, which several processes call at once.
func TestWritesOverOldRowsRetryAfterADeadlock(t *testing.T) {
	ctx := context.Background()
	tables, resolver := coreSchema(t)
	const codeKind models.CodeKind = "contract.purges"
	increment := func(st *store.Store) error {
		n, _, err := st.IncrementRateLimit(ctx, "k", time.Hour)
		if err == nil && n != 1 {
			return fmt.Errorf("counted %d in a new window", n)
		}
		return err
	}
	replace := func(st *store.Store) error {
		return st.ReplaceVerificationCode(ctx, &models.VerificationCode{Kind: codeKind, Subject: "u1", CodeHash: "h", AttemptsLeft: 1, ExpiresAt: st.Now().Add(time.Hour)})
	}
	reserve := func(st *store.Store) error {
		return st.ReserveValue(ctx, models.UserEmail, "ada@example.com", "u1", st.Now().Add(time.Hour))
	}
	record := func(st *store.Store, fingerprint string) error {
		rows, err := st.RecordSecretVersions(ctx, map[int]string{1: fingerprint})
		if err == nil && (len(rows) != 1 || rows[0].Fingerprint != fingerprint) {
			return fmt.Errorf("recorded %v", rows)
		}
		return err
	}
	for _, tc := range []struct {
		name, op string
		old      bool // an expired row is there
		write    func(*store.Store) error
	}{
		{"a counter", "find", true, increment},
		{"a counter", "update", true, increment},
		{"a counter", "create", false, increment},
		{"a code", "delete", true, replace},
		{"a code", "create", true, replace},
		{"a reservation", "find", true, reserve},
		{"a reservation", "update", true, reserve},
		{"a reservation", "create", false, reserve},
		{"a secret version", "create", false, func(st *store.Store) error { return record(st, "f1") }},
		{"a secret version", "update", false, func(st *store.Store) error {
			return errors.Join(record(st, ""), record(st, "f1")) // the second one adds the fingerprint
		}},
	} {
		t.Run(tc.name+" "+tc.op, func(t *testing.T) {
			db := &deadlockDB{Database: contractBackends()["sql/sqlite"](t, tables, resolver)}
			st := store.New(db, store.WithSchema(resolver))
			if tc.old {
				past := store.New(db, store.WithSchema(resolver), store.WithClock(func() time.Time { return time.Now().UTC().Add(-2 * time.Hour) }))
				require.NoError(t, tc.write(past))
			}
			arm := func(db *deadlockDB) {
				if tc.op == "delete" {
					db.fail.Store(1)
				} else {
					db.lose = map[string]bool{tc.op: true}
				}
			}

			err := st.Transaction(ctx, func(ctx context.Context, tx *store.Store) error {
				arm(tx.DB().(*deadlockDB))
				return tc.write(tx)
			})
			assert.True(t, errs.IsDeadlock(err), "inside a transaction the deadlock is returned: %v", err)

			arm(db)
			assert.NoError(t, tc.write(st))
			assert.Empty(t, db.lose, "the statement ran")
			assert.LessOrEqual(t, db.fail.Load(), int64(0), "the delete ran")
		})
	}
}
