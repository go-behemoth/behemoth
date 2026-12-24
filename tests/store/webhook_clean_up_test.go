package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/plugins/webhooks"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	"github.com/go-behemoth/behemoth/webhook"
)

// Users can be created on SQLite while the clean-up deletes thousands of old
// events. SQLite has one write lock, and a write gives up after waiting for it
// for busy_timeout, one second here. Unlike in the contracts, each commit syncs
// the disk, so the clean-up holds the lock for as long as in an application.
func TestWebhookCleanUpLeavesRoomForWrites(t *testing.T) {
	const oldRows, users = 5000, 30
	tables, resolver := coreSchema(t)
	conn, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "clean-up.db")+"?_foreign_keys=on&_busy_timeout=1000")
	require.NoError(t, err)
	defer conn.Close()
	createTables(t, sqliteAdapter.NewSQLiteDriver(conn, resolver), tables)
	db := sqliteAdapter.NewSQLiteAdapter(conn, resolver)
	st, _, _ := storeWithEvents(t, db, resolver, map[string]webhooks.EventTarget{"crm": userEvents("https://crm.example.com")})
	at := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	require.NoError(t, db.Transaction(t.Context(), func(ctx context.Context, tx behemoth.Database) (any, error) {
		for range oldRows {
			if err := tx.Create(ctx, outboxModel(t, map[string]any{"id": webhook.NewID(), "target": "gone", "point": "data.user.created",
				"body": "{}", "attempts": 10, "next_attempt_at": nil, "created_at": at})); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}))
	left := func() (n int) {
		t.Helper()
		require.NoError(t, conn.QueryRow("SELECT COUNT(*) FROM webhook_outbox WHERE target = 'gone'").Scan(&n))
		return n
	}

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	cleaned := make(chan error, 1)
	go func() {
		cleaned <- outboxModel(t, nil).(interface {
			DeleteOlder(ctx context.Context, db behemoth.Database, before time.Time) error
		}).DeleteOlder(ctx, db, at.Add(time.Hour))
	}()
	require.Eventually(t, func() bool { return left() < oldRows }, 10*time.Second, time.Millisecond, "the clean-up has begun")
	for i := range users {
		require.NoError(t, st.CreateUser(t.Context(), &models.User{Email: fmt.Sprintf("room-%d@example.com", i)}), "user %d", i)
	}
	require.NotZero(t, left(), "the clean-up ended before the last user was created, so this test shows nothing")
	stop()
	assert.ErrorIs(t, <-cleaned, context.Canceled)
}
