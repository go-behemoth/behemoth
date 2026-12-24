package store_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/go-behemoth/behemoth/dispatch"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/plugins/webhooks"
	"github.com/go-behemoth/behemoth/schema"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/go-behemoth/behemoth/webhook"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/mongo"
)

var eventsSecret = webhook.SecretPrefix + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))

// userEvents returns a target at url for the three events of a user.
func userEvents(url string) webhooks.EventTarget {
	return webhooks.EventTarget{URL: url, Points: []core.HookPoint{hooks.HookUserCreated, hooks.HookUserUpdated, hooks.HookUserDeleted},
		Secret: crypto.StaticSecretSource{Secrets: map[int]string{1: eventsSecret}, Current: 1}}
}

// storeWithEvents returns a store over db whose writes fire core's points, with
// a webhooks plugin on them. Its background work doesn't run.
func storeWithEvents(t *testing.T, db behemoth.Database, resolver behemoth.SchemaResolver, targets map[string]webhooks.EventTarget) (*store.Store, *webhooks.Plugin, *telemetrytest.Recorder) {
	t.Helper()
	tables, _ := coreSchema(t)
	catalog := dispatch.NewDefaultHookCatalog()
	require.NoError(t, engine.CoreDeclareHookPoints(&core.PluginInitContext{Hooks: catalog}))
	p := webhooks.New(webhooks.Options{Events: targets})
	require.NoError(t, p.Declare(&core.PluginInitContext{Hooks: catalog, Schemas: schema.NewRegistry()}))
	registry := dispatch.NewHookRegistry(catalog)
	require.NoError(t, p.Register(registry.For(webhooks.PluginName)))
	chains, err := dispatch.FreezeChains(catalog, registry, []string{webhooks.PluginName})
	require.NoError(t, err)
	tel, rec := telemetrytest.New()
	ac := &core.AuthContext{Telemetry: tel, Public: schema.NewPublicView(tables)}
	ac.Dispatcher = dispatch.NewDefaultDispatcher(catalog, chains, nil, core.AuditConfig{}, tel)
	ac.Store = store.New(db, store.WithSchema(resolver), store.WithHooks(dispatch.NewDataHooks(ac)))
	require.NoError(t, p.Init(ac))
	return ac.Store, p, rec
}

// webhookEventsContract writes users through a store with a webhooks plugin.
// Each write that commits leaves one row for each target, and a write that
// rolls back leaves none.
func webhookEventsContract(t *testing.T, name string, db behemoth.Database, resolver behemoth.SchemaResolver) {
	ctx := context.Background()
	st, _, rec := storeWithEvents(t, db, resolver, map[string]webhooks.EventTarget{
		"crm-events": userEvents("https://crm.example.com"), "billing-events": userEvents("https://billing.example.com")})

	// taken returns the data of the events that wait for the two targets, and
	// deletes their rows. Both targets have the same events.
	taken := func() []map[string]any {
		t.Helper()
		var events []map[string]any
		bodies := map[any][]any{}
		for _, target := range []string{"crm-events", "billing-events"} {
			rows, err := db.FindMany(ctx, outboxModel(t, nil), clause.Expression{Conditions: []clause.Condition{
				{Field: "target", Operator: clause.OpEqual, Value: target}}}, nil)
			require.NoError(t, err)
			for _, row := range rows {
				columns := columnsOf(t, row)
				var body struct {
					Type string         `json:"type"`
					Data map[string]any `json:"data"`
				}
				require.NoError(t, json.Unmarshal([]byte(columns["body"].(string)), &body))
				assert.Equal(t, columns["point"], body.Type)
				assert.Equal(t, 0, columns["attempts"])
				due := columns["next_attempt_at"].(time.Time)
				assert.False(t, due.After(time.Now()), "due at once")
				assert.WithinDuration(t, time.Now(), due, time.Minute)
				bodies[target] = append(bodies[target], columns["body"])
				if target == "crm-events" {
					body.Data["type"] = body.Type
					events = append(events, body.Data)
				}
				require.NoError(t, db.Delete(ctx, row))
			}
		}
		assert.ElementsMatch(t, bodies["crm-events"], bodies["billing-events"])
		return events
	}
	userOf := func(event map[string]any) map[string]any {
		user, _ := event["user"].(map[string]any)
		return user
	}

	ada := &models.User{Email: "ada-events@example.com", Firstname: "Ada"}
	require.NoError(t, plan.Set(ada, "private-plan"))
	require.NoError(t, st.CreateUser(ctx, ada))
	events := taken()
	require.Len(t, events, 1)
	assert.Equal(t, "data.user.created", events[0]["type"])
	assert.Equal(t, ada.ID, userOf(events[0])["id"])
	assert.Equal(t, "ada-events@example.com", userOf(events[0])["email"])
	assert.NotContains(t, userOf(events[0]), "plan")
	assert.NotContains(t, fmt.Sprint(events[0]), "private-plan")

	_, err := st.UpdateUser(ctx, ada.ID, behemoth.M{"plan": "private-gold", "firstname": "Augusta"})
	require.NoError(t, err)
	events = taken()
	require.Len(t, events, 1)
	assert.Equal(t, "data.user.updated", events[0]["type"])
	assert.Equal(t, []any{"firstname", "plan"}, events[0]["changed"])
	assert.Equal(t, "Augusta", userOf(events[0])["firstname"])
	assert.NotContains(t, fmt.Sprint(events[0]), "private-gold")

	// A sign-up whose account can't be added: it is another user's.
	require.NoError(t, st.CreateAccount(ctx, &models.Account{UserID: ada.ID, ProviderID: "github", AccountID: "gh-events"}))
	err = st.Transaction(ctx, func(ctx context.Context, tx *store.Store) error {
		eve := &models.User{Email: "eve-events@example.com"}
		if err := tx.CreateUser(ctx, eve); err != nil {
			return err
		}
		return tx.CreateAccount(ctx, &models.Account{UserID: eve.ID, ProviderID: "github", AccountID: "gh-events"})
	})
	assert.Error(t, err)
	assert.Empty(t, taken(), "the user was rolled back")

	// MongoDB's driver runs the transaction again after such an error. The
	// other databases roll it back.
	runs := 0
	err = st.Transaction(ctx, func(ctx context.Context, tx *store.Store) error {
		runs++
		if err := tx.CreateUser(ctx, &models.User{Email: "bob-events@example.com"}); err != nil {
			return err
		}
		if runs == 1 {
			return mongo.CommandError{Message: "write conflict", Labels: []string{"TransientTransactionError"}}
		}
		return nil
	})
	if name == "mongo" {
		require.NoError(t, err)
		assert.Equal(t, 2, runs)
		assert.Len(t, taken(), 1, "the events of the first run were rolled back")
	} else {
		assert.Error(t, err)
		assert.Empty(t, taken())
	}

	require.NoError(t, st.DeleteUser(ctx, ada.ID))
	events = taken()
	require.Len(t, events, 1)
	assert.Equal(t, "data.user.deleted", events[0]["type"])
	assert.Equal(t, ada.ID, userOf(events[0])["id"])
	assert.Empty(t, rec.Logger.Entries())
}

// webhookEventsConcurrentContract creates users while two replicas send their
// events and the old rows are deleted. No statement on the outbox makes a user
// write fail, and each target gets the event of each committed user once.
func webhookEventsConcurrentContract(t *testing.T, db behemoth.Database, resolver behemoth.SchemaResolver) {
	const writers, users, oldRows = 4, 30, 40
	ctx, stop := context.WithTimeout(context.Background(), 90*time.Second)
	defer stop()
	var mu sync.Mutex
	got, want := map[string]int{}, map[string]int{} // by target and email
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		assert.NoError(t, webhook.Verify(r.Header, body, time.Now(), eventsSecret))
		var event struct {
			Data struct{ User struct{ Email string } }
		}
		assert.NoError(t, json.Unmarshal(body, &event))
		mu.Lock()
		got[r.URL.Path+" "+event.Data.User.Email]++
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer receiver.Close()
	targets := map[string]webhooks.EventTarget{}
	for _, name := range []string{"a-busy", "b-busy", "c-busy"} {
		targets[name] = userEvents(receiver.URL + "/" + name)
	}
	st, first, rec := storeWithEvents(t, db, resolver, targets)
	_, second, _ := storeWithEvents(t, db, resolver, targets)

	var background, writing, cleaning sync.WaitGroup
	for _, p := range []*webhooks.Plugin{first, second} {
		background.Go(func() { p.RunBackground(ctx) })
	}
	old := outboxModel(t, nil).(interface {
		DeleteOlder(ctx context.Context, db behemoth.Database, before time.Time) error
	})
	written := make(chan struct{})
	cleanUps := 0
	cleaning.Go(func() { // the hourly clean-up, as often as it can
		at := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
		for {
			select {
			case <-written:
				return
			default:
			}
			assert.NoError(t, db.Transaction(ctx, func(ctx context.Context, tx behemoth.Database) (any, error) {
				for range oldRows {
					if err := tx.Create(ctx, outboxModel(t, map[string]any{"id": webhook.NewID(), "target": "a-busy", "point": "data.user.created",
						"body": "{}", "attempts": 10, "next_attempt_at": nil, "created_at": at})); err != nil {
						return nil, err
					}
				}
				return nil, nil
			}))
			assert.NoError(t, old.DeleteOlder(ctx, db, at.Add(time.Hour)))
			cleanUps++
		}
	})
	errRolledBack := errors.New("a later step failed")
	for w := range writers {
		writing.Go(func() {
			for i := range users {
				email := fmt.Sprintf("busy-%d-%d@example.com", w, i)
				rollBack := i%5 == 4
				err := st.Transaction(ctx, func(ctx context.Context, tx *store.Store) error {
					if err := tx.CreateUser(ctx, &models.User{Email: email}); err != nil {
						return err
					}
					if rollBack {
						return errRolledBack
					}
					return nil
				})
				if rollBack {
					assert.ErrorIs(t, err, errRolledBack)
					continue
				}
				if assert.NoError(t, err, email) {
					mu.Lock()
					for name := range targets {
						want["/"+name+" "+email] = 1
					}
					mu.Unlock()
				}
			}
		})
	}
	writing.Wait()
	close(written)
	cleaning.Wait()
	delivered := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) >= len(want)
	}
	for !delivered() && ctx.Err() == nil {
		time.Sleep(20 * time.Millisecond)
	}
	assert.NoError(t, ctx.Err(), "every event is delivered")
	stop()
	background.Wait()
	assert.Equal(t, want, got)
	assert.NotZero(t, cleanUps)
	assert.Empty(t, rec.Logger.Entries())
	assert.NotZero(t, rec.Metrics.Count(telemetry.MetricWebhookDeliveries, behemoth.M{telemetry.AttrResult: "delivered"}))
}
