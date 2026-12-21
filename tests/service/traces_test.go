package service_test

import (
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

// collector takes what the program sends over OTLP/HTTP, as an
// OpenTelemetry Collector would, and keeps the spans and the names of the
// metrics.
type collector struct {
	*httptest.Server

	mu      sync.Mutex
	spans   []*tracepb.Span
	metrics map[string]bool
}

func newCollector(t *testing.T) *collector {
	c := &collector{metrics: map[string]bool{}}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		switch r.URL.Path {
		case "/v1/traces":
			var request coltracepb.ExportTraceServiceRequest
			err = proto.Unmarshal(body, &request)
			for _, rs := range request.GetResourceSpans() {
				for _, ss := range rs.GetScopeSpans() {
					c.spans = append(c.spans, ss.GetSpans()...)
				}
			}
		case "/v1/metrics":
			var request colmetricpb.ExportMetricsServiceRequest
			err = proto.Unmarshal(body, &request)
			for _, rm := range request.GetResourceMetrics() {
				for _, sm := range rm.GetScopeMetrics() {
					for _, m := range sm.GetMetrics() {
						c.metrics[m.GetName()] = true
					}
				}
			}
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	t.Cleanup(c.Close)
	return c
}

// requestSpans returns the spans named behemoth.request that c has received.
func (c *collector) requestSpans() []*tracepb.Span {
	c.mu.Lock()
	defer c.mu.Unlock()
	var found []*tracepb.Span
	for _, span := range c.spans {
		if span.GetName() == "behemoth.request" {
			found = append(found, span)
		}
	}
	return found
}

// traces runs the service with the variables of OpenTelemetry that send to a
// collector. A sign-in carries the trace of its caller. After the stop, the
// collector has the request's span, a server span under the caller's span,
// and the metrics of the sign-in and of the Go runtime. The log lines of the
// request carry the caller's trace ID.
func traces(t *testing.T, dialect dialect, dsn string) {
	otlp := newCollector(t)
	d := newDeployment(t, dialect.adapter, dsn)
	d.configure("{}", "{emailpassword: }", "log: {level: debug}")
	d.writeSecrets()
	d.succeeds("migrate", "-confirm")

	p := d.start("serve", "OTEL_EXPORTER_OTLP_ENDPOINT="+otlp.URL)
	base := "http://" + p.waitFor("serving")["address"].(string) + "/api/auth"
	post := func(path string, header ...string) int {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+path,
			strings.NewReader(`{"email": "ada@example.com", "password": "correct horse battery staple"}`))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		for i := 0; i+1 < len(header); i += 2 {
			request.Header.Set(header[i], header[i+1])
		}
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		return response.StatusCode
	}
	const callerTrace, callerSpan = "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7"
	assert.Equal(t, http.StatusCreated, post("/sign-up/email"))
	assert.Equal(t, http.StatusOK, post("/sign-in/email", "traceparent", "00-"+callerTrace+"-"+callerSpan+"-01"))

	require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
	assert.Equal(t, 0, p.wait(), p.log())
	assert.Empty(t, p.stderr.String())

	var underCaller *tracepb.Span
	requests := otlp.requestSpans()
	for _, span := range requests {
		assert.Equal(t, tracepb.Span_SPAN_KIND_SERVER, span.GetKind())
		if hex.EncodeToString(span.GetTraceId()) == callerTrace {
			underCaller = span
		}
	}
	assert.Len(t, requests, 2, "a span for each request")
	require.NotNil(t, underCaller, "no span in the caller's trace")
	assert.Equal(t, callerSpan, hex.EncodeToString(underCaller.GetParentSpanId()))

	otlp.mu.Lock()
	for _, name := range []string{"behemoth.auth.sign_in", "behemoth.http.requests", "behemoth.store.duration", "go.memory.used"} {
		assert.True(t, otlp.metrics[name], "no metric %s", name)
	}
	otlp.mu.Unlock()

	// The SQL statements of the sign-in are lines at Debug, in the request's
	// span.
	p.mu.Lock()
	defer p.mu.Unlock()
	var statements int
	for _, line := range p.lines {
		if line["msg"] == "sql statement" && line["trace_id"] == callerTrace {
			statements++
			assert.NotEqual(t, callerSpan, line["span_id"], "the line's span is the service's")
		}
	}
	assert.Positive(t, statements, "no line in the caller's trace")
}
