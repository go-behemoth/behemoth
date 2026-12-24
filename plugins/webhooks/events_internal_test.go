package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/schema"
	"github.com/go-behemoth/behemoth/store"
)

// handlers is a core.HookRegistry that keeps the one handler of each point.
type handlers struct {
	core.HookRegistry
	after  map[core.HookPoint]core.AfterHookFunc
	failed map[core.HookPoint]core.FailedHookFunc
	opts   []*core.HookOptions
	err    error
}

func (h *handlers) OnAfter(point core.HookPoint, fn core.AfterHookFunc, opts *core.HookOptions) error {
	if h.after[point] != nil {
		return errors.New("a second handler on one point")
	}
	h.after[point], h.opts = fn, append(h.opts, opts)
	return h.err
}

func (h *handlers) OnFailed(point core.HookPoint, fn core.FailedHookFunc, opts *core.HookOptions) error {
	h.failed[point], h.opts = fn, append(h.opts, opts)
	return h.err
}

// Transaction runs fn on rows of its own, which it adds to db's when fn
// succeeds.
func (db *memoryOutbox) Transaction(ctx context.Context, fn behemoth.TransactionFunc) error {
	tx := &memoryOutbox{rows: map[string]outboxRow{}, fail: db.fail}
	if _, err := fn(ctx, tx); err != nil {
		return err
	}
	for id, row := range tx.rows {
		db.rows[id] = row
	}
	return nil
}

// eventful is a plugin with event targets, after Register and Init.
type eventful struct {
	*Plugin
	reg *handlers
	db  *memoryOutbox
}

func newEventful(t *testing.T, targets map[string][]core.HookPoint) *eventful {
	t.Helper()
	opts := Options{Events: map[string]EventTarget{}}
	for name, points := range targets {
		opts.Events[name] = EventTarget{URL: "https://" + name, Secret: secretSource(fixedSecret), Points: points}
	}
	e := &eventful{Plugin: New(opts), db: &memoryOutbox{rows: map[string]outboxRow{}},
		reg: &handlers{after: map[core.HookPoint]core.AfterHookFunc{}, failed: map[core.HookPoint]core.FailedHookFunc{}}}
	for _, point := range e.eventPoints() {
		phase := core.AfterHookPhase
		if point.point == hooks.HookSignInFailed {
			phase = core.FailedHookPhase
		}
		require.NoError(t, point.register(e.reg, phase))
	}
	require.NoError(t, e.Init(&core.AuthContext{Store: store.New(e.db), Public: schema.NewPublicView([]schema.Table{models.UserTableSchema()})}))
	return e
}

// waiting returns the points of the rows that wait for each target, and wakes
// the targets whose sender was woken.
func (e *eventful) waiting() (points map[string][]string, woken map[string]bool) {
	points, woken = map[string][]string{}, map[string]bool{}
	for _, row := range e.db.rows {
		points[row.Target] = append(points[row.Target], row.Point)
	}
	for _, s := range e.senders {
		select {
		case <-s.woken:
			woken[s.name] = true
		default:
		}
	}
	return points, woken
}

// Each point has one handler, whatever the number of its targets. The handler
// of a user event is inside the write's transaction, after every other one.
func TestEventHandlers(t *testing.T) {
	e := newEventful(t, map[string][]core.HookPoint{
		"billing": {hooks.HookUserCreated, hooks.HookUserUpdated, hooks.HookUserDeleted},
		"crm":     {hooks.HookUserCreated, hooks.HookSignInAfter, hooks.HookSignInFailed},
	})
	var after []core.HookPoint
	for point := range e.reg.after {
		after = append(after, point)
	}
	assert.ElementsMatch(t, []core.HookPoint{hooks.HookUserAfterCreate, hooks.HookUserAfterUpdate, hooks.HookUserAfterDelete, hooks.HookSignInAfter}, after)
	assert.Len(t, e.reg.failed, 1)
	assert.NotNil(t, e.reg.failed[hooks.HookSignInFailed])
	require.Len(t, e.reg.opts, 5)
	for _, opts := range e.reg.opts {
		assert.Equal(t, core.PriorityLowest, opts.Priority)
	}

	e.reg.err = errors.New("the catalog is frozen")
	for _, point := range e.eventPoints() {
		e.reg.after = map[core.HookPoint]core.AfterHookFunc{}
		assert.ErrorIs(t, point.register(e.reg, core.AfterHookPhase), e.reg.err)
	}
}

// The rows of a user event come with the write's transaction, and the senders
// wake up after it. A handler that can't write them fails the write.
func TestUserEventsShareTheTransaction(t *testing.T) {
	e := newEventful(t, map[string][]core.HookPoint{"billing": {hooks.HookUserCreated}, "crm": {hooks.HookUserCreated}, "other": {hooks.HookUserDeleted}})
	write := func(result any, then error) error {
		return e.store.Transaction(t.Context(), func(ctx context.Context, tx *store.Store) error {
			if err := e.reg.after[hooks.HookUserAfterCreate](&core.HookContext{Ctx: ctx, Tx: tx, Point: hooks.HookUserAfterCreate}, result); err != nil {
				return err
			}
			points, woken := e.waiting()
			assert.Empty(t, points, "nothing is visible before the commit")
			assert.Empty(t, woken)
			return then
		})
	}
	user := &models.User{ID: "u-1", Email: "ada@example.com"}

	later := errors.New("a later step")
	assert.ErrorIs(t, write(user, later), later)
	points, woken := e.waiting()
	assert.Empty(t, points)
	assert.Empty(t, woken)

	require.NoError(t, write(user, nil))
	points, woken = e.waiting()
	assert.Equal(t, map[string][]string{"billing": {"data.user.created"}, "crm": {"data.user.created"}}, points)
	assert.Equal(t, map[string]bool{"billing": true, "crm": true}, woken)
	for id, row := range e.db.rows {
		var body envelope
		require.NoError(t, json.Unmarshal([]byte(row.Body), &body))
		assert.Equal(t, "data.user.created", body.Type)
		assert.Equal(t, id, row.ID)
		assert.Zero(t, row.Attempts)
	}

	clear(e.db.rows)
	broken := errors.New("a write conflict")
	creates := 0
	e.db.fail = func(_ context.Context, statement string) error {
		if creates++; creates == 2 {
			return broken
		}
		return nil
	}
	err := write(user, nil)
	assert.True(t, err == broken, "MongoDB's driver has to get the error as it is: %v", err)
	assert.Equal(t, 2, creates, "it isn't tried again inside a transaction")
	points, woken = e.waiting()
	assert.Empty(t, points)
	assert.Empty(t, woken)
	e.db.fail = nil

	e.public = schema.NewPublicView(nil)
	assert.Error(t, write(user, nil), "a user without a public view")
}

// The rows of any other event are written after the operation, also when its
// context has ended. A row that can't be written costs one target its event.
func TestEventsAfterTheOperation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		both := []core.HookPoint{hooks.HookSessionAfterCreate, hooks.HookSignInFailed}
		e := newEventful(t, map[string][]core.HookPoint{"billing": both, "crm": both})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		hctx := &core.HookContext{Ctx: ctx, Values: behemoth.M{hooks.HookValueUserID: "u-1"}}
		fire := map[string]func() error{
			"auth.session.afterCreate": func() error { return e.reg.after[hooks.HookSessionAfterCreate](hctx, &models.Session{ID: "s-1"}) },
			"auth.signIn.failed":       func() error { return e.reg.failed[hooks.HookSignInFailed](hctx, core.FailureReason{Code: "locked"}) },
		}
		var statementErr error
		fails := func(int) error { return nil }
		creates := 0
		e.db.fail = func(ctx context.Context, _ string) error {
			statementErr = ctx.Err()
			creates++
			return fails(creates)
		}
		for point, run := range fire {
			creates = 0
			require.NoError(t, run())
			assert.NoError(t, statementErr, "the client that left doesn't end the write")
			points, woken := e.waiting()
			assert.Equal(t, map[string][]string{"billing": {point}, "crm": {point}}, points)
			assert.Equal(t, map[string]bool{"billing": true, "crm": true}, woken)
			clear(e.db.rows)

			creates = 0
			broken := errors.New("connection refused")
			fails = func(n int) error {
				if n == 1 {
					return broken
				}
				return nil
			}
			assert.ErrorIs(t, run(), broken)
			points, woken = e.waiting()
			assert.Equal(t, map[string][]string{"crm": {point}}, points)
			assert.Equal(t, map[string]bool{"crm": true}, woken)
			clear(e.db.rows)

			creates = 0
			fails = func(n int) error {
				if n < deadlockTries {
					return errs.NewDeadlock("test", errors.New("deadlock found"))
				}
				return nil
			}
			assert.NoError(t, run(), "a lost deadlock is tried again")
			points, _ = e.waiting()
			assert.Len(t, points, 2)
			clear(e.db.rows)
			fails = func(int) error { return nil }
		}

		e.db.fail = blocked("create", 1, time.Minute)
		start := time.Now()
		assert.ErrorIs(t, fire["auth.signIn.failed"](), context.DeadlineExceeded)
		assert.Equal(t, statementTimeout, time.Since(start))

		e.db.fail = nil
		clear(e.db.rows)
		assert.Error(t, e.reg.failed[hooks.HookSignInFailed](hctx, core.FailureReason{Metadata: behemoth.M{"x": make(chan int)}}))
		assert.Empty(t, e.db.rows)
	})
}

// A row is due at once, also in a database that stores milliseconds.
func TestEventIsDueAtOnce(t *testing.T) {
	e := newEventful(t, map[string][]core.HookPoint{"crm": {hooks.HookSignOutAfter}})
	now := time.Date(2026, 12, 24, 10, 0, 0, 999_999_999, time.UTC)
	e.store = store.New(e.db, store.WithClock(func() time.Time { return now }))
	require.NoError(t, e.reg.after[hooks.HookSignOutAfter](&core.HookContext{Ctx: t.Context()}, nil))
	rows, err := e.db.FindMany(t.Context(), nil, clause.Expression{Conditions: []clause.Condition{
		{Field: colNextAttemptAt, Operator: clause.OpLessEq, Value: now}}}, &behemoth.QueryOptions{Limit: 8})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, 999*time.Millisecond, rows[0].(*outboxRow).NextAttemptAt.Sub(now.Truncate(time.Second)))
}
