package messaging_test

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/messaging"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/outbound"
	"github.com/go-behemoth/behemoth/schema"
	"github.com/go-behemoth/behemoth/secretsource"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/go-behemoth/behemoth/webhook"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	signingSecret = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"

	// The credentials of the test's messages, which no error and no log line
	// may hold.
	rawToken = "t0ken-value"
	rawCode  = "c0de-123456"
	link     = "https://app.example.com/auth?token=" + rawToken
)

var expiry = time.Date(2026, 12, 18, 11, 30, 0, 0, time.FixedZone("CET", 3600))

// ada is a user with a public and a private column from plugins.
func ada() *models.User {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	u := &models.User{ID: "u-1", Email: "ada@example.com", Firstname: "Ada", Lastname: "Lovelace",
		EmailVerified: true, CreatedAt: at, UpdatedAt: at}
	u.SetExtra("username", "ada")
	u.SetExtra("internal_note", "private-column")
	return u
}

// publicView is the view of a users table with the two columns of ada.
func publicView() schema.PublicView {
	users := models.UserTableSchema()
	users.Columns = append(users.Columns,
		schema.Column{Name: "username", Type: schema.ColTypeString, Public: true},
		schema.Column{Name: "internal_note", Type: schema.ColTypeString})
	return schema.NewPublicView([]schema.Table{users})
}

// receiver is an HTTPS server that answers with status. It checks the
// signature of each request, and keeps the bodies.
type receiver struct {
	srv    *httptest.Server
	status int

	mu     sync.Mutex
	bodies [][]byte
}

func newReceiver(t *testing.T, status int) *receiver {
	t.Helper()
	r := &receiver{status: status}
	r.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		if err := webhook.Verify(req.Header, body, time.Now(), signingSecret); err != nil {
			t.Errorf("the receiver refuses the request: %v", err)
		}
		r.mu.Lock()
		r.bodies = append(r.bodies, body)
		r.mu.Unlock()
		w.WriteHeader(r.status)
		_, _ = w.Write(body) // an answer that repeats the credential
	}))
	t.Cleanup(r.srv.Close)
	return r
}

// body returns the only body the receiver got.
func (r *receiver) body(t *testing.T) []byte {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	require.Len(t, r.bodies, 1)
	return r.bodies[0]
}

func (r *receiver) options() messaging.PostOptions {
	return messaging.PostOptions{
		URL:        r.srv.URL + "/messages?key=in-query",
		Secret:     source(signingSecret),
		HTTPClient: outbound.NewClient(outbound.Options{Transport: r.srv.Client().Transport}, nil),
	}
}

func (r *receiver) mail(t *testing.T) *messaging.MailPoster {
	t.Helper()
	p, err := messaging.NewMailPoster(r.options(), publicView(), nil)
	require.NoError(t, err)
	return p
}

func (r *receiver) sms(t *testing.T) *messaging.SMSPoster {
	t.Helper()
	p, err := messaging.NewSMSPoster(r.options(), publicView(), nil)
	require.NoError(t, err)
	return p
}

func source(secret string) crypto.SecretSource {
	return crypto.StaticSecretSource{Secrets: map[int]string{1: secret}, Current: 1}
}

// mailOf returns a message of kind as its plugin fills it in.
func mailOf(kind core.MailKind) core.MailMessage {
	msg := core.MailMessage{Kind: kind, To: "ada@example.com", ExpiresAt: expiry, User: ada(), Metadata: behemoth.M{"locale": "en"}}
	switch kind {
	case core.MailPasswordChanged:
		msg.ExpiresAt, msg.Metadata = time.Time{}, nil
	case core.MailTwoFactorSetup, core.MailTwoFactorCode:
		msg.Code = rawCode
	case core.MailEmailChange, core.MailEmailChangeNotice:
		msg.Data = behemoth.M{"old_email": "ada@example.com", "new_email": "ada@new.example.com"}
		if kind == core.MailEmailChange {
			msg.To = "ada@new.example.com"
		}
		fallthrough
	default:
		msg.URL, msg.Token = link, rawToken
	}
	return msg
}

func smsOf(kind core.SMSKind) core.SMSMessage {
	return core.SMSMessage{Kind: kind, To: "+14155550123", Code: rawCode, ExpiresAt: expiry, User: ada(), Metadata: behemoth.M{"locale": "en"}}
}

// kindsIn returns the values of the constants of type typeName that file, a
// file of package core, declares.
func kindsIn(t *testing.T, file, typeName string) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "../core/"+file, nil, 0)
	require.NoError(t, err)
	var kinds []string
	ast.Inspect(f, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		if id, ok := spec.Type.(*ast.Ident); ok && id.Name == typeName {
			for _, v := range spec.Values {
				kind, err := strconv.Unquote(v.(*ast.BasicLit).Value)
				require.NoError(t, err)
				kinds = append(kinds, kind)
			}
		}
		return true
	})
	require.NotEmpty(t, kinds)
	return kinds
}

// savedBodies reads the body of each kind from a file in testdata.
func savedBodies(t *testing.T, file string) map[string]map[string]any {
	t.Helper()
	content, err := os.ReadFile("testdata/" + file)
	require.NoError(t, err)
	var bodies map[string]map[string]any
	require.NoError(t, json.Unmarshal(content, &bodies))
	return bodies
}

// requireBody compares body with the saved one. Its timestamp has to be a
// UTC time between before and now.
func requireBody(t *testing.T, want map[string]any, body []byte, before time.Time) {
	t.Helper()
	var got map[string]any
	require.NoError(t, json.Unmarshal(body, &got))
	at, err := time.Parse(time.RFC3339Nano, fmt.Sprint(got["timestamp"]))
	require.NoError(t, err)
	assert.Equal(t, time.UTC, at.Location())
	assert.False(t, at.Before(before) || at.After(time.Now()), "timestamp %s", at)
	got["timestamp"] = "<now>"
	assert.Equal(t, want, got)
}

// Each kind core declares reaches the receiver, signed, with the body saved
// in testdata. A receiver's code depends on these bodies: add a key to them,
// and never change or remove one.
func TestMailPosterPostsEachKind(t *testing.T) {
	saved := savedBodies(t, "mail_bodies.json")
	kinds := kindsIn(t, "mail.go", "MailKind")
	assert.Len(t, saved, len(kinds))
	for _, kind := range kinds {
		t.Run(kind, func(t *testing.T) {
			require.Contains(t, saved, kind, "save the body of the new kind in testdata")
			r, before := newReceiver(t, http.StatusAccepted), time.Now()
			require.NoError(t, r.mail(t).Send(context.Background(), mailOf(core.MailKind(kind))))
			requireBody(t, saved[kind], r.body(t), before)
		})
	}
}

func TestSMSPosterPostsEachKind(t *testing.T) {
	saved := savedBodies(t, "sms_bodies.json")
	kinds := kindsIn(t, "sms.go", "SMSKind")
	assert.Len(t, saved, len(kinds))
	for _, kind := range kinds {
		t.Run(kind, func(t *testing.T) {
			require.Contains(t, saved, kind, "save the body of the new kind in testdata")
			r, before := newReceiver(t, http.StatusAccepted), time.Now()
			require.NoError(t, r.sms(t).Send(context.Background(), smsOf(core.SMSKind(kind))))
			requireBody(t, saved[kind], r.body(t), before)
		})
	}
}

// A message with nothing but its kind has every key all the same: null for
// the user and the expiry, and empty objects and strings for the rest.
func TestPostersSendEveryKeyOfAnEmptyMessage(t *testing.T) {
	r, before := newReceiver(t, http.StatusOK), time.Now()
	require.NoError(t, r.mail(t).Send(context.Background(), core.MailMessage{Kind: "invoice"}))
	requireBody(t, map[string]any{"type": "mail.invoice", "timestamp": "<now>", "data": map[string]any{
		"kind": "invoice", "to": "", "url": "", "token": "", "code": "",
		"expires_at": nil, "user": nil, "data": map[string]any{}, "metadata": map[string]any{},
	}}, r.body(t), before)

	r, before = newReceiver(t, http.StatusOK), time.Now()
	require.NoError(t, r.sms(t).Send(context.Background(), core.SMSMessage{Kind: "alert"}))
	requireBody(t, map[string]any{"type": "sms.alert", "timestamp": "<now>", "data": map[string]any{
		"kind": "alert", "to": "", "code": "", "expires_at": nil, "user": nil, "metadata": map[string]any{},
	}}, r.body(t), before)
}

// A receiver that refuses a message fails the send. Neither the error nor the
// log line of a background send holds a token, a code, or the URL's query,
// although the receiver's answer repeats the message.
func TestPostersKeepCredentialsOutOfErrorsAndLogs(t *testing.T) {
	r := newReceiver(t, http.StatusServiceUnavailable)
	tel, rec := telemetrytest.New()
	opts := r.options()
	opts.HTTPClient = outbound.NewClient(outbound.Options{Transport: r.srv.Client().Transport}, tel)
	mail, err := messaging.NewMailPoster(opts, publicView(), tel)
	require.NoError(t, err)
	sms, err := messaging.NewSMSPoster(opts, publicView(), tel)
	require.NoError(t, err)

	ctx := context.Background()
	mailErr := mail.Send(ctx, mailOf(core.MailMagicLink))
	assert.EqualError(t, mailErr, "messaging.MailPoster: webhook.Poster: POST "+r.srv.URL+"/messages answered 503")
	smsErr := sms.Send(ctx, smsOf(core.SMSSignIn))
	assert.EqualError(t, smsErr, "messaging.SMSPoster: webhook.Poster: POST "+r.srv.URL+"/messages answered 503")

	mailer := messaging.NewMailer(core.MailConfig{Sender: mail}, tel)
	require.NoError(t, mailer.SendAsync(ctx, mailOf(core.MailMagicLink)))
	require.NoError(t, mailer.SendAsync(ctx, mailOf(core.MailTwoFactorCode)))
	require.NoError(t, mailer.Close(ctx))
	texter := messaging.NewSMS(core.SMSConfig{Sender: sms}, tel)
	require.NoError(t, texter.SendAsync(ctx, smsOf(core.SMSSignIn)))
	require.NoError(t, texter.Close(ctx))

	require.Len(t, rec.Logger.Entries(), 3)
	recorded := fmt.Sprintf("%+v", rec.Logger.Entries())
	for _, span := range rec.Tracer.Spans() {
		recorded += fmt.Sprintf("%v %v", span.Attrs(), span.Err())
	}
	for _, credential := range []string{rawToken, rawCode, "in-query", signingSecret} {
		assert.NotContains(t, recorded, credential)
	}
}

// A message that can't be encoded, or whose user's table isn't declared, is
// an error, and nothing is sent.
func TestPostersReportAMessageTheyCannotBuild(t *testing.T) {
	r := newReceiver(t, http.StatusOK)
	ctx := context.Background()
	bad := behemoth.M{"callback": func() {}}
	assert.ErrorContains(t, r.mail(t).Send(ctx, core.MailMessage{Metadata: bad}), "messaging.MailPoster: encode the message")
	assert.ErrorContains(t, r.sms(t).Send(ctx, core.SMSMessage{Metadata: bad}), "messaging.SMSPoster: encode the message")

	noUsers := schema.NewPublicView(nil)
	mail, err := messaging.NewMailPoster(r.options(), noUsers, nil)
	require.NoError(t, err)
	err = mail.Send(ctx, mailOf(core.MailMagicLink))
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
	assert.ErrorContains(t, err, "messaging.MailPoster: ")
	sms, err := messaging.NewSMSPoster(r.options(), noUsers, nil)
	require.NoError(t, err)
	err = sms.Send(ctx, smsOf(core.SMSSignIn))
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
	assert.ErrorContains(t, err, "messaging.SMSPoster: ")
	assert.Empty(t, r.bodies)
}

// CheckSecret reports a secret the posts can't be signed with, before any
// message.
func TestPostersCheckTheSecret(t *testing.T) {
	r := newReceiver(t, http.StatusOK)
	ctx := context.Background()
	assert.NoError(t, r.mail(t).CheckSecret(ctx))
	assert.NoError(t, r.sms(t).CheckSecret(ctx))

	opts := r.options()
	opts.Secret = secretsource.Variable{Name: "UNSET_WEBHOOK_SECRET", Lookup: func(string) (string, bool) { return "", false }}
	mail, err := messaging.NewMailPoster(opts, publicView(), nil)
	require.NoError(t, err, "the constructor doesn't load the secret")
	err = mail.CheckSecret(ctx)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
	assert.ErrorContains(t, err, "messaging.MailPoster: webhook.Poster: load the signing secret: secretsource.Variable: UNSET_WEBHOOK_SECRET is not set")
	sms, err := messaging.NewSMSPoster(opts, publicView(), nil)
	require.NoError(t, err)
	assert.ErrorContains(t, sms.CheckSecret(ctx), "messaging.SMSPoster: webhook.Poster: load the signing secret")
	assert.Empty(t, r.bodies)
}

// Validate and both constructors report each problem, without the URL.
func TestPostOptionsValidate(t *testing.T) {
	valid := messaging.PostOptions{URL: "https://messages.example.com/mail?key=in-query", Secret: source(signingSecret)}
	require.NoError(t, valid.Validate())
	valid.URL = "http://localhost:8080/mail"
	require.NoError(t, valid.Validate())

	cases := map[string]struct {
		change func(*messaging.PostOptions)
		want   string
	}{
		"no URL":                {func(o *messaging.PostOptions) { o.URL = "" }, "PostOptions.URL is empty"},
		"a relative URL":        {func(o *messaging.PostOptions) { o.URL = "/in-query" }, "PostOptions.URL is not an absolute https URL"},
		"http to another host":  {func(o *messaging.PostOptions) { o.URL = "http://messages.example.com/?key=in-query" }, "PostOptions.URL is not an absolute https URL"},
		"a password in the URL": {func(o *messaging.PostOptions) { o.URL = "https://u:in-query@messages.example.com/" }, "PostOptions.URL is not an absolute https URL"},
		"no secret":             {func(o *messaging.PostOptions) { o.Secret = nil }, "PostOptions.Secret is nil"},
		"a timeout below zero":  {func(o *messaging.PostOptions) { o.Timeout = -time.Nanosecond }, "PostOptions.Timeout is negative: -1ns"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			opts := valid
			c.change(&opts)
			_, mailErr := messaging.NewMailPoster(opts, publicView(), nil)
			_, smsErr := messaging.NewSMSPoster(opts, publicView(), nil)
			for _, err := range []error{opts.Validate(), mailErr, smsErr} {
				assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
				assert.ErrorContains(t, err, c.want)
				assert.NotContains(t, err.Error(), "in-query")
			}
		})
	}

	_, err := messaging.NewMailPoster(valid, nil, nil)
	assert.ErrorContains(t, err, "messaging.NewMailPoster: no public view")
	_, err = messaging.NewSMSPoster(valid, nil, nil)
	assert.ErrorContains(t, err, "messaging.NewSMSPoster: no public view")
}

// Without an HTTPClient, Timeout bounds the post, and the post is a span on
// the telemetry given.
func TestPosterBuildsItsClient(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) }) // runs first: Close waits for the handler

	tel, rec := telemetrytest.New()
	p, err := messaging.NewMailPoster(messaging.PostOptions{URL: srv.URL, Secret: source(signingSecret), Timeout: 50 * time.Millisecond}, publicView(), tel)
	require.NoError(t, err)
	assert.ErrorIs(t, p.Send(context.Background(), mailOf(core.MailMagicLink)), context.DeadlineExceeded)
	assert.Len(t, rec.Tracer.Named(telemetry.SpanOutboundRequest), 1)
}

// A section of a configuration file fills the options.
func TestPostOptionsDecodeFromAFileSection(t *testing.T) {
	var opts messaging.PostOptions
	require.NoError(t, config.Decode(map[string]any{
		"url":     "https://messages.example.com/mail",
		"secret":  map[string]any{"env": "MAIL_WEBHOOK_SECRET"},
		"timeout": "10s",
	}, &opts, config.With(secretsource.Decode)))
	assert.Equal(t, messaging.PostOptions{
		URL:     "https://messages.example.com/mail",
		Secret:  secretsource.Variable{Name: "MAIL_WEBHOOK_SECRET"},
		Timeout: 10 * time.Second,
	}, opts)
	assert.NoError(t, opts.Validate())
}

// A signing secret in a directory is rotated without a refused message: while
// the directory holds both versions, a receiver with either one accepts what
// both senders post.
func TestPostersSignUnderEachVersionOfADirectory(t *testing.T) {
	const newSecret = "whsec_AAECAwQFBgcICQoLDA0ODxAREhMUFRYX"
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content+"\n"), 0o600))
	}
	write("1", signingSecret)
	write("current", "1")

	var accepts []string // which of the two secrets each request is signed with
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		found := ""
		for name, secret := range map[string]string{"old ": signingSecret, "new ": newSecret} {
			if webhook.Verify(r.Header, body, time.Now(), secret) == nil {
				found += name
			}
		}
		accepts = append(accepts, found)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	var opts messaging.PostOptions
	require.NoError(t, config.Decode(map[string]any{
		"url": srv.URL, "secret": map[string]any{"dir": dir},
	}, &opts, config.With(secretsource.Decode)))
	mail, err := messaging.NewMailPoster(opts, publicView(), nil)
	require.NoError(t, err)
	sms, err := messaging.NewSMSPoster(opts, publicView(), nil)
	require.NoError(t, err)
	// signed posts one mail and one SMS, and checks which secrets verify both.
	signed := func(step string, old, renewed bool) {
		t.Helper()
		accepts = nil
		require.NoError(t, mail.Send(t.Context(), mailOf(core.MailMagicLink)), step)
		require.NoError(t, sms.Send(t.Context(), smsOf(core.SMSSignIn)), step)
		require.Len(t, accepts, 2, step)
		for _, found := range accepts {
			assert.Equal(t, old, strings.Contains(found, "old "), "%s: the old secret", step)
			assert.Equal(t, renewed, strings.Contains(found, "new "), "%s: the new secret", step)
		}
	}
	signed("before the rotation", true, false)
	write("2", newSecret)
	signed("version 2 staged", true, true)
	write("current", "2")
	signed("version 2 current", true, true)
	require.NoError(t, os.Remove(filepath.Join(dir, "1")))
	signed("version 1 removed", false, true)
}

// TestPostOptionsKeys compares the keys of PostOptions in a configuration
// file with the saved list. A file that uses a key fails at start once the
// key is renamed or removed, so a change to this list needs a CHANGELOG
// entry.
func TestPostOptionsKeys(t *testing.T) {
	keys, err := config.Keys(messaging.PostOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"secret", "timeout", "url"}, keys)
}
