package service

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/telemetry"
)

// readiness is the check of the probes' tests. It records each call.
type readiness struct {
	mu       sync.Mutex
	err      error
	calls    int
	deadline time.Duration // the time that the last call had left
}

func (r *readiness) ready(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if deadline, ok := ctx.Deadline(); ok {
		r.deadline = time.Until(deadline)
	}
	return r.err
}

func (r *readiness) fail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
}

// newProbes returns a mux with the probes over check, and the log they write
// to.
func newProbes(check *readiness) (*probes, *http.ServeMux, *logBuffer) {
	out := &logBuffer{}
	p := &probes{ready: check.ready, logger: telemetry.NewSlogLogger(slog.New(slog.NewJSONHandler(out, nil)))}
	mux := http.NewServeMux()
	p.register(mux)
	return p, mux, out
}

// ask sends method path to mux, and returns the answer.
func ask(t *testing.T, mux *http.ServeMux, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), method, path, nil))
	return recorder
}

// assertAnswer checks the status and the body of a probe's answer, and that
// nothing between the platform and the service may keep it.
func assertAnswer(t *testing.T, answer *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	assert.Equal(t, status, answer.Code)
	assert.JSONEq(t, body, answer.Body.String())
	assert.Equal(t, "application/json", answer.Header().Get("Content-Type"))
	assert.Equal(t, "no-store", answer.Header().Get("Cache-Control"))
}

// /healthz answers 200 while the process serves: when the storage doesn't
// answer, and during a stop.
func TestHealthz(t *testing.T) {
	check := &readiness{err: errors.New("database: the disk is full")}
	p, mux, out := newProbes(check)
	assertAnswer(t, ask(t, mux, http.MethodGet, pathHealthz), http.StatusOK, `{"status": "ok"}`)
	assert.Equal(t, http.StatusOK, ask(t, mux, http.MethodHead, pathHealthz).Code)
	p.stop()
	assertAnswer(t, ask(t, mux, http.MethodGet, pathHealthz), http.StatusOK, `{"status": "ok"}`)
	assert.Equal(t, http.StatusMethodNotAllowed, ask(t, mux, http.MethodPost, pathHealthz).Code)
	assert.Zero(t, check.calls, "/healthz checked the storage")
	assert.Empty(t, out.String())
}

// /readyz answers with the result of the check, and keeps its reason from the
// answer. The log has it, once each time the answer changes.
func TestReadyz(t *testing.T) {
	check := &readiness{}
	_, mux, out := newProbes(check)
	ready := func() {
		t.Helper()
		assertAnswer(t, ask(t, mux, http.MethodGet, pathReadyz), http.StatusOK, `{"status": "ok"}`)
	}
	notReady := func() {
		t.Helper()
		answer := ask(t, mux, http.MethodGet, pathReadyz)
		assertAnswer(t, answer, http.StatusServiceUnavailable, `{"error": "the service isn't ready", "code": "not_ready"}`)
		assert.NotContains(t, answer.Body.String(), "disk")
	}

	ready()
	assert.Empty(t, out.String())

	check.fail(errors.New("database: the disk is full"))
	notReady()
	notReady()
	check.fail(nil)
	ready()
	ready()
	check.fail(errors.New("key-value storage: connection refused"))
	notReady()

	lines := out.lines(t)
	require.Len(t, lines, 3, out.String())
	for i, want := range []struct{ level, msg, err string }{
		{"WARN", logNotReady, "database: the disk is full"},
		{"INFO", logReady, ""},
		{"WARN", logNotReady, "key-value storage: connection refused"},
	} {
		assert.Equal(t, want.level, lines[i]["level"], i)
		assert.Equal(t, want.msg, lines[i]["msg"], i)
		if want.err != "" {
			assert.Equal(t, want.err, lines[i][telemetry.FieldError], i)
		} else {
			assert.NotContains(t, lines[i], telemetry.FieldError, i)
		}
	}
	assert.Equal(t, 6, check.calls)
	assert.Equal(t, http.StatusMethodNotAllowed, ask(t, mux, http.MethodPost, pathReadyz).Code)
}

// The check of /readyz ends before a probe of Kubernetes gives up, which is
// after one second by default.
func TestReadyzBoundsTheCheck(t *testing.T) {
	check := &readiness{}
	_, mux, _ := newProbes(check)
	ask(t, mux, http.MethodGet, pathReadyz)
	assert.Greater(t, check.deadline, readyTimeout-100*time.Millisecond)
	assert.LessOrEqual(t, check.deadline, readyTimeout)
	assert.Less(t, readyTimeout, time.Second)
}

// Once a stop has begun, /readyz answers 503 without a check, and logs
// nothing: the stop has a line of its own.
func TestReadyzDuringAStop(t *testing.T) {
	check := &readiness{}
	p, mux, out := newProbes(check)
	p.stop()
	answer := ask(t, mux, http.MethodGet, pathReadyz)
	assertAnswer(t, answer, http.StatusServiceUnavailable, `{"error": "the service isn't ready", "code": "not_ready"}`)
	assert.Zero(t, check.calls)
	assert.Empty(t, out.String())
}
