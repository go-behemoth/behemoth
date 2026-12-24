package plugins_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/plugins/oauth"
	"github.com/go-behemoth/behemoth/plugins/twofactor"
	"github.com/go-behemoth/behemoth/plugins/webhooks"
	dbschema "github.com/go-behemoth/behemoth/schema"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/go-behemoth/behemoth/tests/testutils"
	"github.com/go-behemoth/behemoth/webhook"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hookSecret signs the callouts of these tests.
var hookSecret = webhook.SecretPrefix + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))

func hookSource() crypto.SecretSource {
	return crypto.StaticSecretSource{Secrets: map[int]string{1: hookSecret}, Current: 1}
}

// hookReceiver is a receiver of callouts. It checks each signature, keeps
// each body, and answers with answer.
type hookReceiver struct {
	*httptest.Server
	mu     sync.Mutex
	answer string
	bodies []string
}

func newHookReceiver(t *testing.T, answer string) *hookReceiver {
	t.Helper()
	r := &hookReceiver{answer: answer}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		if err := webhook.Verify(req.Header, body, time.Now(), hookSecret); err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		r.bodies = append(r.bodies, string(body))
		_, _ = io.WriteString(w, r.answer)
	}))
	t.Cleanup(r.Close)
	return r
}

// got returns the bodies of the requests so far.
func (r *hookReceiver) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.bodies...)
}

func (r *hookReceiver) say(answer string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.answer = answer
}

func (r *hookReceiver) on(point core.HookPoint) webhooks.Callout {
	return webhooks.Callout{Point: point, URL: r.URL, Secret: hookSource()}
}

// eventTarget returns a target at url for events of points.
func eventTarget(url string, points ...core.HookPoint) webhooks.EventTarget {
	return webhooks.EventTarget{URL: url, Secret: hookSource(), Points: points}
}

// webhooksApp is a twoFactorApp with the webhooks plugin and its routes.
type webhooksApp struct {
	*twoFactorApp
	routes mountedRoutes
}

// bootWebhooks boots the email/password, two-factor and webhooks plugins over
// SQLite, with callouts.
func bootWebhooks(t *testing.T, callouts ...webhooks.Callout) (*webhooksApp, error) {
	t.Helper()
	return bootWebhooksWith(t, webhooks.Options{Callouts: callouts}, nil)
}

// bootWebhooksWith is bootWebhooks with opts. It calls before, when given,
// once the tables exist and before Boot, with the database that Boot gets and
// the one under it.
func bootWebhooksWith(t *testing.T, opts webhooks.Options, before func(behemoth.Database, *sql.DB)) (*webhooksApp, error) {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "webhooks.db")+"?_foreign_keys=on&_busy_timeout=10000&_txlock=immediate")
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	app := &webhooksApp{twoFactorApp: &twoFactorApp{db: db}, routes: mountedRoutes{}}
	app.passwords = emailpassword.New(emailpassword.Options{})
	app.plugin = twofactor.New(twofactor.Options{Issuer: "Example", Methods: []twofactor.Method{twofactor.MethodTOTP}})
	// First in the list, so that only its priority puts its handlers last.
	prepared, err := engine.Prepare([]core.Plugin{webhooks.New(opts), app.passwords, app.plugin}, engine.PrepareConfig{})
	require.NoError(t, err)
	testutils.MigrateApp(t, db, prepared)
	tel, rec := telemetrytest.New()
	app.rec = rec
	adapter := sqliteAdapter.NewSQLiteAdapter(db, prepared.Resolver)
	if before != nil {
		before(adapter, db)
	}
	inst, err := testutils.Boot(t, context.Background(), prepared, adapter, engine.BootConfig{
		Crypto:    crypto.Config{Secrets: crypto.StaticSecretSource{Secrets: map[int]string{1: strings.Repeat("5d", 32)}, Current: 1}},
		Telemetry: tel,
		HTTP:      app.routes,
		Router:    httpapi.RouterConfig{Carrier: httpapi.TokenCarrierConfig{Delivery: httpapi.DeliveryHeader}},
	})
	if err != nil {
		return nil, err
	}
	app.inst, app.ac = inst, inst.Auth
	return app, nil
}

func mustBootWebhooks(t *testing.T, callouts ...webhooks.Callout) *webhooksApp {
	t.Helper()
	app, err := bootWebhooks(t, callouts...)
	require.NoError(t, err)
	return app
}

// post calls the route at path and returns the status and the decoded body.
func (app *webhooksApp) post(t *testing.T, path, body string) (int, map[string]any) {
	t.Helper()
	route, ok := app.routes["/api/auth"+path]
	require.True(t, ok, path)
	w := call(t, app.ac, route, body)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &decoded), w.Body.String())
	return w.Code, decoded
}

const adaSignUp = `{"email":"ada@example.com","password":"correct horse","firstname":"ada","device":[{"name":"phone","password":"hidden-1"}],"pin":"1234"}`

// A receiver that rejects stops a sign-up before anything is written. The
// client gets the receiver's code and message, and the refusal is recorded
// like that of a handler in the process.
func TestWebhooksRejectionStopsASignUp(t *testing.T) {
	r := newHookReceiver(t, `{"action":"reject","code":"disposable_email","message":"Use another email address."}`)
	app := mustBootWebhooks(t, r.on(hooks.HookSignUpBefore))

	status, body := app.post(t, "/sign-up/email", adaSignUp)
	assert.Equal(t, http.StatusForbidden, status)
	assert.Equal(t, map[string]any{"error": "Use another email address.", "code": "disposable_email"}, body)
	assert.Zero(t, app.rows(t, "users", "1=1"))

	events := app.rec.Audit.OfType(string(hooks.HookSignUpFailed))
	require.Len(t, events, 1)
	assert.Equal(t, core.FailureRejectedByHook, events[0].Metadata["code"])
	assert.Equal(t, "disposable_email", events[0].Metadata["causeCode"])
}

// With the receiver down, a sign-up is refused by default, which is no
// rejection, and goes on when the callout says so.
func TestWebhooksReceiverIsDown(t *testing.T) {
	r := newHookReceiver(t, "")
	r.Close()

	app := mustBootWebhooks(t, r.on(hooks.HookSignUpBefore))
	status, body := app.post(t, "/sign-up/email", adaSignUp)
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Equal(t, webhooks.ErrorCodeHookUnavailable, body["code"])
	assert.Zero(t, app.rows(t, "users", "1=1"))
	assert.Empty(t, app.rec.Audit.OfType(string(hooks.HookSignUpFailed)), "an outage is not a refused sign-up")

	callout := r.on(hooks.HookSignUpBefore)
	callout.OnFailure = webhooks.OnFailureContinue
	app = mustBootWebhooks(t, callout)
	status, _ = app.post(t, "/sign-up/email", adaSignUp)
	assert.Equal(t, http.StatusCreated, status)
	assert.Equal(t, 1, app.rows(t, "users", "email = 'ada@example.com'"))
}

// The receiver sees the sign-up without its passwords, and can change the
// rest. The user signs in with the password they typed.
func TestWebhooksChangesASignUp(t *testing.T) {
	r := newHookReceiver(t, `{"action":"continue","payload":{"firstname":"Ada","email":"ada@new.example.com"}}`)
	app := mustBootWebhooks(t, r.on(hooks.HookSignUpBefore))
	status, _ := app.post(t, "/sign-up/email", adaSignUp)
	require.Equal(t, http.StatusCreated, status)

	require.Len(t, r.got(), 1)
	var body struct {
		Type string
		Data struct {
			Payload  map[string]any
			Redacted []string
			Caller   map[string]any
		}
	}
	require.NoError(t, json.Unmarshal([]byte(r.got()[0]), &body))
	assert.Equal(t, "auth.signUp.before", body.Type)
	assert.Equal(t, map[string]any{
		"email": "ada@example.com", "firstname": "ada", "device": []any{map[string]any{"name": "phone"}}, "pin": "1234",
	}, body.Data.Payload)
	assert.Equal(t, []string{"device[0].password", "password"}, body.Data.Redacted)
	assert.Equal(t, "anonymous", body.Data.Caller["type"])
	assert.NotContains(t, r.got()[0], "correct horse")
	assert.NotContains(t, r.got()[0], "hidden-1")

	assert.Equal(t, 1, app.rows(t, "users", "email = 'ada@new.example.com' AND firstname = 'Ada'"))
	app.signIn(t, "ada@new.example.com")
}

// A receiver can ask for a second factor, and can't turn off the one that
// the two-factor plugin asks for. It runs after that plugin's handler, so it
// sees that a factor is asked for.
func TestWebhooksStepUp(t *testing.T) {
	r := newHookReceiver(t, `{"action":"continue"}`)
	app := mustBootWebhooks(t, r.on(hooks.HookSignInCredentialsVerified))
	state := func() models.SessionState {
		t.Helper()
		result, err := app.passwords.SignIn(context.Background(), emailpassword.EmailAndPasswordCredentials{Email: "ada@example.com", Password: password})
		require.NoError(t, err)
		return result.Session.State
	}
	_, ctx, _ := app.signedIn(t, "ada@example.com")
	assert.Equal(t, models.SessionActive, state())
	r.say(`{"action":"continue","payload":{"requireStepUp":true}}`)
	assert.Equal(t, models.SessionPending, state())

	r.say(`{"action":"continue"}`)
	app.enableTOTP(t, ctx)
	r.say(`{"action":"continue","payload":{"requireStepUp":false}}`)
	assert.Equal(t, models.SessionPending, state())
	last := r.got()[len(r.got())-1]
	assert.Contains(t, last, `"requireStepUp":true`)

	r.say(`{"action":"continue","payload":{"requireStepUp":"no"}}`)
	_, err := app.passwords.SignIn(context.Background(), emailpassword.EmailAndPasswordCredentials{Email: "ada@example.com", Password: password})
	assert.True(t, errs.IsCode(err, webhooks.ErrorCodeHookUnavailable), "%v", err)
}

// Boot refuses a callout that can't work, and names it.
func TestWebhooksBootChecksTheCallouts(t *testing.T) {
	r := newHookReceiver(t, `{"action":"continue"}`)
	missing := r.on(hooks.HookSignUpBefore)
	missing.Secret = crypto.StaticSecretSource{Current: 1}
	badURL := r.on(hooks.HookSignUpBefore)
	badURL.URL = "http://hooks.example.com"
	for name, tc := range map[string]struct {
		callout webhooks.Callout
		want    string
	}{
		"a point nobody declared": {r.on("auth.magicLink.beforeRequest"), "the plugin magiclink declares it"},
		"an after point":          {r.on(hooks.HookSignUpAfter), `phase "after"`},
		"a failed point":          {r.on(hooks.HookSignUpFailed), `phase "failed"`},
		"a transaction point":     {r.on(hooks.HookUserBeforeCreate), "database transaction"},
		"a plain http URL":        {badURL, "not an absolute https URL"},
		"no secret":               {missing, "Options.Callouts[1].Secret"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := bootWebhooks(t, r.on(hooks.HookSignInBefore), tc.callout)
			assert.ErrorContains(t, err, tc.want)
			assert.ErrorContains(t, err, "Callouts[1]")
			assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
		})
	}
	assert.Empty(t, r.got())
}

// Boot sends the events that wait in the table, and Close ends the request that
// a target doesn't answer. Its event is due at once for the next process.
func TestWebhooksSendEventsUntilClose(t *testing.T) {
	r := newHookReceiver(t, "")
	hanging := make(chan struct{})
	hangs := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body) // until then the server doesn't see that the client is gone
		close(hanging)
		<-req.Context().Done()
	}))
	defer hangs.Close()

	reg := dbschema.NewRegistry()
	require.NoError(t, webhooks.New(webhooks.Options{}).Declare(&core.PluginInitContext{Schemas: reg}))
	model, _ := reg.LookupModel(webhooks.OutboxTable)
	rowOf := func(target, body string) behemoth.Model {
		row, now := model.New(), time.Now().UTC()
		require.NoError(t, row.(interface{ FromMap(map[string]any) error }).FromMap(map[string]any{"id": webhook.NewID(), "target": target,
			"point": "data.user.created", "body": body, "attempts": 0, "next_attempt_at": now, "created_at": now}))
		return row
	}
	var cut behemoth.Model
	app, err := bootWebhooksWith(t, webhooks.Options{Events: map[string]webhooks.EventTarget{
		"crm": eventTarget(r.URL, hooks.HookUserDeleted), "hangs": eventTarget(hangs.URL, hooks.HookUserDeleted),
	}}, func(db behemoth.Database, _ *sql.DB) {
		require.NoError(t, db.Create(context.Background(), rowOf("crm", `{"n":1}`)))
		cut = rowOf("hangs", `{"n":2}`)
		require.NoError(t, db.Create(context.Background(), cut))
	})
	require.NoError(t, err)
	<-hanging
	require.Eventually(t, func() bool { return len(r.got()) == 1 }, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, `{"n":1}`, r.got()[0])

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	require.NoError(t, app.inst.Close(ctx))
	assert.GreaterOrEqual(t, time.Since(start), 5*time.Second)
	rows, err := app.ac.DB.FindMany(ctx, model, clause.Expression{}, nil)
	require.NoError(t, err)
	require.Len(t, rows, 1, "the delivered event's row is gone")
	assert.Equal(t, cut.PrimaryKeyField(), rows[0].PrimaryKeyField())
	columns, err := rows[0].(interface {
		ToMap() (map[string]any, error)
	}).ToMap()
	require.NoError(t, err)
	assert.Equal(t, 1, columns["attempts"])
	assert.WithinDuration(t, time.Now(), columns["next_attempt_at"].(time.Time), 4*time.Second, "due, and not after its lease")
	assert.True(t, columns["next_attempt_at"].(time.Time).Before(time.Now()))
}

// Boot refuses an event target that can't work, and names it.
func TestWebhooksBootChecksTheTargets(t *testing.T) {
	r := newHookReceiver(t, "")
	good := eventTarget(r.URL, hooks.HookUserCreated, hooks.HookSignInAfter, hooks.HookSignInFailed)
	noSecret := good
	noSecret.Secret = crypto.StaticSecretSource{Current: 1}
	for want, broken := range map[string]webhooks.EventTarget{
		`Options.Events["crm"].Secret: `:                      noSecret,
		`Options.Events["crm"].URL`:                           eventTarget("http://crm.example.com", hooks.HookUserCreated),
		"use data.user.created":                               eventTarget(r.URL, hooks.HookUserAfterCreate),
		`"auth.signIn.before", a before point`:                eventTarget(r.URL, hooks.HookSignInBefore),
		"the plugin magiclink declares it":                    eventTarget(r.URL, "auth.magicLink.afterRequest"),
		`"auth.signedIn.after", which is not declared: no ho`: eventTarget(r.URL, "auth.signedIn.after"),
	} {
		_, err := bootWebhooksWith(t, webhooks.Options{Events: map[string]webhooks.EventTarget{"billing": good, "crm": broken}}, nil)
		assert.ErrorContains(t, err, want)
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
	}
}

// Without the outbox, Boot fails when there is an event target: every sign-up
// would fail later. Callouts don't need the table.
func TestWebhooksBootNeedsTheOutboxForEvents(t *testing.T) {
	r := newHookReceiver(t, `{"action":"continue"}`)
	drop := func(_ behemoth.Database, db *sql.DB) {
		_, err := db.Exec("DROP TABLE " + webhooks.OutboxTable)
		require.NoError(t, err)
	}
	_, err := bootWebhooksWith(t, webhooks.Options{Events: map[string]webhooks.EventTarget{"crm": eventTarget(r.URL, hooks.HookUserCreated)}}, drop)
	assert.ErrorContains(t, err, "the table webhook_outbox doesn't exist: generate and apply the migration that creates it")
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
	_, err = bootWebhooksWith(t, webhooks.Options{Callouts: []webhooks.Callout{r.on(hooks.HookSignUpBefore)}}, drop)
	assert.NoError(t, err)
}

// declaredPoints is a core.HookCatalog that keeps what is declared.
type declaredPoints struct {
	core.HookCatalog
	defs []core.HookPointDef
}

func (d *declaredPoints) Declare(def core.HookPointDef) error {
	d.defs = append(d.defs, def)
	return nil
}
func (d *declaredPoints) Lookup(core.HookPoint) (core.HookPointDef, bool) {
	return core.HookPointDef{}, false
}

// For a point of a Behemoth plugin that isn't in use, the error names the
// plugin. A plugin or a group of points added later needs an entry in the
// webhooks plugin.
func TestWebhooksNamesThePluginOfAMissingPoint(t *testing.T) {
	constructors := newPlugins()
	constructors["oauth"] = func() core.Plugin { return oauth.New(oauth.Options{}) }
	n := 0
	for name, newPlugin := range constructors {
		points := &declaredPoints{}
		ic := declarationsFailing(&faults{})
		ic.Hooks = points
		p := newPlugin()
		require.NoError(t, p.Declare(ic), name)
		for _, def := range points.defs {
			n++
			hook := webhooks.New(webhooks.Options{Callouts: []webhooks.Callout{{Point: def.Point}}})
			require.NoError(t, hook.Declare(&core.PluginInitContext{Hooks: &declaredPoints{}, Schemas: dbschema.NewRegistry()}))
			assert.ErrorContains(t, hook.Register(nil), "the plugin "+name+" declares it", def.Point)
		}
	}
	assert.Greater(t, n, 40)
}

// A callout can't run inside a database transaction: the before points that
// core declares and the store fires are the ones that start with "data.".
func TestWebhooksRefusesEveryTransactionPoint(t *testing.T) {
	app, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	var refused []core.HookPoint
	for _, def := range app.Hooks.All() {
		callout := webhooks.Callout{Point: def.Point, URL: "https://hooks.example.com", Secret: hookSource()}
		if def.Phase == core.BeforeHookPhase && (webhooks.Options{Callouts: []webhooks.Callout{callout}}).Validate() != nil {
			refused = append(refused, def.Point)
		}
	}
	assert.ElementsMatch(t, []core.HookPoint{hooks.HookUserBeforeCreate, hooks.HookUserBeforeUpdate, hooks.HookUserBeforeDelete}, refused)
}
