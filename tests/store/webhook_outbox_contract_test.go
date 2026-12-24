package store_test

import (
	"context"
	"strings"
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
