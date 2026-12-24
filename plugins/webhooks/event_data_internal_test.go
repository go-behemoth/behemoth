package webhooks

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/schema"
)

// at is a time that isn't in UTC. The bodies are.
var at = time.Date(2026, 12, 24, 11, 30, 0, 0, time.FixedZone("CET", 3600))

// eventUser is a user with a public and a private column from plugins.
func eventUser() *models.User {
	u := &models.User{ID: "u-1", Email: "ada@example.com", Firstname: "Ada", Lastname: "Lovelace", EmailVerified: true, CreatedAt: at.UTC(), UpdatedAt: at.UTC()}
	u.SetExtra("username", "ada")
	u.SetExtra("internal_note", "left-out")
	return u
}

const eventUserJSON = `{"id":"u-1","email":"ada@example.com","firstname":"Ada","lastname":"Lovelace","email_verified":true,"image_url":"",
	"created_at":"2026-12-24T10:30:00Z","updated_at":"2026-12-24T10:30:00Z","username":"ada"}`

// eventSession has a value in every column. The ones that an event must not
// hold say so.
func eventSession(state models.SessionState) *models.Session {
	return &models.Session{ID: "s-1", UserID: "u-1", LookupHash: "left-out", TokenHash: "left-out", KeyVersion: 77, State: state, ExpiresAt: at,
		LastActiveAt: at, FreshAt: at, Factors: []string{"left-out"}, IPAddress: "left-out", UserAgent: "left-out", ImpersonatorID: "left-out", Version: 77}
}

func eventPlugin() *Plugin {
	users := models.UserTableSchema()
	users.Columns = append(users.Columns, schema.Column{Name: "username", Type: schema.ColTypeString, Public: true},
		schema.Column{Name: "internal_note", Type: schema.ColTypeString})
	p := New(Options{RedactKeys: []string{"pin"}})
	p.public = schema.NewPublicView([]schema.Table{users})
	return p
}

// row is a model without an event of its own.
type row struct{ outboxRow }

func (*row) SchemaName() string   { return "invoices" }
func (*row) PrimaryKeyField() any { return 42 }

// about is a result that names its subject.
type about struct{ Token string }

func (*about) AuditSubject() (string, string) { return "users", "u-2" }

// The data of each kind of result, compared as a whole: a field that is added
// to a body by accident fails the test.
func TestResultData(t *testing.T) {
	p := eventPlugin()
	revoked := eventSession(models.SessionRevoked)
	revoked.RevokedReason = "user_logout"
	token := &models.Token{ID: "t-1", Kind: "magic_link", Subject: "u-1", LookupHash: "left-out", TokenHash: "left-out", KeyVersion: 77,
		ExpiresAt: at, MetadataJSON: behemoth.M{"redirect": "left-out"}}
	lasting := &models.Token{ID: "t-2", Kind: "api_key", Subject: 7}
	columns := behemoth.M{hooks.HookValueColumns: []string{"email", "internal_note"}, hooks.HookValueUserID: "u-1"}
	signIn := &core.SignInResult{User: eventUser(), Session: eventSession(models.SessionPending), RawToken: "left-out", Method: "emailpassword"}
	user := `{"type":"users","id":"u-1"}`

	for name, tc := range map[string]struct {
		point  core.HookPoint
		values behemoth.M
		result any
		want   string
	}{
		"a user":                     {hooks.HookUserCreated, nil, eventUser(), `{"user":` + eventUserJSON + `}`},
		"an updated user":            {hooks.HookUserUpdated, columns, eventUser(), `{"user":` + eventUserJSON + `,"changed":["email","internal_note"]}`},
		"no changed column":          {hooks.HookUserUpdated, nil, eventUser(), `{"user":` + eventUserJSON + `,"changed":[]}`},
		"a user after another write": {hooks.HookSignUpAfter, columns, eventUser(), `{"user":` + eventUserJSON + `}`},
		"a session": {hooks.HookSessionAfterCreate, nil, eventSession(models.SessionActive),
			`{"session":{"id":"s-1","user_id":"u-1","state":"active","expires_at":"2026-12-24T10:30:00Z","revoked_reason":""}}`},
		"a revoked session": {hooks.HookSessionAfterRevoke, nil, revoked,
			`{"session":{"id":"s-1","user_id":"u-1","state":"revoked","expires_at":"2026-12-24T10:30:00Z","revoked_reason":"user_logout"}}`},
		"a token":                   {hooks.HookTokenConsumed, nil, token, `{"token":{"id":"t-1","kind":"magic_link","subject":"u-1","expires_at":"2026-12-24T10:30:00Z"}}`},
		"a token without an expiry": {hooks.HookTokenAfterIssue, nil, lasting, `{"token":{"id":"t-2","kind":"api_key","subject":"7","expires_at":null}}`},
		"a token without a subject": {hooks.HookTokenAfterIssue, nil, &models.Token{ID: "t-3"}, `{"token":{"id":"t-3","kind":"","subject":"","expires_at":null}}`},
		"a sign-in that waits": {hooks.HookSignInAfter, nil, signIn, `{"user":` + eventUserJSON + `,"method":"emailpassword",
			"session":{"id":"s-1","user_id":"u-1","state":"pending","expires_at":"2026-12-24T10:30:00Z","revoked_reason":""}}`},
		"a result with a subject": {"auth.x.after", columns, &about{Token: "left-out"}, `{"subject":{"type":"users","id":"u-2"}}`},
		"another model":           {"auth.x.after", columns, &row{outboxRow{Body: "left-out"}}, `{"subject":{"type":"invoices","id":"42"}}`},
		"a sign-out":              {hooks.HookSignOutAfter, columns, nil, `{"subject":` + user + `}`},
		"another result":          {"auth.x.after", columns, "left-out", `{"subject":` + user + `}`},
		"no subject":              {"auth.x.after", nil, "left-out", `{"subject":null}`},
		"no user":                 {hooks.HookSignUpAfter, columns, (*models.User)(nil), `{"subject":` + user + `}`},
		"no sign-in":              {hooks.HookSignInAfter, columns, (*core.SignInResult)(nil), `{"subject":` + user + `}`},
		"half a sign-in":          {hooks.HookSignInAfter, nil, &core.SignInResult{User: eventUser(), RawToken: "left-out"}, `{"subject":` + user + `}`},
	} {
		t.Run(name, func(t *testing.T) {
			data, err := p.resultData(tc.point, tc.values, tc.result)
			require.NoError(t, err)
			body, err := eventBody(tc.point, at, data)
			require.NoError(t, err)
			assert.JSONEq(t, fmt.Sprintf(`{"type":%q,"timestamp":"2026-12-24T10:30:00Z","data":%s}`, tc.point, tc.want), body)
			assert.NotContains(t, body, "left-out")
		})
	}

	p.public = schema.NewPublicView(nil)
	for _, result := range []any{eventUser(), signIn} {
		_, err := p.resultData(hooks.HookSignInAfter, nil, result)
		assert.Error(t, err, "a user that can't be told apart into public and private columns isn't sent")
	}
}

func TestFailureData(t *testing.T) {
	p := eventPlugin()
	values := behemoth.M{hooks.HookValueUserID: "u-1"}
	for name, tc := range map[string]struct {
		values behemoth.M
		reason core.FailureReason
		want   string
	}{
		"a wrong password": {values, core.FailureReason{Code: "invalid_credentials", SubjectType: "users", SubjectID: "u-2", Cause: errors.New("left-out")},
			`{"code":"invalid_credentials","cause_code":"","subject":{"type":"users","id":"u-2"},"metadata":{}}`},
		"the operation's user": {values, core.FailureReason{Code: "user_exists"},
			`{"code":"user_exists","cause_code":"","subject":{"type":"users","id":"u-1"},"metadata":{}}`},
		"a rejection of an unknown user": {nil, core.FailureReason{Code: core.FailureRejectedByHook,
			Cause:    fmt.Errorf("wrapped: %w", errs.NewForbidden("op", "disposable_email", "left-out")),
			Metadata: behemoth.M{"email": "ada@example.com", "password": "left-out", "pin": "left-out", "device": behemoth.M{"name": "phone", "token": "left-out"}}},
			`{"code":"rejected_by_hook","cause_code":"disposable_email","subject":null,"metadata":{"email":"ada@example.com","device":{"name":"phone"}}}`},
	} {
		t.Run(name, func(t *testing.T) {
			data, err := p.failureData(tc.values, tc.reason)
			require.NoError(t, err)
			body, err := eventBody(hooks.HookSignInFailed, at, data)
			require.NoError(t, err)
			assert.JSONEq(t, `{"type":"auth.signIn.failed","timestamp":"2026-12-24T10:30:00Z","data":`+tc.want+`}`, body)
			assert.NotContains(t, body, "left-out")
		})
	}
	_, err := p.failureData(nil, core.FailureReason{Metadata: behemoth.M{"left-out": make(chan int)}})
	assert.Error(t, err)
	_, err = eventBody("auth.x.after", at, behemoth.M{"x": func() {}})
	assert.Error(t, err)
}
