package webhooks_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/identity"
	"github.com/go-behemoth/behemoth/plugins/webhooks"
	"github.com/go-behemoth/behemoth/schema"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/go-behemoth/behemoth/webhook"
)

func secretOf(b byte) string {
	return webhook.SecretPrefix + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32))
}

func secret(b byte) crypto.SecretSource {
	return crypto.StaticSecretSource{Secrets: map[int]string{1: secretOf(b)}, Current: 1}
}

// received is one request that a receiver got.
type received struct {
	header http.Header
	body   []byte
}

// receiver is a server that keeps its requests and answers each with answer,
// which gets the number of the request, from 1.
type receiver struct {
	url string
	mu  sync.Mutex
	got []received
}

func newReceiver(t *testing.T, answer func(w http.ResponseWriter, n int)) *receiver {
	t.Helper()
	r := &receiver{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.got = append(r.got, received{req.Header.Clone(), body})
		n := len(r.got)
		r.mu.Unlock()
		answer(w, n)
	}))
	t.Cleanup(srv.Close)
	r.url = srv.URL + "/hook"
	return r
}

func (r *receiver) requests() []received {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]received(nil), r.got...)
}

// says answers every request with status 200 and body.
func says(body string) func(http.ResponseWriter, int) {
	return func(w http.ResponseWriter, _ int) { _, _ = io.WriteString(w, body) }
}

// catalog is a core.HookCatalog of points and their phases.
type catalog map[core.HookPoint]core.HookPhase

func (c catalog) Declare(core.HookPointDef) error { return errors.New("the plugin declares no points") }
func (c catalog) All() []core.HookPointDef        { return nil }
func (c catalog) Lookup(point core.HookPoint) (core.HookPointDef, bool) {
	phase, ok := c[point]
	return core.HookPointDef{Point: point, Phase: phase}, ok
}

// declaring returns what Prepare gives Declare, with c as the catalog.
func declaring(c core.HookCatalog) *core.PluginInitContext {
	return &core.PluginInitContext{Hooks: c, Schemas: schema.NewRegistry()}
}

var points = catalog{
	hooks.HookSignUpBefore: core.BeforeHookPhase, hooks.HookSignInBefore: core.BeforeHookPhase,
	hooks.HookSignInCredentialsVerified: core.BeforeHookPhase, hooks.HookSignUpAfter: core.AfterHookPhase,
	hooks.HookSignInFailed: core.FailedHookPhase, hooks.HookUserCreated: core.AfterHookPhase, hooks.HookUserAfterCreate: core.AfterHookPhase, hooks.HookUserBeforeUpdate: core.BeforeHookPhase,
}

// registry is a core.HookRegistry that keeps the handlers of before points.
type registry struct {
	core.HookRegistry
	handlers map[core.HookPoint]core.BeforeHookFunc
	opts     *core.HookOptions
	err      error
}

func (r *registry) OnBefore(point core.HookPoint, fn core.BeforeHookFunc, opts *core.HookOptions) error {
	if r.handlers[point] != nil {
		return errors.New("a second handler on one point")
	}
	r.handlers[point], r.opts = fn, opts
	return r.err
}

func (r *registry) OnAfter(core.HookPoint, core.AfterHookFunc, *core.HookOptions) error { return r.err }
func (r *registry) OnFailed(core.HookPoint, core.FailedHookFunc, *core.HookOptions) error {
	return r.err
}

// booted is a plugin after the steps of a start.
type booted struct {
	handlers map[core.HookPoint]core.BeforeHookFunc
	rec      *telemetrytest.Recorder
}

func boot(t *testing.T, opts webhooks.Options) *booted {
	t.Helper()
	p := webhooks.New(opts)
	reg := &registry{handlers: map[core.HookPoint]core.BeforeHookFunc{}}
	require.NoError(t, p.Declare(declaring(points)))
	require.NoError(t, p.Register(reg))
	tel, rec := telemetrytest.New()
	require.NoError(t, p.Init(&core.AuthContext{Telemetry: tel}))
	return &booted{handlers: reg.handlers, rec: rec}
}

// call runs the handler on point.
func (b *booted) call(ctx context.Context, point core.HookPoint, payload behemoth.M) (behemoth.M, error) {
	return b.handlers[point](&core.HookContext{Ctx: ctx, Point: point}, payload)
}

// one boots a plugin with one callout on point to url.
func one(t *testing.T, point core.HookPoint, url string, change ...func(*webhooks.Callout)) *booted {
	t.Helper()
	c := webhooks.Callout{Point: point, URL: url, Secret: secret(1)}
	for _, fn := range change {
		fn(&c)
	}
	return boot(t, webhooks.Options{Callouts: []webhooks.Callout{c}})
}

func continues(c *webhooks.Callout) { c.OnFailure = webhooks.OnFailureContinue }

func signUp() behemoth.M {
	return behemoth.M{"email": "ada@example.com", "password": "hunter2", "firstname": "ada"}
}

// profile is a payload value that is neither a map nor a list.
type profile struct {
	Name   string `json:"name"`
	Secret string `json:"client_secret"`
	hidden string
}

// The request is signed, and its body is the envelope with the payload, the
// names of what was left out, and the caller. No credential is in it, at any
// depth and in any type.
func TestCalloutRequest(t *testing.T) {
	r := newReceiver(t, says(`{"action":"continue"}`))
	b := boot(t, webhooks.Options{
		Callouts:   []webhooks.Callout{{Point: hooks.HookSignUpBefore, URL: r.url + "?key=in-query", Secret: secret(1)}},
		RedactKeys: []string{"pin"},
	})
	payload := func() behemoth.M {
		return behemoth.M{
			"email": "ada@example.com", "password": "hunter2-a", "Pin": "hunter2-b", "age": 36, "big": int64(9007199254740993), "none": nil,
			"metadata": map[string]any{
				"locale": "en",
				"items":  []any{map[string]any{"new_password": "hunter2-c", "n": 1.5}, []any{behemoth.M{"token": "hunter2-d"}}},
			},
			"labels":  map[string]string{"color": "red", "session_token": "hunter2-e"},
			"profile": &profile{Name: "ada", Secret: "hunter2-f", hidden: "hunter2-g"},
		}
	}
	in := payload()
	caller := identity.SignedIn(identity.SessionRef{ID: "s1", UserID: "u1", State: "active"}, identity.Peer{Transport: "http", IPAddress: "203.0.113.7", UserAgent: "curl/8"})
	before := time.Now()
	out, err := b.call(identity.WithCaller(t.Context(), caller), hooks.HookSignUpBefore, in)
	require.NoError(t, err)
	assert.Equal(t, payload(), out, "the operation keeps its credentials")
	assert.Equal(t, payload(), in, "the payload is not changed in place")

	got := r.requests()
	require.Len(t, got, 1)
	assert.NoError(t, webhook.Verify(got[0].header, got[0].body, time.Now(), secretOf(1)))
	assert.NotContains(t, string(got[0].body), "hunter2")

	var body map[string]any
	require.NoError(t, json.Unmarshal(got[0].body, &body))
	at, err := time.Parse(time.RFC3339, body["timestamp"].(string))
	require.NoError(t, err)
	assert.WithinRange(t, at, before.Add(-time.Second), time.Now().Add(time.Second))
	delete(body, "timestamp")
	rest, err := json.Marshal(body)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"type": "auth.signUp.before",
		"data": {
			"payload": {
				"email": "ada@example.com", "age": 36, "big": 9007199254740993, "none": null,
				"metadata": {"locale": "en", "items": [{"n": 1.5}, [{}]]},
				"labels": {"color": "red"},
				"profile": {"name": "ada"}
			},
			"redacted": ["Pin", "labels.session_token", "metadata.items[0].new_password", "metadata.items[1][0].token", "password", "profile.client_secret"],
			"caller": {"type": "user", "id": "u1", "ip_address": "203.0.113.7", "user_agent": "curl/8"}
		}
	}`, string(rest))
	assert.Contains(t, string(got[0].body), "9007199254740993", "a number keeps its digits")
	assert.EqualValues(t, 1, b.rec.Metrics.Count(telemetry.MetricWebhookCallouts,
		behemoth.M{telemetry.AttrPoint: "auth.signUp.before", telemetry.AttrResult: "continue"}))
}

// Without a caller and without credentials, every key of the body is there
// all the same.
func TestCalloutRequestHasEveryKey(t *testing.T) {
	r := newReceiver(t, says(`{"action":"continue"}`))
	_, err := one(t, hooks.HookSignInBefore, r.url).call(t.Context(), hooks.HookSignInBefore, nil)
	require.NoError(t, err)
	assert.Contains(t, string(r.requests()[0].body),
		`"data":{"payload":{},"redacted":[],"caller":{"type":"anonymous","id":"","ip_address":"","user_agent":""}}`)
}

// A returned key replaces its value or is added, and every other key stays.
func TestCalloutChangesThePayload(t *testing.T) {
	for name, tc := range map[string]struct {
		answer string
		want   behemoth.M
	}{
		"no payload":   {`{"action":"continue"}`, signUp()},
		"a null one":   {`{"action":"continue","payload":null}`, signUp()},
		"an empty one": {`{"action":"continue","payload":{}}`, signUp()},
		"changes": {`{"action":"continue","payload":{"firstname":"Ada","plan":{"seats":2},"lastname":null}}`, behemoth.M{
			"email": "ada@example.com", "password": "hunter2", "firstname": "Ada", "plan": map[string]any{"seats": 2.0}, "lastname": nil,
		}},
	} {
		t.Run(name, func(t *testing.T) {
			in := signUp()
			out, err := one(t, hooks.HookSignUpBefore, newReceiver(t, says(tc.answer)).url).call(t.Context(), hooks.HookSignUpBefore, in)
			require.NoError(t, err)
			assert.Equal(t, tc.want, out)
			assert.Equal(t, signUp(), in)
		})
	}
	t.Run("a point without a payload", func(t *testing.T) {
		out, err := one(t, hooks.HookSignUpBefore, newReceiver(t, says(`{"action":"continue","payload":{"firstname":"Ada"}}`)).url).call(t.Context(), hooks.HookSignUpBefore, nil)
		require.NoError(t, err)
		assert.Equal(t, behemoth.M{"firstname": "Ada"}, out)
	})
}

// A rejection is a forbidden error with the receiver's code and message, also
// when a failure would let the operation go on.
func TestCalloutRejects(t *testing.T) {
	r := newReceiver(t, says(`{"action":"reject","code":"disposable_email","message":"Use another email address."}`))
	b := one(t, hooks.HookSignUpBefore, r.url, continues)
	out, err := b.call(t.Context(), hooks.HookSignUpBefore, signUp())
	assert.Nil(t, out)
	de, ok := errors.AsType[*errs.DomainError](err)
	require.True(t, ok)
	assert.Equal(t, errs.CategoryForbidden, de.Category)
	assert.Equal(t, "disposable_email", de.Code)
	assert.Equal(t, "Use another email address.", de.PublicMessage)
	assert.True(t, errs.IsRejection(err))
	assert.Empty(t, b.rec.Logger.At(slog.LevelWarn), "a rejection is not a failure")
	assert.EqualValues(t, 1, b.rec.Metrics.Count(telemetry.MetricWebhookCallouts,
		behemoth.M{telemetry.AttrPoint: "auth.signUp.before", telemetry.AttrResult: "reject"}))
}

// checkFailure checks what a failed callout to answer does under both modes:
// refuse returns an unavailable error, continue returns the payload as it
// was, and each logs one warning that shows want and nothing of the payload,
// the query, or the answer.
func checkFailure(t *testing.T, point core.HookPoint, payload func() behemoth.M, answer func(http.ResponseWriter, int), want string, requests int, change ...func(*webhooks.Callout)) {
	t.Helper()
	for _, mode := range []webhooks.OnFailure{webhooks.OnFailureRefuse, webhooks.OnFailureContinue} {
		r := newReceiver(t, answer)
		b := one(t, point, r.url+"?key=in-query", append(change, func(c *webhooks.Callout) {
			c.OnFailure = mode
			if mode == webhooks.OnFailureRefuse {
				c.OnFailure = "" // the default
			}
		})...)
		out, err := b.call(t.Context(), point, payload())
		if mode == webhooks.OnFailureContinue {
			require.NoError(t, err)
			assert.Equal(t, payload(), out)
		} else {
			assert.Nil(t, out)
			assert.True(t, errs.IsCategory(err, errs.CategoryUnavailable), "%v", err)
			assert.True(t, errs.IsCode(err, webhooks.ErrorCodeHookUnavailable))
			assert.False(t, errs.IsRejection(err))
			assert.NotContains(t, err.Error(), "hunter2")
		}
		assert.Len(t, r.requests(), requests)
		lines := b.rec.Logger.At(slog.LevelWarn)
		require.Len(t, lines, 1)
		assert.Contains(t, lines[0].Fields[telemetry.FieldError], want)
		assert.Equal(t, r.url, lines[0].Fields["url"])
		assert.Equal(t, requests, lines[0].Fields["attempts"])
		assert.Equal(t, string(mode), lines[0].Fields["on_failure"])
		line, err := json.Marshal(lines[0].Fields)
		require.NoError(t, err)
		for _, private := range []string{"hunter2", "in-query", "ada@example.com", "from-answer"} {
			assert.NotContains(t, string(line), private)
		}
		assert.EqualValues(t, 1, b.rec.Metrics.Count(telemetry.MetricWebhookCallouts,
			behemoth.M{telemetry.AttrPoint: string(point), telemetry.AttrResult: "error"}))
	}
}

// Every answer that isn't a 200 with one of the three bodies is a failure,
// and one that no second attempt would change is sent once.
func TestCalloutFailures(t *testing.T) {
	status := func(code int) func(http.ResponseWriter, int) {
		return func(w http.ResponseWriter, _ int) {
			w.WriteHeader(code)
			_, _ = io.WriteString(w, `{"action":"continue"}`)
		}
	}
	for name, tc := range map[string]struct {
		answer func(http.ResponseWriter, int)
		want   string
	}{
		"202":                {status(202), "answered 202, not 200"},
		"307":                {status(307), "answered 307"},
		"403":                {status(403), "answered 403"},
		"500":                {status(500), "answered 500"},
		"no JSON":            {says(`from-answer`), "not a JSON object"},
		"empty":              {says(``), "not a JSON object"},
		"null":               {says(`null`), "not a JSON object"},
		"a list":             {says(`[{"action":"continue"}]`), "not a JSON object"},
		"two objects":        {says(`{"action":"continue"}{"action":"continue"}`), "not a JSON object"},
		"no action":          {says(`{"payload":{}}`), "action is not"},
		"an unknown action":  {says(`{"action":"from-answer"}`), "action is not"},
		"another case":       {says(`{"Action":"continue"}`), "action is not"},
		"a mistyped payload": {says(`{"action":"continue","from-answer":{}}`), `a key that the action "continue" doesn't take`},
		"a code to continue": {says(`{"action":"continue","code":"x"}`), "doesn't take"},
		"a payload list":     {says(`{"action":"continue","payload":["from-answer"]}`), "payload is not an object"},
		"no code":            {says(`{"action":"reject","message":"from-answer"}`), "without a code"},
		"a code in words":    {says(`{"action":"reject","code":"From-answer","message":"no"}`), "without a code"},
		"a long code":        {says(`{"action":"reject","code":"` + strings.Repeat("a", 65) + `","message":"no"}`), "without a code"},
		"no message":         {says(`{"action":"reject","code":"no","message":""}`), "without a message"},
		"a payload with it":  {says(`{"action":"reject","code":"no","message":"no","payload":{}}`), "doesn't take"},
		"the password":       {says(`{"action":"continue","payload":{"password":"from-answer"}}`), "left out of the request"},
		"another credential": {says(`{"action":"continue","payload":{"api_token":"from-answer"}}`), "left out of the request"},
		"a partial value":    {says(`{"action":"continue","payload":{"metadata":{"locale":"from-answer"}}}`), "left out of the request"},
		"too long":           {says(`{"action":"continue"}` + strings.Repeat(" ", 200<<10)), "longer than the limit"},
	} {
		t.Run(name, func(t *testing.T) {
			checkFailure(t, hooks.HookSignUpBefore, func() behemoth.M {
				m := signUp()
				m["metadata"] = map[string]any{"locale": "en", "secret": "hunter2"}
				return m
			}, tc.answer, tc.want, 1)
		})
	}
}

// An answer of exactly 200 KiB is taken.
func TestCalloutTakesAnAnswerAtTheLimit(t *testing.T) {
	const answer = `{"action":"continue"}`
	r := newReceiver(t, says(answer+strings.Repeat(" ", 200<<10-len(answer))))
	_, err := one(t, hooks.HookSignUpBefore, r.url).call(t.Context(), hooks.HookSignUpBefore, signUp())
	assert.NoError(t, err)
}

// hangUp closes the connection without a whole answer.
func hangUp(w http.ResponseWriter) {
	conn, _, _ := http.NewResponseController(w).Hijack()
	_ = conn.Close()
}

// A callout is sent again after a connection error, a 429 and a 503, up to
// three times in all. Its attempts have one id and one body.
func TestCalloutIsSentAgain(t *testing.T) {
	for name, fail := range map[string]func(http.ResponseWriter){
		"no answer": hangUp,
		"half an answer": func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, `{"action"`)
		},
		"429": func(w http.ResponseWriter) { w.WriteHeader(429) },
		"503": func(w http.ResponseWriter) { w.WriteHeader(503) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newReceiver(t, func(w http.ResponseWriter, n int) {
				if n < 3 {
					fail(w)
					return
				}
				says(`{"action":"continue","payload":{"firstname":"Ada"}}`)(w, n)
			})
			b := one(t, hooks.HookSignUpBefore, r.url)
			out, err := b.call(t.Context(), hooks.HookSignUpBefore, signUp())
			require.NoError(t, err)
			assert.Equal(t, "Ada", out["firstname"])
			got := r.requests()
			require.Len(t, got, 3)
			for _, req := range got {
				assert.Equal(t, got[0].header.Get(webhook.HeaderID), req.header.Get(webhook.HeaderID))
				assert.Equal(t, got[0].body, req.body)
				assert.NoError(t, webhook.Verify(req.header, req.body, time.Now(), secretOf(1)))
			}
			assert.Empty(t, b.rec.Logger.At(slog.LevelWarn))
			assert.EqualValues(t, 1, b.rec.Metrics.Count(telemetry.MetricWebhookCallouts, nil))

			_, err = b.call(t.Context(), hooks.HookSignUpBefore, signUp())
			require.NoError(t, err)
			assert.NotEqual(t, got[0].header.Get(webhook.HeaderID), r.requests()[3].header.Get(webhook.HeaderID), "each callout has its own id")
		})
	}
	t.Run("three times at most", func(t *testing.T) {
		t.Parallel()
		checkFailure(t, hooks.HookSignUpBefore, signUp, func(w http.ResponseWriter, _ int) { w.WriteHeader(503) }, "answered 503", 3)
	})
}

// Timeout bounds all the attempts together: no attempt starts, and no wait
// goes on, after it.
func TestCalloutTimeout(t *testing.T) {
	short := func(d time.Duration) func(*webhooks.Callout) {
		return func(c *webhooks.Callout) { c.Timeout = d }
	}
	t.Run("a slow receiver", func(t *testing.T) {
		slow := func(http.ResponseWriter, int) { time.Sleep(500 * time.Millisecond) }
		checkFailure(t, hooks.HookSignUpBefore, signUp, slow, context.DeadlineExceeded.Error(), 1, short(150*time.Millisecond))
	})
	t.Run("no time to try again", func(t *testing.T) {
		checkFailure(t, hooks.HookSignUpBefore, signUp, func(w http.ResponseWriter, _ int) { w.WriteHeader(503) }, "answered 503", 1, short(90*time.Millisecond))
	})
	t.Run("the caller gives up", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		r := newReceiver(t, func(w http.ResponseWriter, _ int) { cancel(); w.WriteHeader(503) })
		_, err := one(t, hooks.HookSignUpBefore, r.url).call(ctx, hooks.HookSignUpBefore, signUp())
		assert.True(t, errs.IsCode(err, webhooks.ErrorCodeHookUnavailable))
		assert.Len(t, r.requests(), 1)
	})
}

// A payload that can't be written as JSON fails the callout before a request.
func TestCalloutPayloadWithoutJSON(t *testing.T) {
	checkFailure(t, hooks.HookSignInBefore, func() behemoth.M { return behemoth.M{"notify": (chan int)(nil)} },
		says(`{"action":"continue"}`), `the payload's "notify" can't be written as JSON`, 0)
}

// On auth.signIn.credentialsVerified a receiver can ask for a second factor
// and can't turn one off. On another point the key is one like any other.
func TestCalloutStepUp(t *testing.T) {
	for name, tc := range map[string]struct {
		before any
		answer string
		want   any
	}{
		"asked for":     {nil, "true", true},
		"not asked for": {nil, "false", false},
		"turned off":    {true, "false", true},
		"kept on":       {true, "true", true},
	} {
		t.Run(name, func(t *testing.T) {
			payload := behemoth.M{"userID": "u1"}
			if tc.before != nil {
				payload[hooks.HookValueRequireStepUp] = tc.before
			}
			r := newReceiver(t, says(`{"action":"continue","payload":{"requireStepUp":`+tc.answer+`}}`))
			out, err := one(t, hooks.HookSignInCredentialsVerified, r.url).call(t.Context(), hooks.HookSignInCredentialsVerified, payload)
			require.NoError(t, err)
			assert.Equal(t, tc.want, out[hooks.HookValueRequireStepUp])
		})
	}
	for _, answer := range []string{`"true"`, "null", "1"} {
		checkFailure(t, hooks.HookSignInCredentialsVerified, func() behemoth.M { return behemoth.M{hooks.HookValueRequireStepUp: true} },
			says(`{"action":"continue","payload":{"requireStepUp":`+answer+`}}`), "requireStepUp to something other than true or false", 1)
	}
	out, err := one(t, hooks.HookSignUpBefore, newReceiver(t, says(`{"action":"continue","payload":{"requireStepUp":"x"}}`)).url).
		call(t.Context(), hooks.HookSignUpBefore, signUp())
	require.NoError(t, err)
	assert.Equal(t, "x", out[hooks.HookValueRequireStepUp])
}

// Callouts on one point run in the order of the options, each sees what the
// one before it changed, and a rejection ends the chain. A callout on another
// point doesn't run.
func TestCalloutsOnOnePoint(t *testing.T) {
	first := newReceiver(t, says(`{"action":"continue","payload":{"firstname":"Ada"}}`))
	other := newReceiver(t, says(`{"action":"continue"}`))
	second := newReceiver(t, says(`{"action":"reject","code":"no","message":"No."}`))
	third := newReceiver(t, says(`{"action":"continue"}`))
	b := boot(t, webhooks.Options{Callouts: []webhooks.Callout{
		{Point: hooks.HookSignUpBefore, URL: first.url, Secret: secret(1)},
		{Point: hooks.HookSignInBefore, URL: other.url, Secret: secret(1)},
		{Point: hooks.HookSignUpBefore, URL: second.url, Secret: secret(2)},
		{Point: hooks.HookSignUpBefore, URL: third.url, Secret: secret(1)},
	}})
	assert.Len(t, b.handlers, 2)
	_, err := b.call(t.Context(), hooks.HookSignUpBefore, signUp())
	assert.True(t, errs.IsCode(err, "no"))
	assert.Len(t, first.requests(), 1)
	require.Len(t, second.requests(), 1)
	assert.Contains(t, string(second.requests()[0].body), `"firstname":"Ada"`)
	assert.NoError(t, webhook.Verify(second.requests()[0].header, second.requests()[0].body, time.Now(), secretOf(2)))
	assert.Empty(t, third.requests())
	assert.Empty(t, other.requests())
}

// Register refuses a point that a callout or an event can't be on, and says
// which plugin declares one that is missing.
func TestRegisterChecksThePoint(t *testing.T) {
	for point, want := range map[core.HookPoint]string{
		"auth.signup.before":           "no hook point has this name",
		"auth.magicLink.beforeRequest": "the plugin magiclink declares it",
		hooks.HookSignUpAfter:          `a point of the phase "after"`,
	} {
		c := valid()
		c.Point = point
		p := webhooks.New(webhooks.Options{Callouts: []webhooks.Callout{valid(), c}})
		require.NoError(t, p.Declare(declaring(points)))
		err := p.Register(&registry{handlers: map[core.HookPoint]core.BeforeHookFunc{}})
		assert.ErrorContains(t, err, want)
		assert.ErrorContains(t, err, "Options.Callouts[1].Point")
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
	}

	registerEvents := func(names ...core.HookPoint) error {
		target := webhooks.EventTarget{URL: "https://crm.example.com", Secret: secret(1), Points: names}
		p := webhooks.New(webhooks.Options{Events: map[string]webhooks.EventTarget{"crm": target}})
		require.NoError(t, p.Declare(declaring(points)))
		return p.Register(&registry{handlers: map[core.HookPoint]core.BeforeHookFunc{}})
	}
	assert.NoError(t, registerEvents(hooks.HookUserCreated, hooks.HookSignUpAfter, hooks.HookSignInFailed))
	for point, want := range map[core.HookPoint]string{
		"auth.signup.after":           "no hook point has this name",
		"auth.magicLink.afterRequest": "the plugin magiclink declares it",
		hooks.HookSignUpBefore:        "a before point: an event is about something that has happened",
		hooks.HookUserBeforeUpdate:    "a before point: an event is about something that has happened",
		hooks.HookUserAfterCreate:     "which fires before the change has committed: use data.user.created",
	} {
		err := registerEvents(hooks.HookUserCreated, point)
		assert.ErrorContains(t, err, want)
		assert.ErrorContains(t, err, fmt.Sprintf(`Options.Events["crm"].Points[1] is %q`, point))
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
	}

	target := webhooks.EventTarget{URL: "https://crm.example.com", Secret: secret(1), Points: []core.HookPoint{hooks.HookSignUpAfter}}
	events := webhooks.New(webhooks.Options{Events: map[string]webhooks.EventTarget{"crm": target}})
	require.NoError(t, events.Declare(declaring(points)))
	noEvents := errors.New("the registry refuses")
	assert.ErrorIs(t, events.Register(&registry{err: noEvents}), noEvents)

	p := webhooks.New(webhooks.Options{Callouts: []webhooks.Callout{valid()}})
	require.NoError(t, p.Declare(declaring(points)))
	reg := &registry{handlers: map[core.HookPoint]core.BeforeHookFunc{}}
	require.NoError(t, p.Register(reg))
	assert.Equal(t, core.PriorityLow, reg.opts.Priority)
	refused := errors.New("refused")
	assert.ErrorIs(t, p.Register(&registry{handlers: map[core.HookPoint]core.BeforeHookFunc{}, err: refused}), refused)
}

// changing is a secret source whose secret a test changes.
type changing struct{ secret string }

func (s *changing) Load(context.Context) (map[int]string, int, error) {
	if s.secret == "" {
		return nil, 0, errors.New("no such file")
	}
	return map[int]string{1: s.secret}, 1, nil
}

// Init fails for a secret that can't be loaded or used, and doesn't show it.
// A new version signs the next request.
func TestSecretIsCheckedAtStartAndLoadedAgain(t *testing.T) {
	source := &changing{}
	r := newReceiver(t, says(`{"action":"continue"}`))
	opts := webhooks.Options{Callouts: []webhooks.Callout{valid(), {Point: hooks.HookSignUpBefore, URL: r.url, Secret: source}}}
	for value, want := range map[string]string{"": "no such file", "pasted-s3cret": "does not start with whsec_"} {
		source.secret = value
		err := webhooks.New(opts).Init(&core.AuthContext{})
		assert.ErrorContains(t, err, "Options.Callouts[1].Secret")
		assert.ErrorContains(t, err, want)
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
		assert.NotContains(t, err.Error(), "s3cret")
	}
	assert.Empty(t, r.requests())

	source.secret = secretOf(1)
	b := one(t, hooks.HookSignUpBefore, r.url, func(c *webhooks.Callout) { c.Secret = source })
	source.secret = secretOf(2)
	_, err := b.call(t.Context(), hooks.HookSignUpBefore, signUp())
	require.NoError(t, err)
	got := r.requests()[0]
	assert.NoError(t, webhook.Verify(got.header, got.body, time.Now(), secretOf(2)))

	source.secret = "pasted-s3cret"
	_, err = b.call(t.Context(), hooks.HookSignUpBefore, signUp())
	assert.True(t, errs.IsCode(err, webhooks.ErrorCodeHookUnavailable))
	assert.Len(t, r.requests(), 1)
	line := b.rec.Logger.At(slog.LevelWarn)[0].Fields
	assert.Equal(t, 1, line["attempts"], "a secret in the wrong form stays wrong")
	assert.NotContains(t, line[telemetry.FieldError], "s3cret")
}

// transport counts the requests that go through it.
type transport struct {
	mu sync.Mutex
	n  int
}

func (tr *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	tr.mu.Lock()
	tr.n++
	tr.mu.Unlock()
	return http.DefaultTransport.RoundTrip(req)
}

// The requests go through the application's client, and the callout's
// timeout replaces the client's own.
func TestCalloutUsesTheApplicationsClient(t *testing.T) {
	r := newReceiver(t, func(w http.ResponseWriter, n int) {
		time.Sleep(100 * time.Millisecond)
		says(`{"action":"continue"}`)(w, n)
	})
	tr := &transport{}
	client := &http.Client{Transport: tr, Timeout: 20 * time.Millisecond}
	c := valid()
	c.URL = r.url
	p := webhooks.New(webhooks.Options{Callouts: []webhooks.Callout{c}})
	reg := &registry{handlers: map[core.HookPoint]core.BeforeHookFunc{}}
	require.NoError(t, p.Declare(declaring(points)))
	require.NoError(t, p.Register(reg))
	require.NoError(t, p.Init(&core.AuthContext{HTTPClient: client}))
	_, err := reg.handlers[hooks.HookSignUpBefore](&core.HookContext{Ctx: t.Context(), Point: hooks.HookSignUpBefore}, signUp())
	require.NoError(t, err)
	assert.Equal(t, 1, tr.n)
	assert.Equal(t, 20*time.Millisecond, client.Timeout, "the client is not changed")
}
