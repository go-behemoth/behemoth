package store_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/plugins/webhooks"
	"github.com/go-behemoth/behemoth/schema"
	"github.com/go-behemoth/behemoth/webhook"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// outboxModel returns the plugin's model of webhook_outbox, filled with
// values, whose keys are the table's columns.
func outboxModel(t *testing.T, values map[string]any) behemoth.Model {
	t.Helper()
	reg := schema.NewRegistry()
	require.NoError(t, webhooks.New(webhooks.Options{}).Declare(&core.PluginInitContext{Schemas: reg}))
	model, ok := reg.LookupModel(webhooks.OutboxTable)
	require.True(t, ok)
	row := model.New()
	require.NoError(t, row.(interface{ FromMap(map[string]any) error }).FromMap(values))
	return row
}

// columnsOf returns the columns of a row, with its times in UTC.
func columnsOf(t *testing.T, row behemoth.Model) map[string]any {
	t.Helper()
	m, err := row.(interface {
		ToMap() (map[string]any, error)
	}).ToMap()
	require.NoError(t, err)
	for k, v := range m {
		if at, ok := v.(time.Time); ok {
			m[k] = at.UTC()
		}
	}
	return m
}

// webhookOutboxContract writes rows of webhook_outbox and reads them back:
// every column round-trips, a body keeps its bytes, and a row without a next
// attempt is never due.
func webhookOutboxContract(t *testing.T, db behemoth.Database) {
	ctx := context.Background()
	at := t0.Add(123 * time.Millisecond) // MongoDB, and Bun on SQL Server, store no finer time
	row := func(target string, next any) map[string]any {
		return map[string]any{
			"id": webhook.NewID(), "target": target, "point": "data.user.created", "body": `{"type":"data.user.created"}`,
			"attempts": 0, "next_attempt_at": next, "created_at": at,
		}
	}
	find := func(id any) behemoth.Model {
		t.Helper()
		found, err := db.FindOne(ctx, outboxModel(t, nil), clause.Expression{Conditions: []clause.Condition{{Field: "id", Operator: clause.OpEqual, Value: id}}})
		require.NoError(t, err)
		return found
	}

	// Longer than 64 KiB, where a text column of some databases ends. The
	// order of the keys and the spaces are what a json column could change.
	full := row("crm", at.Add(time.Minute))
	full["attempts"] = 3
	full["body"] = `{"z": 1.0, "a": "` + strings.Repeat("é✓", 40<<10) + `", "a b":  [ ]}`
	require.NoError(t, db.Create(ctx, outboxModel(t, full)))
	assert.Equal(t, full, columnsOf(t, find(full["id"])))
	assert.True(t, errs.IsDuplicateKey(db.Create(ctx, outboxModel(t, full))), "an id names one row")

	ended, due, later := row("crm", nil), row("crm", at), row("crm", at.Add(time.Millisecond))
	for _, r := range []map[string]any{ended, due, later, row("billing", at)} {
		require.NoError(t, db.Create(ctx, outboxModel(t, r)))
	}
	assert.Nil(t, columnsOf(t, find(ended["id"]))["next_attempt_at"])

	rows, err := db.FindMany(ctx, outboxModel(t, nil), clause.Expression{Conditions: []clause.Condition{
		{Field: "target", Operator: clause.OpEqual, Value: "crm"},
		{Field: "next_attempt_at", Operator: clause.OpLessEq, Value: at},
	}}, nil)
	require.NoError(t, err)
	require.Len(t, rows, 1, "the target's row whose time has come, and not the one without a time")
	assert.Equal(t, due, columnsOf(t, rows[0]))
}

// outboxClaims is what a sender does with a row of webhook_outbox.
type outboxClaims interface {
	behemoth.Model
	Due(ctx context.Context, db behemoth.Database, now time.Time, limit int) ([]behemoth.Model, error)
	Claim(ctx context.Context, db behemoth.Database, until time.Time) (bool, error)
	Reschedule(ctx context.Context, db behemoth.Database, next *time.Time) (bool, error)
}

// webhookOutboxClaimsContract runs several senders over the same rows. Each
// attempt at a row belongs to one of them, a row whose sender died is claimed
// again once its lease has ended, and a sender that comes back after its lease
// changes nothing.
func webhookOutboxClaimsContract(t *testing.T, db behemoth.Database) {
	ctx := context.Background()
	const (
		senders = 6
		rows    = 12
		lease   = time.Minute
	)
	create := func(t *testing.T, target string, next time.Time) string {
		t.Helper()
		id := webhook.NewID()
		require.NoError(t, db.Create(ctx, outboxModel(t, map[string]any{"id": id, "target": target, "point": "data.user.created",
			"body": "{}", "attempts": 0, "next_attempt_at": next, "created_at": t0})))
		return id
	}
	due := func(t *testing.T, target string, now time.Time, limit int) []outboxClaims {
		t.Helper()
		found, err := outboxModel(t, map[string]any{"target": target}).(outboxClaims).Due(ctx, db, now, limit)
		require.NoError(t, err)
		claims := make([]outboxClaims, len(found))
		for i, row := range found {
			claims[i] = row.(outboxClaims)
		}
		return claims
	}
	idsOf := func(claims []outboxClaims) []string {
		ids := make([]string, len(claims))
		for i, row := range claims {
			ids[i] = row.PrimaryKeyField().(string)
		}
		return ids
	}

	t.Run("one sender per attempt", func(t *testing.T) {
		var created []string
		for range rows {
			created = append(created, create(t, "raced", t0))
		}
		now := t0
		for attempt := 1; attempt <= 3; attempt++ {
			// Every sender reads the rows before the first one claims.
			read := make([][]outboxClaims, senders)
			for s := range senders {
				read[s] = due(t, "raced", now, rows+1)
				require.ElementsMatch(t, created, idsOf(read[s]), "attempt %d: due again, under the same ids", attempt)
			}
			var mu sync.Mutex
			won := map[string]int{}
			start := make(chan struct{})
			var wg sync.WaitGroup
			for s := range senders {
				wg.Go(func() {
					<-start
					for i := range rows {
						row := read[s][(i+s)%rows]
						ok, err := row.Claim(ctx, db, now.Add(lease))
						if assert.NoError(t, err) && ok {
							mu.Lock()
							won[row.PrimaryKeyField().(string)]++
							mu.Unlock()
							assert.EqualValues(t, attempt, columnsOf(t, row)["attempts"], "the claim counts the attempt")
						}
					}
				})
			}
			close(start)
			wg.Wait()
			require.Len(t, won, rows, "attempt %d: every row is claimed", attempt)
			for id, n := range won {
				assert.Equal(t, 1, n, "attempt %d: claims of %s", attempt, id)
			}

			// No sender reports back. The rows are due once the leases end.
			assert.Empty(t, due(t, "raced", now.Add(lease-time.Millisecond), rows))
			now = now.Add(lease)
		}
	})

	// Senders that poll while the others claim, as replicas do. On SQL Server
	// some of these statements deadlock, and run again.
	t.Run("while others poll", func(t *testing.T) {
		const polled = 24
		ctx, cancel := context.WithTimeout(ctx, time.Minute) // a row that stays due would be polled forever
		defer cancel()
		for i := range polled {
			create(t, "polled", t0.Add(time.Duration(i)*time.Millisecond))
		}
		now := t0.Add(time.Second)
		var mu sync.Mutex
		won := map[string]int{}
		failed := map[string]int{}
		var wg sync.WaitGroup
		for range senders {
			wg.Go(func() {
				for {
					found, err := outboxModel(t, map[string]any{"target": "polled"}).(outboxClaims).Due(ctx, db, now, 8)
					if err != nil {
						mu.Lock()
						failed["due: "+err.Error()]++
						mu.Unlock()
						return
					}
					if len(found) == 0 {
						return
					}
					for _, row := range found {
						ok, err := row.(outboxClaims).Claim(ctx, db, now.Add(lease))
						mu.Lock()
						if err != nil {
							failed["claim: "+err.Error()]++
						} else if ok {
							won[row.PrimaryKeyField().(string)]++
						}
						mu.Unlock()
					}
				}
			})
		}
		wg.Wait()
		assert.Empty(t, failed)
		assert.Len(t, won, polled)
		for id, n := range won {
			assert.Equal(t, 1, n, id)
		}
	})

	t.Run("a sender after its lease", func(t *testing.T) {
		id := create(t, "late", t0)
		late := due(t, "late", t0, 1)[0]
		ok, err := late.Claim(ctx, db, t0.Add(lease))
		require.NoError(t, err)
		require.True(t, ok)

		again := due(t, "late", t0.Add(lease), 1)[0]
		require.Equal(t, id, again.PrimaryKeyField())
		ok, err = again.Claim(ctx, db, t0.Add(2*lease))
		require.NoError(t, err)
		require.True(t, ok)

		before, next := columnsOf(t, again), t0.Add(time.Hour)
		for _, at := range []*time.Time{nil, &next} {
			ok, err = late.Reschedule(ctx, db, at)
			require.NoError(t, err)
			assert.False(t, ok, "the row is another sender's")
		}
		stored := due(t, "late", t0.Add(2*lease), 1)
		require.Len(t, stored, 1)
		assert.Equal(t, before, columnsOf(t, stored[0]), "the late sender changed nothing")

		ok, err = again.Reschedule(ctx, db, &next)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Empty(t, due(t, "late", next.Add(-time.Millisecond), 1))
		stored = due(t, "late", next, 1)
		require.Len(t, stored, 1)
		assert.EqualValues(t, 2, columnsOf(t, stored[0])["attempts"], "a failure isn't an attempt of its own")
		assert.Equal(t, columnsOf(t, stored[0]), columnsOf(t, again), "the sender's row is the stored one")

		ok, err = again.Reschedule(ctx, db, nil)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Empty(t, due(t, "late", t0.AddDate(1, 0, 0), 1), "no attempt is left")

		require.NoError(t, db.Delete(ctx, again))
		ok, err = again.Claim(ctx, db, next)
		require.NoError(t, err)
		assert.False(t, ok, "the row is gone")
	})

	t.Run("the longest waiting first", func(t *testing.T) {
		var ids []string
		for _, wait := range []int{3, 1, 4, 2} {
			ids = append(ids, create(t, "ordered", t0.Add(-time.Duration(wait)*time.Second)))
		}
		create(t, "ordered", t0.Add(time.Second)) // not due
		assert.Equal(t, []string{ids[2], ids[0], ids[3]}, idsOf(due(t, "ordered", t0, 3)))
		assert.Len(t, due(t, "ordered", t0, 8), 4)
	})
}
