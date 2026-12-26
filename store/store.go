// Package store is behemoth's data layer above the raw database adapters:
// typed operations on behemoth's own models, with ids, timestamps and data
// hooks handled in one place. Plugins read and write behemoth's tables
// through it (AuthContext.Store). For their own tables they use the adapter
// directly: AuthContext.DB, or Store.DB inside a transaction or a data hook.
//
// It must not import github.com/go-behemoth/behemoth/core: core imports store
// (AuthContext holds a *Store). Anything store needs from above — today, the
// hook dispatcher — it declares as its own small interface (Hooks), and Boot
// supplies the implementation. Contracts that sit below it, such as those of
// crypto and schema, it uses directly.
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/utils"
)

// Hooks are the data-level (Tier 1) hooks the store fires around writes.
// Boot implements them on top of the hook Dispatcher; store only knows tables
// and rows, never hook points or hook contexts.
//
// A write to a table that fires hooks runs in one database transaction with
// its before and after hooks. Each method receives tx, the Store bound to that
// transaction: what a hook writes through tx commits or rolls back with the
// row. A hook's writes through any other Store, to a key-value storage or to
// an outside system are not undone by a rollback.
type Hooks interface {
	// Fires reports whether writes to table fire hooks. The store opens a
	// transaction around a write only when it does, so tables without hooks
	// (sessions, tokens, rate-limit counters) keep writing directly.
	Fires(table string) bool

	// Begin is called once per write to a table that fires hooks, inside
	// the write's transaction and before its Before call. The context it
	// returns is the one the write and its Before and After calls run with,
	// so an implementation can tie the calls of one write together. It
	// should be derived from ctx: on MongoDB ctx carries the transaction.
	// When the database retries the transaction, Begin runs again.
	Begin(ctx context.Context, table string) context.Context

	// BeforeCreate may inspect and rewrite the row about to be inserted into
	// table (canonical column names), or abort the write by returning an error.
	BeforeCreate(ctx context.Context, tx *Store, table string, row behemoth.M) (behemoth.M, error)
	// AfterCreate runs once the row is inserted, before the transaction
	// commits. The row can still be rolled back: by AfterCreate's own error,
	// which fails the create, or by a later write in a transaction the caller
	// opened.
	AfterCreate(ctx context.Context, tx *Store, table string, created behemoth.Model) error

	// BeforeUpdate may inspect and rewrite the changes (canonical column
	// names, only the columns being changed) about to be applied to the row
	// of table whose primary key is id, or abort the write. id is not part of
	// changes: a hook can't redirect an update to another row.
	BeforeUpdate(ctx context.Context, tx *Store, table string, id any, changes behemoth.M) (behemoth.M, error)
	// AfterUpdate runs once the update is applied, before the transaction
	// commits, with the stored row. Its error fails the update and rolls it
	// back.
	AfterUpdate(ctx context.Context, tx *Store, table string, updated behemoth.Model) error

	// BeforeDelete runs before row is deleted from table and before any row
	// that goes with it is. It may abort the delete by returning an error; it
	// can't change what is deleted. What it deletes through tx (rows of other
	// tables that reference row) goes in the same transaction.
	//
	// Unlike the create and update calls, the delete calls are made whether
	// or not Fires reports true for the table: a delete always runs in a
	// transaction, because it removes rows of several tables.
	BeforeDelete(ctx context.Context, tx *Store, table string, row behemoth.Model) error
	// AfterDelete runs once row and the rows deleted with it are gone, before
	// the transaction commits. Its error fails the delete and rolls it back.
	// sessions are the session rows that were deleted with a user, revoked
	// ones included; the store can't reach the session cache or the session
	// hook points, so the implementation is told which sessions ended. Their
	// State is the one they had. Their RevokedReason is not: DeleteUser
	// overwrites it to lock the rows.
	AfterDelete(ctx context.Context, tx *Store, table string, deleted behemoth.Model, sessions []*models.Session) error

	// There is no "committed" call. An implementation that wants to act once
	// the write is durable queues a callback from AfterCreate or AfterUpdate
	// with tx.AfterCommit: it runs when the outermost transaction the write
	// belongs to has committed, and is dropped when it rolls back.
}

// Store is the single implementation of behemoth's data layer.
type Store struct {
	db        behemoth.Database
	hooks     Hooks
	schema    behemoth.SchemaResolver // which columns each table has, contributions included
	encryptor crypto.Encryptor        // seals at-rest secrets; see WithEncryptor
	// sealPurposes are the purposes Seal accepts; nil accepts any. See
	// WithSealPurposes.
	sealPurposes map[string]bool
	newID        func() string
	now          func() time.Time
	tel          *telemetry.Telemetry // set by WithTelemetry; New wraps db with it
	inTx         bool                 // db is a transaction; see Transaction
	// commit collects the callbacks to run once the transaction s is bound
	// to has committed. nil on a Store that is not bound to one.
	commit *commitQueue
}

// commitQueue holds the after-commit callbacks of one transaction attempt,
// in the order they were added.
type commitQueue struct {
	fns []func(ctx context.Context)
}

// Option configures a Store.
type Option func(*Store)

// WithHooks fires h around writes. Without it, no data hooks run and no write
// opens a transaction of its own.
func WithHooks(h Hooks) Option { return func(s *Store) { s.hooks = h } }

// WithSchema tells the store which columns each table has — the resolver
// built from the frozen schema registry, so columns other declarers
// contributed (ExtendColumn) can be written and updated. Without it, only a
// model's own columns are accepted.
func WithSchema(r behemoth.SchemaResolver) Option { return func(s *Store) { s.schema = r } }

// WithClock replaces the timestamp source, for tests.
func WithClock(now func() time.Time) Option { return func(s *Store) { s.now = now } }

// Now returns the store's time: the clock its timestamps come from. A
// manager that compares against a timestamp the store wrote uses it, so that
// a test clock (WithClock) governs both.
func (s *Store) Now() time.Time { return s.now() }

// notAfterNow returns t in UTC, or Now when t is later. A purge takes its
// cutoff through it: a cutoff in the future would remove live rows, and
// SQLite compares the times it stores as text, which are in UTC.
func (s *Store) notAfterNow(t time.Time) time.Time {
	if now := s.now(); t.After(now) {
		return now
	}
	return t.UTC()
}

// WithIDs replaces the id generator, for tests.
func WithIDs(newID func() string) Option { return func(s *Store) { s.newID = newID } }

func New(db behemoth.Database, opts ...Option) *Store {
	s := &Store{
		db:     db,
		hooks:  noHooks{},
		schema: behemoth.IdentityResolver{},
		newID:  utils.GenerateUUID,
		now:    func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		opt(s)
	}
	s.db = instrumented(s.db, s.tel)
	return s
}

type noHooks struct{}

func (noHooks) Fires(string) bool                                   { return false }
func (noHooks) Begin(ctx context.Context, _ string) context.Context { return ctx }
func (noHooks) BeforeCreate(_ context.Context, _ *Store, _ string, row behemoth.M) (behemoth.M, error) {
	return row, nil
}
func (noHooks) AfterCreate(context.Context, *Store, string, behemoth.Model) error { return nil }
func (noHooks) BeforeUpdate(_ context.Context, _ *Store, _ string, _ any, changes behemoth.M) (behemoth.M, error) {
	return changes, nil
}
func (noHooks) AfterUpdate(context.Context, *Store, string, behemoth.Model) error  { return nil }
func (noHooks) BeforeDelete(context.Context, *Store, string, behemoth.Model) error { return nil }
func (noHooks) AfterDelete(context.Context, *Store, string, behemoth.Model, []*models.Session) error {
	return nil
}

// DB returns the database adapter the Store writes through. On a Store bound
// to a transaction (the tx Transaction hands to fn, or HookContext.Tx in a
// data hook) it is the adapter bound to that transaction, so what a caller
// writes through it commits or rolls back with the Store's own writes.
//
// It exists for tables the Store has no operations for: a plugin's or the
// application's own. By convention, writes to behemoth's tables (users,
// accounts, sessions, tokens) go through the Store's methods, and sessions
// and tokens through their managers. Nothing enforces this. The adapter
// writes the row and skips everything those add: data hooks, ids and
// timestamps, email normalization, the column check, and the sealing of
// account tokens, which then land in plaintext. docs/api/core-tables.md
// lists the skipped steps per table for a caller that decides to write
// directly.
//
// Use the adapter with the context that came with the Store (fn's ctx,
// HookContext.Ctx): on MongoDB the transaction travels in the context. Don't
// keep a transaction-bound adapter after fn or the hook returns.
func (s *Store) DB() behemoth.Database { return s.db }

// Transaction runs fn with a Store bound to one database transaction: every
// write fn makes through tx commits or rolls back together. fn's error rolls
// the transaction back and is returned as-is.
//
// Called on a Store that is already bound to a transaction, it runs fn in
// that same transaction: there are no nested transactions, and a helper that
// wants atomicity can call Transaction whether or not its caller already did.
//
// Data hooks fired by writes inside fn run inside the transaction too; see
// Hooks. Callbacks added with AfterCommit, among them the ones the data hooks
// queue for their after-commit points, run after the transaction has
// committed and before Transaction returns. A callback that panics is logged
// and the next one runs: the write is committed, so Transaction returns nil.
func (s *Store) Transaction(ctx context.Context, fn func(ctx context.Context, tx *Store) error) error {
	if s.inTx {
		return fn(ctx, s)
	}
	// The database may run the callback more than once (MongoDB retries a
	// transaction on a transient error), so each attempt gets a queue of its
	// own and only the one that committed is run.
	var committed *commitQueue
	err := s.db.Transaction(ctx, func(txCtx context.Context, db behemoth.Database) (any, error) {
		queue := &commitQueue{}
		tx := *s
		tx.db, tx.inTx, tx.commit = db, true, queue
		if err := fn(txCtx, &tx); err != nil {
			return nil, err
		}
		committed = queue
		return nil, nil
	})
	if err != nil {
		return err
	}
	// ctx, not the callback's context: on MongoDB that one carries a session
	// that has ended.
	for _, run := range committed.fns {
		s.runCommitted(ctx, run)
	}
	return nil
}

// runCommitted calls one after-commit callback and recovers its panic. The
// write the callback belongs to is durable by then, so a panic must not reach
// the caller of Transaction as if the write had failed, or keep the callbacks
// queued behind it from running. It is logged at Error when the Store was
// given a Telemetry.
//
// Callbacks run in the caller's goroutine. Running them elsewhere (an
// executor supplied by the application) and a durable queue (an outbox) are
// not built. docs/internal/models/data_hook_transactions.md has the
// reasons.
func (s *Store) runCommitted(ctx context.Context, fn func(ctx context.Context)) {
	defer func() {
		r := recover()
		if r == nil || s.tel == nil {
			return
		}
		err := errs.NewInternalError("Store.AfterCommit", fmt.Errorf("panic in an after-commit callback: %v", r))
		telemetry.Named(s.tel.Logger, "store").Error(ctx, "after-commit callback panicked", telemetry.ErrorFields(err))
	}()
	fn(ctx)
}

// AfterCommit runs fn once the transaction s is bound to has committed. On a
// Store that is not bound to a transaction there is nothing to wait for, and
// fn runs at once with ctx.
//
// Inside a transaction, fn is queued. A transaction that fn's caller joined
// (Transaction called on a bound Store, as sign-up does around the user and
// its account) is one transaction: fn waits for the outermost one. If it
// rolls back, fn is dropped. Queued callbacks run in the order they were
// added, in the goroutine that called Transaction, before it returns. They
// get the context Transaction was called with, not ctx, and the root Store
// is what they should write through: the transaction is over.
//
// fn has no error to return, and a panic in it is recovered and logged in
// both cases. It does not reach the caller or stop later callbacks.
//
// It is best effort. The queue is in memory, so a process that stops after
// the commit and before fn has run never runs it. Work that must not be lost
// needs a row written inside the transaction (an outbox) and a worker that
// reads it.
func (s *Store) AfterCommit(ctx context.Context, fn func(ctx context.Context)) {
	if s.commit == nil {
		s.runCommitted(ctx, fn)
		return
	}
	s.commit.fns = append(s.commit.fns, fn)
}
