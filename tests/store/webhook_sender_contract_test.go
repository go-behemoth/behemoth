package store_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/plugins/webhooks"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/go-behemoth/behemoth/webhook"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// webhookSendersContract runs the background work of several replicas over the
// same rows of webhook_outbox. Each event reaches its target once, among them
// one whose sender died, and the rows of a target that no replica knows stay.
func webhookSendersContract(t *testing.T, db behemoth.Database) {
	const (
		replicas = 4
		events   = 12 // for each target, so more than one replica sends at once
	)
	secret := webhook.SecretPrefix + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	var mu sync.Mutex
	got := map[string]int{} // by target and id
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if assert.NoError(t, webhook.Verify(r.Header, body, time.Now(), secret)) {
			mu.Lock()
			got[r.URL.Path+" "+r.Header.Get(webhook.HeaderID)]++
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()

	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	add := func(name string, attempts int) string {
		t.Helper()
		id, now := webhook.NewID(), time.Now().UTC().Truncate(time.Millisecond)
		require.NoError(t, db.Create(ctx, outboxModel(t, map[string]any{"id": id, "target": name, "point": "data.user.created",
			"body": `{"type":"data.user.created"}`, "attempts": attempts, "next_attempt_at": now, "created_at": now})))
		return id
	}
	want := map[string]int{}
	for range events {
		want["/crm "+add("crm-sent", 0)] = 1
		want["/billing "+add("billing-sent", 0)] = 1
	}
	want["/crm "+add("crm-sent", 1)] = 1 // its sender died, and the lease has ended
	unknown := add("unknown", 0)

	opts := webhooks.Options{Events: map[string]webhooks.EventTarget{}}
	for name, path := range map[string]string{"crm-sent": "/crm", "billing-sent": "/billing"} {
		opts.Events[name] = webhooks.EventTarget{URL: target.URL + path, Points: []core.HookPoint{hooks.HookUserCreated},
			Secret: crypto.StaticSecretSource{Secrets: map[int]string{1: secret}, Current: 1}}
	}
	tel, rec := telemetrytest.New()
	var running sync.WaitGroup
	for range replicas {
		p := webhooks.New(opts)
		require.NoError(t, p.Init(&core.AuthContext{Telemetry: tel, Store: store.New(db)}))
		running.Go(func() { p.RunBackground(ctx) })
	}
	waiting := func(names ...any) int64 {
		n, err := db.Count(context.Background(), outboxModel(t, nil), clause.Expression{Conditions: []clause.Condition{
			{Field: "target", Operator: clause.OpIn, Value: names},
		}})
		require.NoError(t, err)
		return n
	}
	for waiting("crm-sent", "billing-sent") > 0 && ctx.Err() == nil {
		time.Sleep(20 * time.Millisecond)
	}
	require.NoError(t, ctx.Err(), "every event is delivered")
	stop()
	running.Wait()
	assert.Equal(t, want, got)
	assert.Empty(t, rec.Logger.Entries())
	assert.EqualValues(t, len(want), rec.Metrics.Count(telemetry.MetricWebhookDeliveries, behemoth.M{telemetry.AttrResult: "delivered"}))
	assert.EqualValues(t, 1, waiting("unknown"), unknown)
}

// webhookOutboxRemovalContract deletes rows of webhook_outbox: the row of a
// delivered event, twice, and the rows that are older than a time, whichever
// target they are for.
func webhookOutboxRemovalContract(t *testing.T, db behemoth.Database) {
	ctx := context.Background()
	type removals interface {
		behemoth.Model
		Delivered(ctx context.Context, db behemoth.Database) error
		DeleteOlder(ctx context.Context, db behemoth.Database, before time.Time) error
	}
	before := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC) // older than the rows of the other tests
	create := func(target string, at time.Time, next any) removals {
		t.Helper()
		row := outboxModel(t, map[string]any{"id": webhook.NewID(), "target": target, "point": "data.user.created",
			"body": "{}", "attempts": 0, "next_attempt_at": next, "created_at": at}).(removals)
		require.NoError(t, db.Create(ctx, row))
		return row
	}
	stored := func(row behemoth.Model) bool {
		t.Helper()
		n, err := db.Count(ctx, outboxModel(t, nil), clause.Expression{Conditions: []clause.Condition{
			{Field: "id", Operator: clause.OpEqual, Value: row.PrimaryKeyField()},
		}})
		require.NoError(t, err)
		return n == 1
	}

	delivered, other := create("crm", before, nil), create("crm", before, nil)
	require.NoError(t, delivered.Delivered(ctx, db))
	assert.False(t, stored(delivered))
	assert.True(t, stored(other))
	assert.NoError(t, delivered.Delivered(ctx, db), "the row is gone already")

	ended, waiting := create("crm", before.Add(-time.Millisecond), nil), create("billing", before.AddDate(0, -1, 0), before)
	require.NoError(t, other.DeleteOlder(ctx, db, before))
	assert.False(t, stored(ended))
	assert.False(t, stored(waiting))
	assert.True(t, stored(other), "as old as the limit, and not older")
	assert.NoError(t, other.DeleteOlder(ctx, db, before), "nothing is left to delete")
}
