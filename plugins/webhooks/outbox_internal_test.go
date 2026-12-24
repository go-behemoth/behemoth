package webhooks

import (
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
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
