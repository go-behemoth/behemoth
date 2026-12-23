package webhook_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/outbound"
	"github.com/go-behemoth/behemoth/webhook"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const messageBody = `{"token":"t0ken-value"}`

// request is one request a receiver got.
type request struct {
	method, path string
	header       http.Header
	body         []byte
}

// receiver is an HTTPS server that answers with answer, and keeps what it
// got.
type receiver struct {
	srv *httptest.Server
	mu  sync.Mutex
	got []request
}

func newReceiver(t *testing.T, answer http.HandlerFunc) *receiver {
	t.Helper()
	r := &receiver{}
	r.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.got = append(r.got, request{req.Method, req.URL.Path, req.Header.Clone(), body})
		r.mu.Unlock()
		answer(w, req)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *receiver) requests() []request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]request(nil), r.got...)
}

func (r *receiver) client(timeout time.Duration) *http.Client {
	return outbound.NewClient(outbound.Options{Transport: r.srv.Client().Transport, Timeout: timeout}, nil)
}

func (r *receiver) poster(t *testing.T, secret crypto.SecretSource) *webhook.Poster {
	t.Helper()
	p, err := webhook.NewPoster(r.srv.URL+"/mail?key=in-query", secret, r.client(0))
	require.NoError(t, err)
	return p
}

func status(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

func secrets(current int, versions map[int]string) crypto.SecretSource {
	return crypto.StaticSecretSource{Secrets: versions, Current: current}
}

func oneSecret() crypto.SecretSource { return secrets(1, map[int]string{1: secretOf(1)}) }

// Each post is a new message: a signed POST of the body as it is.
func TestPosterSignsEachPost(t *testing.T) {
	r := newReceiver(t, status(http.StatusNoContent))
	p := r.poster(t, oneSecret())
	before := time.Now().Unix()
	require.NoError(t, p.Post(context.Background(), []byte(messageBody)))
	require.NoError(t, p.Post(context.Background(), []byte(messageBody)))
	after := time.Now().Unix()

	got := r.requests()
	require.Len(t, got, 2)
	for _, req := range got {
		assert.Equal(t, http.MethodPost, req.method)
		assert.Equal(t, "/mail", req.path)
		assert.Equal(t, "application/json", req.header.Get("Content-Type"))
		assert.Equal(t, messageBody, string(req.body))
		sent, err := strconv.ParseInt(req.header.Get("webhook-timestamp"), 10, 64)
		require.NoError(t, err)
		assert.True(t, before <= sent && sent <= after, "the time of the attempt")
		assert.NoError(t, webhook.Verify(req.header, req.body, time.Now(), secretOf(1)))
		assert.ErrorIs(t, webhook.Verify(req.header, req.body, time.Now(), secretOf(2)), webhook.ErrSignature)
	}
	assert.NotEqual(t, got[0].header.Get("webhook-id"), got[1].header.Get("webhook-id"))
}

// The request holds a signature under every version, the current one first,
// and then from the newest to the oldest.
func TestPosterSignsUnderEveryVersion(t *testing.T) {
	r := newReceiver(t, status(http.StatusOK))
	p := r.poster(t, secrets(2, map[int]string{1: secretOf(1), 2: secretOf(2), 3: secretOf(3), 4: secretOf(4)}))
	require.NoError(t, p.Post(context.Background(), []byte(messageBody)))

	h := r.requests()[0].header
	sent, err := strconv.ParseInt(h.Get("webhook-timestamp"), 10, 64)
	require.NoError(t, err)
	want := webhook.Sign(h.Get("webhook-id"), time.Unix(sent, 0), []byte(messageBody),
		keyOf(t, secretOf(2)), keyOf(t, secretOf(4)), keyOf(t, secretOf(3)), keyOf(t, secretOf(1)))
	assert.Equal(t, want, h.Get("webhook-signature"))
}

// The secret is loaded at each post, so a new version needs no restart.
func TestPosterLoadsTheSecretAtEachPost(t *testing.T) {
	r := newReceiver(t, status(http.StatusOK))
	source := &changingSource{secret: secretOf(1)}
	p := r.poster(t, source)
	assert.Zero(t, source.loads, "NewPoster loads nothing")

	require.NoError(t, p.Post(context.Background(), []byte(messageBody)))
	source.secret = secretOf(2)
	require.NoError(t, p.Post(context.Background(), []byte(messageBody)))
	got := r.requests()
	assert.NoError(t, webhook.Verify(got[0].header, got[0].body, time.Now(), secretOf(1)))
	assert.NoError(t, webhook.Verify(got[1].header, got[1].body, time.Now(), secretOf(2)))
}

type changingSource struct {
	secret string
	loads  int
}

func (s *changingSource) Load(context.Context) (map[int]string, int, error) {
	s.loads++
	return map[int]string{1: s.secret}, 1, nil
}

type failingSource struct{ err error }

func (s failingSource) Load(context.Context) (map[int]string, int, error) { return nil, 0, s.err }

// Without a usable secret nothing is sent, and the error names the version
// and not its value.
func TestPosterRefusesAnUnusableSecret(t *testing.T) {
	r := newReceiver(t, status(http.StatusOK))
	unreadable := errors.New("no such file")

	err := r.poster(t, failingSource{unreadable}).Post(context.Background(), []byte(messageBody))
	assert.ErrorIs(t, err, unreadable)
	assert.Equal(t, err, r.poster(t, failingSource{unreadable}).CheckSecret(context.Background()))

	err = r.poster(t, secrets(3, map[int]string{1: secretOf(1)})).Post(context.Background(), []byte(messageBody))
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
	assert.ErrorContains(t, err, "no version 3")

	err = r.poster(t, secrets(1, map[int]string{1: secretOf(1), 2: "pasted-s3cret"})).Post(context.Background(), []byte(messageBody))
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
	assert.ErrorContains(t, err, "version 2 of the signing secret")
	assert.NotContains(t, err.Error(), "s3cret")

	assert.Empty(t, r.requests())
}

// CheckSecret accepts a secret that Post can sign with, and posts nothing.
func TestPosterCheckSecret(t *testing.T) {
	r := newReceiver(t, status(http.StatusOK))
	assert.NoError(t, r.poster(t, oneSecret()).CheckSecret(context.Background()))
	err := r.poster(t, secrets(1, map[int]string{1: "pasted-s3cret"})).CheckSecret(context.Background())
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
	assert.NotContains(t, err.Error(), "s3cret")
	assert.Empty(t, r.requests())
}

// Any 2xx answer is delivered. Any other is an error that names the status,
// and holds nothing of the query, the body or the answer.
func TestPosterAnswers(t *testing.T) {
	for _, code := range []int{200, 202, 204, 299} {
		r := newReceiver(t, status(code))
		assert.NoError(t, r.poster(t, oneSecret()).Post(context.Background(), []byte(messageBody)), code)
	}
	for _, code := range []int{300, 400, 401, 410, 429, 500, 503} {
		r := newReceiver(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			_, _ = io.WriteString(w, "got "+messageBody)
		})
		err := r.poster(t, oneSecret()).Post(context.Background(), []byte(messageBody))
		assert.EqualError(t, err, "webhook.Poster: POST "+r.srv.URL+"/mail answered "+strconv.Itoa(code))
		assert.Len(t, r.requests(), 1, "no retry")
	}
}

// A message is delivered once the receiver answers 2xx, even when the rest
// of its answer is too long to read.
func TestPosterIgnoresTheRestOfA2xxAnswer(t *testing.T) {
	r := newReceiver(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat("a", int(outbound.DefaultMaxBody)+1))
	})
	assert.NoError(t, r.poster(t, oneSecret()).Post(context.Background(), []byte(messageBody)))
}

// A redirect is not followed, even with a client that follows them, and the
// client given is left as it was.
func TestPosterFollowsNoRedirect(t *testing.T) {
	r := newReceiver(t, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/mail" {
			http.Redirect(w, req, "/elsewhere", http.StatusTemporaryRedirect)
		}
	})
	client := r.srv.Client()
	p, err := webhook.NewPoster(r.srv.URL+"/mail", oneSecret(), client)
	require.NoError(t, err)
	assert.ErrorContains(t, p.Post(context.Background(), []byte(messageBody)), "answered 307")
	assert.Len(t, r.requests(), 1)
	assert.Nil(t, client.CheckRedirect)
}

// The client's timeout and the context bound a post. The error holds neither
// the query nor the body.
func TestPosterStopsWaiting(t *testing.T) {
	release := make(chan struct{})
	r := newReceiver(t, func(http.ResponseWriter, *http.Request) { <-release })
	t.Cleanup(func() { close(release) }) // before the server closes, which waits for its handlers

	p, err := webhook.NewPoster(r.srv.URL+"/mail?key=in-query", oneSecret(), r.client(50*time.Millisecond))
	require.NoError(t, err)
	err = p.Post(context.Background(), []byte(messageBody))
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.ErrorContains(t, err, "webhook.Poster: POST "+r.srv.URL+"/mail: ")
	assert.NotContains(t, err.Error(), "in-query")
	assert.NotContains(t, err.Error(), "t0ken")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.ErrorIs(t, r.poster(t, oneSecret()).Post(ctx, []byte(messageBody)), context.Canceled)
}

// NewPoster refuses a URL that a credential must not go to, without quoting
// it, and a missing secret.
func TestNewPosterChecksItsInput(t *testing.T) {
	for _, rawURL := range []string{
		"", "/mail", "hooks.example.com/mail", "http://hooks.example.com/mail?key=in-query",
		"https://user:in-query@hooks.example.com/mail", "https://hooks.example.com/%zz?key=in-query", "ftp://hooks.example.com",
	} {
		p, err := webhook.NewPoster(rawURL, oneSecret(), nil)
		require.Error(t, err, rawURL)
		assert.Nil(t, p)
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
		assert.NotContains(t, err.Error(), "in-query")
	}
	_, err := webhook.NewPoster("https://hooks.example.com/mail", nil, nil)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
	assert.ErrorContains(t, err, "no secret")
}

// A nil client is one with the defaults, and http is allowed to a loopback
// address.
func TestPosterWithTheDefaultClient(t *testing.T) {
	var agent string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) { agent = req.UserAgent() }))
	defer srv.Close()
	p, err := webhook.NewPoster(srv.URL, oneSecret(), nil)
	require.NoError(t, err)
	require.NoError(t, p.Post(context.Background(), []byte(messageBody)))
	assert.Equal(t, outbound.DefaultUserAgent, agent)
}

// Two attempts of one message carry its id, and each is signed with the time
// it was made.
func TestPosterSendsAMessageAgainUnderItsID(t *testing.T) {
	r := newReceiver(t, status(http.StatusOK))
	source := &changingSource{secret: secretOf(1)}
	p := r.poster(t, source)
	id := webhook.NewID()

	for i := range 2 {
		if i > 0 {
			time.Sleep(1100 * time.Millisecond) // the timestamp is in whole seconds
			source.secret = secretOf(2)
		}
		code, _, err := p.Send(context.Background(), id, []byte(messageBody), 0)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, code)
	}

	got := r.requests()
	require.Len(t, got, 2)
	for i, req := range got {
		assert.Equal(t, http.MethodPost, req.method)
		assert.Equal(t, "application/json", req.header.Get("Content-Type"))
		assert.Equal(t, messageBody, string(req.body))
		assert.Equal(t, id, req.header.Get("webhook-id"))
		assert.NoError(t, webhook.Verify(req.header, req.body, time.Now(), secretOf(byte(i+1))), "attempt %d", i+1)
	}
	assert.NotEqual(t, got[0].header.Get("webhook-timestamp"), got[1].header.Get("webhook-timestamp"))
}

// Send returns the answer with its status, whatever the status is, and
// follows no redirect.
func TestPosterSendReturnsTheAnswer(t *testing.T) {
	for _, code := range []int{200, 202, 307, 400, 429, 503} {
		r := newReceiver(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(code)
			_, _ = io.WriteString(w, `{"action":"continue"}`)
		})
		got, answer, err := r.poster(t, oneSecret()).Send(context.Background(), webhook.NewID(), []byte(messageBody), 0)
		require.NoError(t, err, code)
		assert.Equal(t, code, got)
		assert.Equal(t, `{"action":"continue"}`, string(answer), code)
		assert.Len(t, r.requests(), 1, "one attempt")
	}
}

// An answer as long as the limit is returned. One byte more is an error, which
// keeps the status and holds nothing of the answer.
func TestPosterSendLimitsTheAnswer(t *testing.T) {
	const limit = 20
	size := limit
	r := newReceiver(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, strings.Repeat("a", size))
	})
	p := r.poster(t, oneSecret())

	code, answer, err := p.Send(context.Background(), webhook.NewID(), []byte(messageBody), limit)
	require.NoError(t, err)
	assert.Equal(t, http.StatusAccepted, code)
	assert.Len(t, answer, limit)

	size = limit + 1
	code, answer, err = p.Send(context.Background(), webhook.NewID(), []byte(messageBody), limit)
	assert.ErrorIs(t, err, outbound.ErrTooLarge)
	assert.Equal(t, http.StatusAccepted, code, "the receiver did answer")
	assert.Nil(t, answer)
	assert.EqualError(t, err, "webhook.Poster: POST "+r.srv.URL+"/mail: "+outbound.ErrTooLarge.Error())
}

// Send refuses an id that Verify would refuse, before it loads the secret. The
// error isn't a rejection: errs.IsRejection would make a failed call look like
// the receiver's decision.
func TestPosterSendRefusesAnUnusableID(t *testing.T) {
	r := newReceiver(t, status(http.StatusOK))
	source := &changingSource{secret: secretOf(1)}
	for _, id := range []string{"", ".", "msg_a.b"} {
		code, answer, err := r.poster(t, source).Send(context.Background(), id, []byte(messageBody), 0)
		assert.ErrorContains(t, err, "the message id is empty or holds a dot", id)
		assert.False(t, errs.IsRejection(err))
		assert.Zero(t, code)
		assert.Nil(t, answer)
	}
	assert.Zero(t, source.loads)
	assert.Empty(t, r.requests())
}

// Without an answer, or without a usable secret, the status is 0, and the
// error holds neither the query nor the body.
func TestPosterSendWithoutAnAnswer(t *testing.T) {
	r := newReceiver(t, status(http.StatusOK))
	r.srv.Close()
	code, answer, err := r.poster(t, oneSecret()).Send(context.Background(), webhook.NewID(), []byte(messageBody), 0)
	assert.ErrorContains(t, err, "webhook.Poster: POST "+r.srv.URL+"/mail: ")
	assert.NotContains(t, err.Error(), "in-query")
	assert.NotContains(t, err.Error(), "t0ken")
	assert.Zero(t, code)
	assert.Nil(t, answer)

	code, _, err = r.poster(t, secrets(1, map[int]string{1: "pasted-s3cret"})).Send(context.Background(), webhook.NewID(), []byte(messageBody), 0)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
	assert.NotContains(t, err.Error(), "s3cret")
	assert.Zero(t, code)
}
