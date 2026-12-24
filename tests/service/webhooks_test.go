package service_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/tests/testutils"
	"github.com/go-behemoth/behemoth/webhook"
)

// hookEvent is an event that a hookReceiver got.
type hookEvent struct {
	Type string
	Data struct {
		User    struct{ ID, Email, Firstname string }
		Session struct{ State string }
		Subject struct{ Type, ID string }
		Code    string
		Cause   string `json:"cause_code"`
	}
	id string // the webhook-id
	at time.Time
}

// hookReceiver is a service with a hook handler of its own. /sign-up answers a
// callout: it refuses the addresses of blocked.example.com, and gives everyone
// else the first name Ada. /events takes events.
type hookReceiver struct {
	*httptest.Server
	hold chan struct{} // when set, the first event isn't answered before it is closed

	mu     sync.Mutex
	events []hookEvent
	bodies []string // of every request
}

func newHookReceiver(t *testing.T) *hookReceiver {
	r := &hookReceiver{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil || webhook.Verify(req.Header, body, time.Now(), webhookSecret) != nil {
			t.Errorf("a request without a valid signature: %s", body)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if req.URL.Path == "/sign-up" {
			r.mu.Lock()
			r.bodies = append(r.bodies, string(body))
			r.mu.Unlock()
			if strings.Contains(string(body), "@blocked.example.com") {
				_, _ = io.WriteString(w, `{"action": "reject", "code": "disposable_email", "message": "Use another email address."}`)
				return
			}
			_, _ = io.WriteString(w, `{"action": "continue", "payload": {"firstname": "Ada"}}`)
			return
		}
		event := hookEvent{id: req.Header.Get(webhook.HeaderID), at: time.Now()}
		if err := json.Unmarshal(body, &event); err != nil {
			t.Errorf("an event that isn't JSON: %v", err)
		}
		r.mu.Lock()
		r.events, r.bodies = append(r.events, event), append(r.bodies, string(body))
		first := len(r.events) == 1
		r.mu.Unlock()
		if first && r.hold != nil {
			<-r.hold
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(r.Close)
	return r
}

// of returns the events of one type so far.
func (r *hookReceiver) of(kind string) []hookEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	var found []hookEvent
	for _, event := range r.events {
		if event.Type == kind {
			found = append(found, event)
		}
	}
	return found
}

// waiting returns how many events the table holds.
func waiting(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM webhook_outbox").Scan(&n))
	return n
}

// allDelivered waits until the table is empty: a delivered event leaves it.
func allDelivered(t *testing.T, db *sql.DB) {
	t.Helper()
	require.Eventually(t, func() bool { return waiting(t, db) == 0 }, 10*time.Second, 20*time.Millisecond, "events are left in the table")
}

// TestWebhooks runs the service with a receiver, which its file names in the
// section of the webhooks plugin. The tables come from migrate.
func TestWebhooks(t *testing.T) {
	t.Parallel()
	dsn, stop := testutils.StartPostgres(t, context.Background())
	t.Cleanup(stop)
	_, err := openDatabase(t, "postgres", dsn).ExecContext(t.Context(), "CREATE DATABASE second")
	require.NoError(t, err)

	t.Run("CalloutsAndEvents", func(t *testing.T) {
		t.Parallel()
		calloutsAndEvents(t, dsn)
	})
	t.Run("AReplicaIsKilled", func(t *testing.T) {
		t.Parallel()
		killedReplica(t, strings.Replace(dsn, "/testdb", "/second", 1))
	})
}

// deployWebhooks returns a migrated deployment with hooks as the section of
// the webhooks plugin, and a function that starts a replica of it.
func deployWebhooks(t *testing.T, dsn, hooks string) (deployment, func() replica) {
	t.Helper()
	d := newDeployment(t, "postgres", dsn)
	d.configure("{}", "{emailpassword: , webhooks: "+strings.ReplaceAll(hooks, "SECRET", "{file: "+d.dir+"/hooks}")+"}")
	d.writeSecrets()
	require.NoError(t, os.WriteFile(filepath.Join(d.dir, "hooks"), []byte(webhookSecret+"\n"), 0o600))
	d.succeeds("migrate", "-confirm")
	return d, func() replica {
		t.Helper()
		p := d.start("serve", "BEHEMOTH_CONFIG__ROUTER__CARRIER__DELIVERY=header")
		return replica{p, p.waitFor("serving")["address"].(string)}
	}
}

func signUpBody(email string) string {
	return `{"email": "` + email + `", "password": "correct horse battery staple"}`
}

// calloutsAndEvents runs two replicas and a receiver, which refuses one sign-up
// and changes another. Each event arrives once. The event of a user who was
// rolled back never arrives, and events for a receiver that is down arrive when
// it is back.
func calloutsAndEvents(t *testing.T, dsn string) {
	db := openDatabase(t, "postgres", dsn)
	receiver := newHookReceiver(t)
	server, err := url.Parse(receiver.URL)
	require.NoError(t, err)
	crm := testutils.NewProxy(t, server.Host) // takes the receiver of the events away
	_, start := deployWebhooks(t, dsn, `{callouts: [{point: auth.signUp.before, url: `+receiver.URL+`/sign-up, secret: SECRET}],
  events: {crm: {url: 'http://`+crm.Address()+`/events', secret: SECRET, points: [data.user.created, auth.signUp.after,
    auth.signUp.failed, auth.signIn.after, auth.signIn.failed, auth.session.afterCreate, auth.signOut.after]}}}`)
	a, b := start(), start()
	arrive := func(kind string, n int) []hookEvent {
		t.Helper()
		require.Eventually(t, func() bool { return len(receiver.of(kind)) >= n }, 20*time.Second, 20*time.Millisecond, "%s\n%s%s", kind, a.log(), b.log())
		return receiver.of(kind)
	}
	users := func(email string) (n int) {
		t.Helper()
		require.NoError(t, db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM users WHERE email = $1", email).Scan(&n))
		return n
	}

	// The receiver refuses a sign-up, and the client gets its code.
	refused, err := http.Post("http://"+a.address+"/api/auth/sign-up/email", "application/json", strings.NewReader(signUpBody("eve@blocked.example.com")))
	require.NoError(t, err)
	defer refused.Body.Close()
	assert.Equal(t, http.StatusForbidden, refused.StatusCode)
	var answer map[string]any
	require.NoError(t, json.NewDecoder(refused.Body).Decode(&answer))
	assert.Equal(t, map[string]any{"error": "Use another email address.", "code": "disposable_email"}, answer)
	assert.Zero(t, users("eve@blocked.example.com"))
	failed := arrive("auth.signUp.failed", 1)[0]
	assert.Equal(t, "rejected_by_hook", failed.Data.Code)
	assert.Equal(t, "disposable_email", failed.Data.Cause)

	// It changes another one, whose events show the change.
	require.Equal(t, http.StatusCreated, a.post("/sign-up/email", "", adasPassword).StatusCode)
	created := arrive("data.user.created", 1)[0].Data.User
	assert.Equal(t, "ada@example.com", created.Email)
	assert.Equal(t, "Ada", created.Firstname)
	assert.Equal(t, created, arrive("auth.signUp.after", 1)[0].Data.User)

	response := b.signIn()
	require.Equal(t, http.StatusOK, response.StatusCode)
	token := response.Header.Get("Set-Auth-Token")
	require.NotEmpty(t, token)
	signedIn := arrive("auth.signIn.after", 1)[0]
	assert.Equal(t, created.ID, signedIn.Data.User.ID)
	assert.Equal(t, "active", signedIn.Data.Session.State)
	require.Equal(t, http.StatusOK, a.post("/sign-out", token, "").StatusCode)
	assert.Equal(t, created.ID, arrive("auth.signOut.after", 1)[0].Data.Subject.ID)
	assert.Equal(t, http.StatusUnauthorized, b.post("/sign-in/email", "", `{"email": "ada@example.com", "password": "hunter2-hunter2"}`).StatusCode)
	assert.Equal(t, created.ID, arrive("auth.signIn.failed", 1)[0].Data.Subject.ID)

	// A sign-up fails after it has written the user and the user's event.
	allDelivered(t, db)
	_, err = db.ExecContext(t.Context(), "ALTER TABLE accounts ADD CONSTRAINT refuse_new CHECK (false) NOT VALID")
	require.NoError(t, err)
	assert.Equal(t, http.StatusInternalServerError, a.post("/sign-up/email", "", signUpBody("bob@example.com")).StatusCode)
	_, err = db.ExecContext(t.Context(), "ALTER TABLE accounts DROP CONSTRAINT refuse_new")
	require.NoError(t, err)
	assert.Zero(t, users("bob@example.com"), "rolled back")
	assert.Zero(t, waiting(t, db), "and its event with it")

	// While the receiver is down, a sign-up succeeds and its events wait.
	crm.Refuse()
	require.Equal(t, http.StatusCreated, a.post("/sign-up/email", "", signUpBody("carol@example.com")).StatusCode)
	const notDelivered = "webhook event not delivered"
	require.Eventually(t, func() bool { return a.line(notDelivered) != nil || b.line(notDelivered) != nil }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, 2, waiting(t, db), "data.user.created and auth.signUp.after")
	assert.Len(t, receiver.of("data.user.created"), 1)
	crm.Restore()
	assert.Equal(t, "carol@example.com", arrive("data.user.created", 2)[1].Data.User.Email)
	arrive("auth.signUp.after", 2)
	allDelivered(t, db)

	var hash string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT password_hash FROM accounts LIMIT 1").Scan(&hash))
	for _, r := range []replica{a, b} {
		require.NoError(t, r.cmd.Process.Signal(syscall.SIGTERM))
		assert.Equal(t, 0, r.wait(), r.log())
		assert.Empty(t, r.stderr.String())
	}
	receiver.mu.Lock()
	defer receiver.mu.Unlock()
	ids := map[string]bool{}
	for _, event := range receiver.events {
		assert.False(t, ids[event.id], "%s arrived twice", event.Type)
		ids[event.id] = true
		assert.NotEqual(t, "bob@example.com", event.Data.User.Email)
	}
	for _, text := range append([]string{a.log(), b.log()}, receiver.bodies...) {
		for _, secret := range []string{"correct horse", "hunter2", token, hash, webhookSecret} {
			assert.NotContains(t, text, secret)
		}
	}
}

// killedReplica kills a replica while the receiver has its request and hasn't
// answered. Another replica sends the event again, under the same id, once the
// first one's lease of a minute has ended.
func killedReplica(t *testing.T, dsn string) {
	db := openDatabase(t, "postgres", dsn)
	receiver := newHookReceiver(t)
	receiver.hold = make(chan struct{})
	release := sync.OnceFunc(func() { close(receiver.hold) })
	t.Cleanup(release) // before the server's Close, which waits for its handlers
	_, start := deployWebhooks(t, dsn, `{events: {crm: {url: `+receiver.URL+`/events, secret: SECRET, points: [data.user.created]}}}`)

	first := start()
	require.Equal(t, http.StatusCreated, first.post("/sign-up/email", "", adasPassword).StatusCode)
	require.Eventually(t, func() bool { return len(receiver.of("data.user.created")) == 1 }, 10*time.Second, 20*time.Millisecond, first.log())
	second := start()
	require.NoError(t, first.cmd.Process.Kill())
	<-first.done
	release()
	assert.Equal(t, 1, waiting(t, db), "the event outlives the replica")

	require.Eventually(t, func() bool { return len(receiver.of("data.user.created")) == 2 }, 80*time.Second, 100*time.Millisecond, second.log())
	events := receiver.of("data.user.created")
	assert.Equal(t, events[0].id, events[1].id)
	assert.Equal(t, events[0].Data, events[1].Data)
	assert.GreaterOrEqual(t, events[1].at.Sub(events[0].at), 55*time.Second, "not before the lease has ended")
	allDelivered(t, db)
	require.NoError(t, second.cmd.Process.Signal(syscall.SIGTERM))
	assert.Equal(t, 0, second.wait(), second.log())
	assert.Len(t, receiver.of("data.user.created"), 2)
}
