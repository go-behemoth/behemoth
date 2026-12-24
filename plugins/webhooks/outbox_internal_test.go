package webhooks

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/schema"
	"github.com/go-behemoth/behemoth/webhook"
)

// The table and its row have the same columns, and a row survives a round
// trip through its map, with a next attempt and without one.
func TestOutboxRowMatchesItsTable(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	full := &outboxRow{ID: webhook.NewID(), Target: "crm", Point: "data.user.created", Body: `{"type":"data.user.created"}`,
		Attempts: 2, NextAttemptAt: &at, CreatedAt: at.Add(-time.Hour)}
	ended := *full
	ended.NextAttemptAt = nil
	for _, row := range []*outboxRow{full, &ended} {
		m, err := row.ToMap()
		require.NoError(t, err)
		var columns []string
		for _, c := range outboxTable().Columns {
			columns = append(columns, c.Name)
			assert.Equal(t, c.Nullable, c.Name == colNextAttemptAt, c.Name)
		}
		assert.ElementsMatch(t, columns, slices.Collect(maps.Keys(m)))

		got := row.New().(*outboxRow)
		got.NextAttemptAt = &at // what a reused row held before
		require.NoError(t, got.FromMap(m))
		assert.Equal(t, row, got)
	}
	m, err := ended.ToMap()
	require.NoError(t, err)
	assert.True(t, m[colNextAttemptAt] == nil, "NULL, and not a nil *time.Time")

	for _, attempts := range []any{2, int32(2), int64(2)} { // the widths that drivers return
		var got outboxRow
		require.NoError(t, got.FromMap(map[string]any{colAttempts: attempts}))
		assert.Equal(t, 2, got.Attempts)
	}
}

// refusing is a schema.Registry that refuses every table.
type refusing struct{ schema.Registry }

var errRefused = errors.New("refused")

func (refusing) Declare(behemoth.Model, schema.Table) error { return errRefused }

// The plugin declares its table with every option, and the id of a message
// fits its column.
func TestDeclareAddsTheOutbox(t *testing.T) {
	for _, opts := range []Options{{}, {Callouts: []Callout{{Point: "auth.signUp.before", URL: "https://hooks.example.com"}}}} {
		reg := schema.NewRegistry()
		require.NoError(t, New(opts).Declare(&core.PluginInitContext{Schemas: reg}))
		require.NoError(t, reg.Freeze())
		tables := reg.All()
		require.Len(t, tables, 1)
		assert.Equal(t, "webhook_outbox", tables[0].Name)
		assert.Equal(t, []schema.Index{{Name: "idx_webhook_outbox_target_next_attempt_at", Columns: []string{"target", "next_attempt_at"}}}, tables[0].Indexes)
		assert.Empty(t, tables[0].ForeignKeys, "the event of a deleted user outlives the user")
		for _, c := range tables[0].Columns {
			assert.False(t, c.Public, c.Name)
		}
		assert.Equal(t, colID, tables[0].Columns[0].Name)
		assert.LessOrEqual(t, len(webhook.NewID()), tables[0].Columns[0].Length)
	}
	assert.ErrorIs(t, New(Options{}).Declare(&core.PluginInitContext{Schemas: refusing{}}), errRefused)
}

// brokenDB is a database whose statements fail with err, the first failing
// times. works names a statement that doesn't, and isn't counted.
type brokenDB struct {
	behemoth.Database
	works          string
	err            error
	failing, calls int
}

func (db *brokenDB) fail(statement string) error {
	if statement == db.works {
		return nil
	}
	if db.calls++; db.calls <= db.failing {
		return db.err
	}
	return nil
}

func (db *brokenDB) FindMany(context.Context, behemoth.Model, clause.Expression, *behemoth.QueryOptions) ([]behemoth.Model, error) {
	if err := db.fail("find"); err != nil {
		return nil, err
	}
	return []behemoth.Model{&outboxRow{}}, nil
}

func (db *brokenDB) UpdateOne(context.Context, behemoth.Model, clause.Expression, behemoth.M) error {
	return db.fail("update")
}

func (db *brokenDB) Delete(context.Context, behemoth.Model) error { return db.fail("delete") }

// A statement that lost a deadlock runs again, and any other failure is
// returned at once. A row that couldn't be written stays as it was read. The
// contract test in tests/store covers what the statements do.
func TestOutboxStatementsThatFail(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	read := outboxRow{ID: "msg_1", Target: "crm", Attempts: 2, NextAttemptAt: &at}
	deadlock, broken := errs.NewDeadlock("test", errors.New("deadlock found")), errors.New("connection refused")
	later := at.Add(time.Hour)
	for name, run := range map[string]func(*outboxRow, behemoth.Database) (bool, error){
		"Due": func(r *outboxRow, db behemoth.Database) (bool, error) {
			rows, err := r.Due(t.Context(), db, at, 8)
			return len(rows) > 0, err
		},
		"Claim": func(r *outboxRow, db behemoth.Database) (bool, error) { return r.Claim(t.Context(), db, later) },
		"Reschedule": func(r *outboxRow, db behemoth.Database) (bool, error) {
			return r.Reschedule(t.Context(), db, &later)
		},
		"Delivered": func(r *outboxRow, db behemoth.Database) (bool, error) {
			err := r.Delivered(t.Context(), db)
			return err == nil, err
		},
		"DeleteOlder, the read": func(r *outboxRow, db behemoth.Database) (bool, error) {
			db.(*brokenDB).works = "delete"
			err := r.DeleteOlder(t.Context(), db, at)
			return err == nil, err
		},
		"DeleteOlder, the delete": func(r *outboxRow, db behemoth.Database) (bool, error) {
			db.(*brokenDB).works = "find"
			err := r.DeleteOlder(t.Context(), db, at)
			return err == nil, err
		},
	} {
		for _, tc := range []struct {
			err            error
			failing, calls int
			want           error
		}{
			{deadlock, deadlockTries - 1, deadlockTries, nil},
			{deadlock, deadlockTries, deadlockTries, deadlock},
			{broken, 1, 1, broken},
		} {
			row, db := read, &brokenDB{err: tc.err, failing: tc.failing}
			ok, err := run(&row, db)
			assert.Equal(t, tc.calls, db.calls, name)
			assert.Equal(t, tc.want == nil, ok, name)
			if tc.want != nil {
				assert.ErrorIs(t, err, tc.want, name)
				assert.Equal(t, read, row, name)
			} else {
				assert.NoError(t, err, name)
			}
		}
	}
}

// The clean-up goes on until no old row is left, however many there are.
func TestDeleteOlderReadsInBatches(t *testing.T) {
	db, reads := &memoryOutbox{rows: map[string]outboxRow{}}, 0
	db.fail = func(_ context.Context, statement string) error {
		if statement == "find" {
			reads++
		}
		return nil
	}
	cutoff := time.Now().Add(-time.Hour)
	for range 2*deleteBatch + 1 {
		db.add("crm", 0, func(r *outboxRow) { r.CreatedAt = cutoff.Add(-time.Second) })
	}
	young := db.add("crm", 0)
	require.NoError(t, (&outboxRow{}).DeleteOlder(t.Context(), db, cutoff))
	assert.Equal(t, 1, db.len())
	_, ok := db.row(young)
	assert.True(t, ok)
	assert.Equal(t, 3, reads)
}

// The clean-up waits after each delete for as long as the delete took, also
// from one batch to the next.
func TestDeleteOlderPauses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := &memoryOutbox{rows: map[string]outboxRow{}}
		durations := []time.Duration{time.Millisecond, 0, 40 * time.Millisecond, 3 * time.Second, 7 * time.Microsecond}
		deletes := 0
		var ended time.Time
		var took, busy time.Duration
		db.fail = func(_ context.Context, statement string) error {
			if statement != "delete" {
				return nil
			}
			if deletes > 0 {
				assert.Equal(t, took, time.Since(ended), "before delete %d", deletes+1)
			}
			took = durations[deletes%len(durations)]
			time.Sleep(took)
			deletes, busy, ended = deletes+1, busy+took, time.Now()
			return nil
		}
		cutoff := time.Now()
		for range deleteBatch + 7 {
			db.add("crm", 0, func(r *outboxRow) { r.CreatedAt = cutoff.Add(-time.Second) })
		}
		require.NoError(t, (&outboxRow{}).DeleteOlder(t.Context(), db, cutoff))
		assert.Equal(t, deleteBatch+7, deletes)
		assert.Zero(t, db.len())
		assert.Equal(t, 2*busy, time.Since(cutoff))
	})
}

// When a deadlock makes a delete run again, the wait is as long as all its
// tries together.
func TestDeleteOlderPausesAfterADeadlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db, began := &memoryOutbox{rows: map[string]outboxRow{}}, time.Now()
		var deletes []time.Duration
		db.fail = func(_ context.Context, statement string) error {
			if statement != "delete" {
				return nil
			}
			deletes = append(deletes, time.Since(began))
			time.Sleep(time.Second)
			if len(deletes) < 3 {
				return errs.NewDeadlock("test", errors.New("deadlock found"))
			}
			return nil
		}
		for range 2 {
			db.add("crm", 0, func(r *outboxRow) { r.CreatedAt = began.Add(-time.Second) })
		}
		require.NoError(t, (&outboxRow{}).DeleteOlder(t.Context(), db, began))
		assert.Equal(t, []time.Duration{0, time.Second, 2 * time.Second, 6 * time.Second}, deletes, "three tries, and a wait of three seconds")
	})
}

// When the context ends during a wait, DeleteOlder returns at once and deletes
// no other row.
func TestDeleteOlderStopsInAPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db, began := &memoryOutbox{rows: map[string]outboxRow{}}, time.Now()
		db.fail = func(_ context.Context, statement string) error {
			if statement == "delete" {
				time.Sleep(time.Minute)
			}
			return nil
		}
		for range 3 {
			db.add("crm", 0, func(r *outboxRow) { r.CreatedAt = began.Add(-time.Second) })
		}
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		assert.ErrorIs(t, (&outboxRow{}).DeleteOlder(ctx, db, began), context.DeadlineExceeded)
		assert.Equal(t, 90*time.Second, time.Since(began), "30 seconds into the wait")
		assert.Equal(t, 2, db.len())
	})
}
