package store_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// endingRow is a rate limit that ends the read it is part of: it calls end
// when the first row is decoded.
type endingRow struct {
	models.RateLimit
	end func()
}

func (r *endingRow) New() behemoth.Model { return &endingRow{end: r.end} }

func (r *endingRow) FromMap(row map[string]any) error {
	r.end()
	return r.RateLimit.FromMap(row)
}

// endedReadContract ends the context of a list read while its rows are being
// read. The list is then an error, and never the rows that were read before.
func endedReadContract(t *testing.T, db behemoth.Database) {
	const rows = 150 // MongoDB sends 101 with its first answer
	where := clause.Expression{Conditions: []clause.Condition{{Field: models.RateLimitKey, Operator: clause.OpStartsWith, Value: "ended:"}}}
	require.NoError(t, db.Transaction(context.Background(), func(ctx context.Context, tx behemoth.Database) (any, error) {
		for i := range rows {
			if err := tx.Create(ctx, &models.RateLimit{Key: fmt.Sprintf("ended:%03d", i), Count: 1, ExpiresAt: t0}); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}))
	t.Cleanup(func() { assert.NoError(t, db.DeleteMany(context.Background(), &models.RateLimit{}, where)) })

	found, err := db.FindMany(context.Background(), &endingRow{end: func() {}}, where, nil)
	require.NoError(t, err)
	require.Len(t, found, rows)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	found, err = db.FindMany(ctx, &endingRow{end: func() {
		if ctx.Err() == nil {
			cancel()
			time.Sleep(50 * time.Millisecond) // database/sql ends the read in the background
		}
	}}, where, nil)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, found)
}
