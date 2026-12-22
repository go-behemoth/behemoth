package messaging_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/identity"
	"github.com/go-behemoth/behemoth/messaging"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/plugins/magiclink"
	"github.com/go-behemoth/behemoth/plugins/phonenumber"
	"github.com/go-behemoth/behemoth/schema"
	"github.com/go-behemoth/behemoth/secretsource"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	"github.com/go-behemoth/behemoth/tests/testutils"
	"github.com/go-behemoth/behemoth/webhook"
)

const (
	signingSecret = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"
	otherSecret   = "whsec_AAECAwQFBgcICQoLDA0ODxAREhMUFRYX"
	number        = "+14155550101"
)

// message is what the receiver reads of a posted message.
type message struct {
	Type string `json:"type"`
	Data struct {
		To    string         `json:"to"`
		Token string         `json:"token"`
		Code  string         `json:"code"`
		User  map[string]any `json:"user"`
	} `json:"data"`
}

// receiver is the operator's service: an HTTPS server that takes a message
// only when its signature was made with secret, and answers 401 otherwise.
type receiver struct {
	srv    *httptest.Server
	secret string

	mu       sync.Mutex
	accepted []message
	refused  int // requests whose signature was not made with secret
}

func newReceiver(t *testing.T, secret string) *receiver {
	t.Helper()
	r := &receiver{secret: secret}
	r.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			http.Error(w, "unreadable body", http.StatusBadRequest)
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if err := webhook.Verify(req.Header, body, time.Now(), r.secret); err != nil {
			if !errors.Is(err, webhook.ErrSignature) {
				t.Errorf("the receiver refuses the request for another reason: %v", err)
			}
			r.refused++
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		var msg message
		if err := json.Unmarshal(body, &msg); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		r.accepted = append(r.accepted, msg)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

// last returns the newest message, which has to be the n-th accepted.
func (r *receiver) last(t *testing.T, n int) message {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	require.Len(t, r.accepted, n)
	return r.accepted[n-1]
}

// counts returns how many requests the receiver accepted and refused.
func (r *receiver) counts() (accepted, refused int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.accepted), r.refused
}

type app struct {
	links  *magiclink.Plugin
	phones *phonenumber.Plugin
	user   *models.User
}

// bootWithPosters boots the magic link and phone number plugins with a mail
// and an SMS poster as their senders, and a user who holds number. The
// posters are configured by a file, as in a program without code for them.
// Only the receiver's test certificate is set in code.
func bootWithPosters(t *testing.T, r *receiver) app {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()

	// The output of "behemoth secret generate -webhook", mounted as a file.
	secretPath := filepath.Join(dir, "webhook-secret")
	require.NoError(t, os.WriteFile(secretPath, []byte(signingSecret+"\n"), 0o600))
	var file map[string]any
	require.NoError(t, yaml.Unmarshal(fmt.Appendf(nil, `
mail:
  url: %[1]s/mail
  secret: {file: %[2]s}
sms:
  url: %[1]s/sms
  secret: {file: %[2]s}
  timeout: 5s
`, r.srv.URL, secretPath), &file))
	var mailOpts, smsOpts messaging.PostOptions
	require.NoError(t, config.Decode(file["mail"], &mailOpts, config.With(secretsource.Decode)))
	require.NoError(t, config.Decode(file["sms"], &smsOpts, config.With(secretsource.Decode)))
	mailOpts.HTTPClient, smsOpts.HTTPClient = r.srv.Client(), r.srv.Client()

	passwords := emailpassword.New(emailpassword.Options{})
	a := app{
		links:  magiclink.New(magiclink.Options{WaitForSend: true, LinkURL: "https://app.example.com/auth/magic"}),
		phones: phonenumber.New(passwords, phonenumber.Options{WaitForSend: true}),
	}
	prepared, err := engine.Prepare([]core.Plugin{passwords, a.links, a.phones}, engine.PrepareConfig{})
	require.NoError(t, err)
	public := schema.NewPublicView(prepared.Schemas.All())
	mail, err := messaging.NewMailPoster(mailOpts, public, nil)
	require.NoError(t, err)
	sms, err := messaging.NewSMSPoster(smsOpts, public, nil)
	require.NoError(t, err)

	db, err := sql.Open("sqlite3", "file:"+filepath.Join(dir, "post.db")+"?_foreign_keys=on")
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	testutils.MigrateApp(t, db, prepared)
	_, err = testutils.Boot(t, ctx, prepared, sqliteAdapter.NewSQLiteAdapter(db, prepared.Resolver), engine.BootConfig{
		Crypto: crypto.Config{
			Secrets:  crypto.StaticSecretSource{Secrets: map[int]string{1: strings.Repeat("ef", 32)}, Current: 1},
			Password: &crypto.Params{Memory: 8, Iterations: 1, Parallelism: 1},
		},
		Mail: core.MailConfig{Sender: mail},
		SMS:  core.SMSConfig{Sender: sms},
	})
	require.NoError(t, err)

	a.user, err = passwords.SignUp(ctx, emailpassword.SignUpRequest{Email: "ada@example.com", Password: "correct horse battery"})
	require.NoError(t, err)
	_, err = a.phones.SetPhoneNumber(identity.WithCaller(ctx, identity.System("test-admin")), a.user.ID, number)
	require.NoError(t, err)
	return a
}

// A magic link and a sign-in code reach the receiver as signed posts, and
// what it reads from them signs the user in.
func TestPostedMessagesSignAUserIn(t *testing.T) {
	ctx := context.Background()
	r := newReceiver(t, signingSecret)
	a := bootWithPosters(t, r)

	_, err := a.links.RequestLink(ctx, magiclink.LinkRequest{Email: "ada@example.com"})
	require.NoError(t, err)
	mail := r.last(t, 1)
	assert.Equal(t, "mail.magic_link", mail.Type)
	assert.Equal(t, "ada@example.com", mail.Data.To)
	assert.Equal(t, a.user.ID, mail.Data.User["id"])
	byLink, err := a.links.Verify(ctx, magiclink.VerifyRequest{Token: mail.Data.Token})
	require.NoError(t, err)
	assert.Equal(t, a.user.ID, byLink.User.ID)
	assert.NotEmpty(t, byLink.RawToken)

	code, err := a.phones.SendCode(ctx, phonenumber.SendRequest{PhoneNumber: number})
	require.NoError(t, err)
	require.True(t, code.Sent, code.Reason)
	sms := r.last(t, 2)
	assert.Equal(t, "sms.sign_in", sms.Type)
	assert.Equal(t, number, sms.Data.To)
	assert.Equal(t, a.user.ID, sms.Data.User["id"])
	byCode, err := a.phones.SignInWithCode(ctx, phonenumber.SignInWithCodeRequest{PhoneNumber: number, Code: sms.Data.Code})
	require.NoError(t, err)
	assert.Equal(t, a.user.ID, byCode.User.ID)
	assert.NotEmpty(t, byCode.RawToken)

	_, refused := r.counts()
	assert.Zero(t, refused)
}

// A receiver with another secret tells the requests apart from its own: it
// refuses them by their signature, and the flows report that nothing was
// sent.
func TestAReceiverWithAnotherSecretRefusesTheMessages(t *testing.T) {
	ctx := context.Background()
	r := newReceiver(t, otherSecret)
	a := bootWithPosters(t, r)

	link, err := a.links.RequestLink(ctx, magiclink.LinkRequest{Email: "ada@example.com"})
	require.NoError(t, err)
	assert.False(t, link.Sent)
	assert.Equal(t, magiclink.ReasonSendFailed, link.Reason)
	code, err := a.phones.SendCode(ctx, phonenumber.SendRequest{PhoneNumber: number})
	require.NoError(t, err)
	assert.False(t, code.Sent)
	assert.Equal(t, phonenumber.ReasonSendFailed, code.Reason)

	accepted, refused := r.counts()
	assert.Zero(t, accepted)
	assert.Equal(t, 2, refused)
}
