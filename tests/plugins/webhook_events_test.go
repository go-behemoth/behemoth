package plugins_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/plugins/emailverification"
	"github.com/go-behemoth/behemoth/plugins/magiclink"
	"github.com/go-behemoth/behemoth/plugins/oauth"
	"github.com/go-behemoth/behemoth/plugins/phonenumber"
	"github.com/go-behemoth/behemoth/plugins/twofactor"
	"github.com/go-behemoth/behemoth/plugins/username"
	"github.com/go-behemoth/behemoth/plugins/webhooks"
	dbschema "github.com/go-behemoth/behemoth/schema"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	"github.com/go-behemoth/behemoth/tests/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// marked sets every string that v holds, at any depth, to a marker that names
// its field, such as "<Session.TokenHash>". name is v's own.
func marked(v reflect.Value, name string) {
	marker := "<" + name + ">"
	switch v.Kind() {
	case reflect.String:
		v.SetString(marker)
	case reflect.Interface:
		if v.NumMethod() == 0 {
			v.Set(reflect.ValueOf(marker))
		}
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		marked(v.Elem(), name)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		marked(v.Index(0), name)
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		key, value := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		marked(key, name+".key")
		marked(value, name)
		v.SetMapIndex(key, value)
	case reflect.Struct:
		if t, ok := v.Addr().Interface().(*time.Time); ok {
			*t = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
			return
		}
		for i := range v.NumField() {
			if field := v.Type().Field(i); field.IsExported() {
				marked(v.Field(i), v.Type().Name()+"."+field.Name)
			}
		}
	}
}

// Fields that an event may hold, by the result it is about.
var (
	userFields    = []string{"User.ID", "User.Email", "User.Firstname", "User.Lastname", "User.ImageUrl"}
	sessionFields = []string{"Session.ID", "Session.UserID", "Session.State", "Session.RevokedReason"}
	tokenFields   = []string{"Token.ID", "Token.Kind", "Token.Subject"}
	signInFields  = slices.Concat(userFields, sessionFields, []string{"SignInResult.Method"})
)

// eventResults has the result of each after point that core and the plugins
// declare, and the fields of it that an event may hold. A nil result is one
// that the point doesn't have. The points of user writes are not here: the
// test writes a user for those.
var eventResults = map[core.HookPoint]struct {
	result any
	fields []string
}{
	hooks.HookSignUpAfter:            {&models.User{}, userFields},
	hooks.HookSignInAfter:            {&core.SignInResult{}, signInFields},
	hooks.HookSignOutAfter:           {nil, nil},
	hooks.HookSessionAfterCreate:     {&models.Session{}, sessionFields},
	hooks.HookSessionAfterRevoke:     {&models.Session{}, sessionFields},
	hooks.HookSessionTokenAfterIssue: {&core.SessionToken{}, []string{"SessionToken.UserID"}},
	hooks.HookTokenAfterIssue:        {&models.Token{}, tokenFields},
	hooks.HookTokenConsumed:          {&models.Token{}, tokenFields},

	emailpassword.HookPasswordAfterSet:       {&models.User{}, userFields},
	emailpassword.HookResetRequestAfter:      {&emailpassword.ResetRequestResult{}, []string{"ResetRequestResult.UserID"}},
	emailpassword.HookResetAfter:             {&models.User{}, userFields},
	emailverification.HookSendAfter:          {&emailverification.SendResult{}, []string{"SendResult.UserID"}},
	emailverification.HookVerifyAfter:        {&models.User{}, userFields},
	emailverification.HookChangeRequestAfter: {&emailverification.ChangeResult{}, []string{"ChangeResult.UserID"}},
	emailverification.HookChangeConfirmAfter: {&models.User{}, userFields},
	emailverification.HookChangeRevertAfter:  {&models.User{}, userFields},
	magiclink.HookRequestAfter:               {&magiclink.LinkResult{}, []string{"LinkResult.UserID"}},
	oauth.HookBeginAfter:                     {&oauth.BeginResult{}, nil},
	oauth.HookLinkAfter:                      {&oauth.LinkResult{}, []string{"LinkResult.UserID"}},
	oauth.HookUnlinkAfter:                    {&oauth.UnlinkResult{}, []string{"UnlinkResult.UserID"}},
	phonenumber.HookSendAfter:                {&phonenumber.SendResult{}, []string{"SendResult.UserID"}},
	phonenumber.HookVerifyAfter:              {&models.User{}, userFields},
	phonenumber.HookResetAfter:               {&models.User{}, userFields},
	twofactor.HookEnableAfter:                {&twofactor.EnableResult{}, []string{"EnableResult.UserID"}},
	twofactor.HookDisableAfter:               {&twofactor.DisableResult{}, []string{"DisableResult.UserID"}},
	twofactor.HookSendAfter:                  {&twofactor.SendResult{}, []string{"SendResult.UserID"}},
	twofactor.HookRegenerateAfter:            {&twofactor.RegenerateResult{}, []string{"RegenerateResult.UserID"}},
	twofactor.HookVerifyAfter:                {&core.SignInResult{}, signInFields},
}

// No event holds a credential, whichever point it is on. The points come from
// the catalog, so a point that a plugin adds fails the test until its result is
// in eventResults, and so does a field that starts to reach a receiver.
func TestNoEventHoldsACredential(t *testing.T) {
	passwords := emailpassword.New(emailpassword.Options{Reset: emailpassword.ResetOptions{LinkURL: "https://app.example.com/auth/reset"}})
	plugins := func() []core.Plugin {
		constructors := newPlugins()
		return []core.Plugin{passwords, constructors["emailverification"](), constructors["magiclink"](), constructors["twofactor"](),
			username.New(passwords, username.Options{}), phonenumber.New(passwords, phonenumber.Options{PasswordReset: true}),
			oauth.New(oauth.Options{CustomProviders: []oauth.Provider{&fakeProvider{id: "google"}}, CallbackURL: "https://app.example.com/cb"})}
	}
	note := dbschema.Field[string]{Table: models.UserTable, Name: "internal_note"} // private, as a column is by default
	declared, err := engine.Prepare(plugins(), engine.PrepareConfig{})
	require.NoError(t, err)
	r := newHookReceiver(t, "")
	phases := map[core.HookPoint]core.HookPhase{}
	var points []core.HookPoint
	for _, def := range declared.Hooks.All() {
		target := webhooks.Options{Events: map[string]webhooks.EventTarget{"crm": eventTarget(r.URL, def.Point)}}
		if def.Phase != core.BeforeHookPhase && target.Validate() == nil { // not a point inside a transaction
			points, phases[def.Point] = append(points, def.Point), def.Phase
		}
	}
	require.Greater(t, len(points), 40)

	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "events.db")+"?_foreign_keys=on&_busy_timeout=10000&_txlock=immediate")
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	prepared, err := engine.Prepare(append(plugins(), webhooks.New(webhooks.Options{Events: map[string]webhooks.EventTarget{"crm": eventTarget(r.URL, points...)}})), engine.PrepareConfig{
		Schema: func(reg dbschema.Registry) error {
			return reg.ExtendColumn(note.Contribution(dbschema.Column{Type: dbschema.ColTypeString, Nullable: true}))
		},
	})
	require.NoError(t, err)
	testutils.MigrateApp(t, db, prepared)
	inst, err := testutils.Boot(t, context.Background(), prepared, sqliteAdapter.NewSQLiteAdapter(db, prepared.Resolver), engine.BootConfig{
		Crypto: crypto.Config{Secrets: crypto.StaticSecretSource{Secrets: map[int]string{1: strings.Repeat("5d", 32)}, Current: 1}},
		Mail:   core.MailConfig{Sender: &outbox{}}, SMS: core.SMSConfig{Sender: &texts{}},
	})
	require.NoError(t, err)

	// A failure's cause and metadata can hold what was typed.
	failure := core.FailureReason{Code: "refused", SubjectType: models.UserTable, SubjectID: "<subject>",
		Cause: fmt.Errorf("<cause>: %w", errs.NewForbidden("op", "cause_code", "<public message>")),
		Metadata: behemoth.M{"email": "<email>", "password": "<password>", "newPassword": "<new password>",
			"nested": behemoth.M{"token": "<token>", "list": []any{behemoth.M{"client_secret": "<client secret>"}}}}}
	want := map[string][]string{}
	for _, point := range points {
		hctx := &core.HookContext{Ctx: context.Background(), Auth: inst.Auth, Values: behemoth.M{hooks.HookValueUserID: "<operation's user>"}}
		if phases[point] == core.FailedHookPhase {
			require.NoError(t, inst.Auth.Dispatcher.Fail(hctx, point, failure))
			want[string(point)] = []string{"subject", "email"}
			continue
		}
		if point == hooks.HookUserCreated || point == hooks.HookUserUpdated || point == hooks.HookUserDeleted {
			continue
		}
		after, ok := eventResults[point]
		if !assert.True(t, ok, "%s has no result in eventResults", point) {
			continue
		}
		want[string(point)] = after.fields
		if after.result != nil {
			marked(reflect.ValueOf(after.result).Elem(), reflect.TypeOf(after.result).Elem().Name())
		}
		if len(after.fields) == 0 {
			want[string(point)] = []string{"operation's user"}
		}
		require.NoError(t, inst.Auth.Dispatcher.RunAfter(hctx, point, after.result))
	}

	// The three points of user writes, with a private column that holds a
	// marker.
	user := &models.User{Email: "ada@example.com", Firstname: "<User.Firstname>"}
	require.NoError(t, note.Set(user, "<note>"))
	require.NoError(t, inst.Auth.Store.CreateUser(context.Background(), user))
	_, err = inst.Auth.Store.UpdateUser(context.Background(), user.ID, behemoth.M{"internal_note": "<another note>"})
	require.NoError(t, err)
	require.NoError(t, inst.Auth.Store.DeleteUser(context.Background(), user.ID))
	for _, point := range []core.HookPoint{hooks.HookUserCreated, hooks.HookUserUpdated, hooks.HookUserDeleted} {
		want[string(point)] = []string{"User.Firstname"}
	}

	delivered := func() bool {
		rows, err := db.Query("SELECT 1 FROM " + webhooks.OutboxTable)
		require.NoError(t, err)
		defer rows.Close()
		return !rows.Next() && rows.Err() == nil
	}
	require.Eventually(t, delivered, 30*time.Second, 10*time.Millisecond)
	marker := regexp.MustCompile(`<([^<>]+)>`)
	got := map[string][]string{}
	for _, body := range r.got() {
		var event struct {
			Type string
			Data any
		}
		require.NoError(t, json.Unmarshal([]byte(body), &event))
		var text strings.Builder
		encoder := json.NewEncoder(&text)
		encoder.SetEscapeHTML(false)
		require.NoError(t, encoder.Encode(event.Data))
		// A point can have more than one event: the handlers of the plugins
		// run too, and one sends a link after a sign-up.
		if got[event.Type] == nil {
			got[event.Type] = []string{}
		}
		for _, found := range marker.FindAllStringSubmatch(text.String(), -1) {
			if !slices.Contains(got[event.Type], found[1]) {
				got[event.Type] = append(got[event.Type], found[1])
			}
		}
		if event.Type == string(hooks.HookUserUpdated) {
			assert.Contains(t, text.String(), `"changed":["internal_note"]`, "the name, as in the audit event")
		} else {
			assert.NotContains(t, text.String(), "internal_note")
		}
	}
	for point, fields := range want {
		assert.ElementsMatch(t, fields, got[point], point)
	}
	assert.Len(t, got, len(want))
}

// The events of the flows, as a receiver gets them: a sign-up, a sign-in that
// waits for a second factor, a sign-in with a wrong password, and a sign-up
// that another receiver refused.
func TestWebhooksSendTheEventsOfFlows(t *testing.T) {
	refuses := newHookReceiver(t, `{"action":"continue"}`)
	r := newHookReceiver(t, "")
	app, err := bootWebhooksWith(t, webhooks.Options{
		Callouts: []webhooks.Callout{refuses.on(hooks.HookSignUpBefore)},
		Events: map[string]webhooks.EventTarget{"crm": eventTarget(r.URL, hooks.HookUserCreated, hooks.HookSignUpAfter, hooks.HookSignUpFailed,
			hooks.HookSignInAfter, hooks.HookSignInFailed, hooks.HookSignOutAfter)},
	}, nil)
	require.NoError(t, err)
	// next returns the data of the next n events, by type.
	seen := 0
	next := func(n int) map[string]map[string]any {
		t.Helper()
		require.Eventually(t, func() bool { return len(r.got()) >= seen+n }, 10*time.Second, 5*time.Millisecond)
		events := map[string]map[string]any{}
		for _, body := range r.got()[seen:] {
			var event struct {
				Type      string
				Timestamp time.Time
				Data      map[string]any
			}
			require.NoError(t, json.Unmarshal([]byte(body), &event))
			assert.WithinDuration(t, time.Now(), event.Timestamp, time.Minute)
			for _, secret := range []string{password, app.lastToken} {
				if secret != "" {
					assert.NotContains(t, body, secret)
				}
			}
			events[event.Type] = event.Data
			seen++
		}
		require.Len(t, events, n)
		return events
	}
	at := func(data map[string]any, keys ...string) any {
		var value any = data
		for _, key := range keys {
			value = value.(map[string]any)[key]
		}
		return value
	}

	user, ctx, _ := app.signedIn(t, "ada@example.com") // a sign-up and a sign-in
	events := next(3)
	assert.Equal(t, user.ID, at(events["data.user.created"], "user", "id"))
	assert.Equal(t, "ada@example.com", at(events["auth.signUp.after"], "user", "email"))
	assert.Equal(t, "active", at(events["auth.signIn.after"], "session", "state"))
	assert.Equal(t, "emailpassword", events["auth.signIn.after"]["method"])

	app.enableTOTP(t, ctx)
	result, err := app.passwords.SignIn(context.Background(), emailpassword.EmailAndPasswordCredentials{Email: "ada@example.com", Password: password})
	require.NoError(t, err)
	signIn := next(1)["auth.signIn.after"]
	assert.Equal(t, "pending", at(signIn, "session", "state"), "the user is not signed in yet")
	assert.Equal(t, result.Session.ID, at(signIn, "session", "id"))

	status, _ := app.post(t, "/sign-in/email", `{"email":"ada@example.com","password":"wrong horse"}`)
	assert.Equal(t, http.StatusUnauthorized, status)
	status, _ = app.post(t, "/sign-in/email", `{"email":"eve@example.com","password":"wrong horse"}`)
	assert.Equal(t, http.StatusUnauthorized, status)
	require.Eventually(t, func() bool { return len(r.got()) >= seen+2 }, 10*time.Second, 5*time.Millisecond)
	failures := strings.Join(r.got()[seen:], "\n")
	seen += 2
	assert.Contains(t, failures, `"code":"invalid_credentials"`)
	assert.Contains(t, failures, `"subject":{"id":"`+user.ID+`","type":"users"}`)
	assert.Contains(t, failures, `"metadata":{"email":"eve@example.com"}`)
	assert.NotContains(t, failures, "wrong horse")

	refuses.say(`{"action":"reject","code":"disposable_email","message":"Use another email address."}`)
	status, _ = app.post(t, "/sign-up/email", adaSignUp)
	assert.Equal(t, http.StatusForbidden, status)
	failed := next(1)["auth.signUp.failed"]
	assert.Equal(t, "rejected_by_hook", failed["code"])
	assert.Equal(t, "disposable_email", failed["cause_code"])
}
