package service

import (
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/telemetry"
)

// bodyReader is the handler behind the limit in its tests. It reads the whole
// body, and records what it read.
type bodyReader struct {
	called bool
	read   int
	err    error
}

func (b *bodyReader) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.called = true
	data, err := io.ReadAll(r.Body)
	b.read, b.err = len(data), err
	w.WriteHeader(http.StatusNoContent)
}

// limited sends a request with body to a limit of 64 bytes in front of next.
// length is the request's Content-Length, -1 for a body sent in chunks.
func limited(t *testing.T, next http.Handler, body string, length int64, header http.Header, log *logBuffer) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/auth/sign-in/email", strings.NewReader(body))
	request.ContentLength = length
	maps.Copy(request.Header, header)
	logger := telemetry.NewSlogLogger(slog.New(slog.NewJSONHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	recorder := httptest.NewRecorder()
	limitBodies(next, 64, "X-Correlation-ID", logger).ServeHTTP(recorder, request)
	return recorder
}

// A Content-Length over the limit gets 413 in the shape of every error, and
// the handler doesn't see the request.
func TestLimitBodiesRefusesALengthOverTheLimit(t *testing.T) {
	next, log := &bodyReader{}, &logBuffer{}
	answer := limited(t, next, strings.Repeat("a", 65), 65, nil, log)
	assert.Equal(t, http.StatusRequestEntityTooLarge, answer.Code)
	assert.JSONEq(t, `{"error": "request body too large", "code": "request_too_large"}`, answer.Body.String())
	assert.Equal(t, errs.CodeRequestTooLarge, "request_too_large")
	assert.Equal(t, "application/json", answer.Header().Get("Content-Type"))
	assert.Regexp(t, "^[0-9a-f]{32}$", answer.Header().Get("X-Correlation-ID"))
	assert.False(t, next.called)

	lines := log.lines(t)
	require.Len(t, lines, 1, log.String())
	assert.Equal(t, "DEBUG", lines[0]["level"])
	assert.Equal(t, "request rejected", lines[0]["msg"])
	assert.Equal(t, http.MethodPost, lines[0][telemetry.FieldMethod])
	assert.EqualValues(t, http.StatusRequestEntityTooLarge, lines[0][telemetry.FieldStatus])
	assert.Equal(t, "the body has 65 bytes, over server.max_body_bytes (64)", lines[0][telemetry.FieldError])
}

// The 413 keeps the request's own ID when it is usable, as the router does.
func TestLimitBodiesKeepsTheRequestID(t *testing.T) {
	answer := limited(t, &bodyReader{}, strings.Repeat("a", 65), 65, http.Header{"X-Correlation-Id": {"order-42"}}, &logBuffer{})
	assert.Equal(t, "order-42", answer.Header().Get("X-Correlation-ID"))

	answer = limited(t, &bodyReader{}, strings.Repeat("a", 65), 65, http.Header{"X-Correlation-Id": {"two words"}}, &logBuffer{})
	assert.Regexp(t, "^[0-9a-f]{32}$", answer.Header().Get("X-Correlation-ID"))
}

// A body of the limit's size passes whole.
func TestLimitBodiesPassesABodyAtTheLimit(t *testing.T) {
	next, log := &bodyReader{}, &logBuffer{}
	answer := limited(t, next, strings.Repeat("a", 64), 64, nil, log)
	assert.Equal(t, http.StatusNoContent, answer.Code)
	assert.NoError(t, next.err)
	assert.Equal(t, 64, next.read)
	assert.Empty(t, log.String())
}

// A body without a Content-Length is cut off at the limit: the handler's read
// fails there.
func TestLimitBodiesCutsOffABodyInChunks(t *testing.T) {
	next := &bodyReader{}
	answer := limited(t, next, strings.Repeat("a", 65), -1, nil, &logBuffer{})
	assert.Equal(t, http.StatusNoContent, answer.Code, "the handler answers")
	assert.Equal(t, 64, next.read)
	var tooLarge *http.MaxBytesError
	require.True(t, errors.As(next.err, &tooLarge), "%v", next.err)
	assert.EqualValues(t, 64, tooLarge.Limit)

	next = &bodyReader{}
	limited(t, next, strings.Repeat("a", 64), -1, nil, &logBuffer{})
	assert.NoError(t, next.err)
	assert.Equal(t, 64, next.read)
}
