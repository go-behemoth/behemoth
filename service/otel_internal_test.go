package service

import (
	"context"
	"encoding/hex"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/go-behemoth/behemoth/storage/database"
	"github.com/go-behemoth/behemoth/telemetry"
)

// The variables decide which signal goes out, and with which protocol.
func TestPlanExport(t *testing.T) {
	const endpoint = "OTEL_EXPORTER_OTLP_ENDPOINT=http://collector:4318"
	for name, tc := range map[string]struct {
		environ []string
		want    exportPlan
	}{
		"no variable":              {nil, exportPlan{}},
		"an endpoint":              {[]string{endpoint}, exportPlan{traces: protocolHTTP, metrics: protocolHTTP}},
		"an empty endpoint":        {[]string{"OTEL_EXPORTER_OTLP_ENDPOINT="}, exportPlan{}},
		"the traces' endpoint":     {[]string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=https://jaeger:4318/v1/traces"}, exportPlan{traces: protocolHTTP}},
		"the metrics' endpoint":    {[]string{"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT=http://collector:4318/v1/metrics"}, exportPlan{metrics: protocolHTTP}},
		"an exporter, no endpoint": {[]string{"OTEL_TRACES_EXPORTER=otlp"}, exportPlan{traces: protocolHTTP}},
		"gRPC":                     {[]string{endpoint, "OTEL_EXPORTER_OTLP_PROTOCOL=grpc"}, exportPlan{traces: protocolGRPC, metrics: protocolGRPC}},
		"gRPC for the metrics only": {
			[]string{endpoint, "OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf", "OTEL_EXPORTER_OTLP_METRICS_PROTOCOL=grpc"},
			exportPlan{traces: protocolHTTP, metrics: protocolGRPC}},
		"no traces":            {[]string{endpoint, "OTEL_TRACES_EXPORTER=none"}, exportPlan{metrics: protocolHTTP}},
		"the SDK disabled":     {[]string{endpoint, "OTEL_SDK_DISABLED=TRUE", "OTEL_EXPORTER_OTLP_PROTOCOL=carrier-pigeon"}, exportPlan{}},
		"the SDK enabled":      {[]string{endpoint, "OTEL_SDK_DISABLED=false"}, exportPlan{traces: protocolHTTP, metrics: protocolHTTP}},
		"the first entry wins": {[]string{endpoint, "OTEL_EXPORTER_OTLP_PROTOCOL=grpc", "OTEL_EXPORTER_OTLP_PROTOCOL=http/json"}, exportPlan{traces: protocolGRPC, metrics: protocolGRPC}},
		"a signal that stays in the process isn't checked": {
			[]string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=http://jaeger:4318/v1/traces", "OTEL_EXPORTER_OTLP_METRICS_PROTOCOL=http/json"},
			exportPlan{traces: protocolHTTP}},
	} {
		t.Run(name, func(t *testing.T) {
			plan, problems := planExport(tc.environ)
			assert.Empty(t, problems)
			assert.Equal(t, tc.want, plan)
		})
	}
}

// Each problem names the variable, and the value when it can't be a secret.
func TestPlanExportRefuses(t *testing.T) {
	const endpoint = "OTEL_EXPORTER_OTLP_ENDPOINT=http://collector:4318"
	for name, tc := range map[string]struct {
		environ []string
		want    []string
	}{
		"a value that isn't a boolean": {[]string{"OTEL_SDK_DISABLED=yes"}, []string{
			`OTEL_SDK_DISABLED: want true or false, got "yes"`}},
		"another exporter": {[]string{"OTEL_TRACES_EXPORTER=zipkin", "OTEL_METRICS_EXPORTER=prometheus"}, []string{
			`OTEL_TRACES_EXPORTER: want otlp or none, got "zipkin": the service sends its traces over OTLP only`,
			`OTEL_METRICS_EXPORTER: want otlp or none, got "prometheus": the service sends its metrics over OTLP only`}},
		"two exporters": {[]string{"OTEL_TRACES_EXPORTER=otlp,console"}, []string{
			`OTEL_TRACES_EXPORTER: want otlp or none, got "otlp,console"`}},
		"an endpoint without a scheme": {[]string{"OTEL_EXPORTER_OTLP_ENDPOINT=collector:4317"}, []string{
			"OTEL_EXPORTER_OTLP_ENDPOINT: want a URL with the scheme http or https, such as http://collector:4318",
			"OTEL_EXPORTER_OTLP_ENDPOINT: want a URL with the scheme http or https"}},
		"an endpoint that isn't a URL, with a password": {[]string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=http://user:s3cret@[::1"}, []string{
			"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT: want a URL with the scheme http or https"}},
		"JSON": {[]string{endpoint, "OTEL_EXPORTER_OTLP_PROTOCOL=http/json"}, []string{
			`OTEL_EXPORTER_OTLP_PROTOCOL: "http/json" isn't supported, since the metrics exporter of the OpenTelemetry Go SDK sends protobuf only`,
			`OTEL_EXPORTER_OTLP_PROTOCOL: "http/json" isn't supported`}},
		"an unknown protocol": {[]string{endpoint, "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL=GRPC", "OTEL_METRICS_EXPORTER=none"}, []string{
			`OTEL_EXPORTER_OTLP_TRACES_PROTOCOL: want http/protobuf or grpc, got "GRPC"`}},
	} {
		t.Run(name, func(t *testing.T) {
			plan, problems := planExport(tc.environ)
			assert.Equal(t, exportPlan{}, plan)
			require.Len(t, problems, len(tc.want), "%q", problems)
			for i, want := range tc.want {
				assert.True(t, strings.HasPrefix(problems[i].Error(), want), "%q", problems[i])
				assert.NotContains(t, problems[i].Error(), "s3cret")
			}
		})
	}
}

// otlpReceiver keeps what the exporters send it, as a collector would. It
// takes OTLP over HTTP (ServeHTTP) and over gRPC (serveGRPC).
type otlpReceiver struct {
	mu      sync.Mutex
	spans   map[string]receivedSpan // by the span's name
	metrics map[string]bool         // the names of the metrics
	refuse  bool                    // answer 400, which the exporters don't retry
	service string                  // service.name of the last resource
}

// receivedSpan is a span that an otlpReceiver got. The IDs are in hex.
type receivedSpan struct {
	traceID, parentID string
	kind              tracepb.Span_SpanKind
}

func newOTLPReceiver() *otlpReceiver {
	return &otlpReceiver{spans: map[string]receivedSpan{}, metrics: map[string]bool{}}
}

func (o *otlpReceiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil || o.refused() {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var answer proto.Message
	switch r.URL.Path {
	case "/v1/traces":
		var request coltracepb.ExportTraceServiceRequest
		err, answer = proto.Unmarshal(body, &request), &coltracepb.ExportTraceServiceResponse{}
		o.keepTraces(&request)
	case "/v1/metrics":
		var request colmetricpb.ExportMetricsServiceRequest
		err, answer = proto.Unmarshal(body, &request), &colmetricpb.ExportMetricsServiceResponse{}
		o.keepMetrics(&request)
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	out, _ := proto.Marshal(answer)
	w.Header().Set("Content-Type", "application/x-protobuf")
	_, _ = w.Write(out)
}

func (o *otlpReceiver) refused() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.refuse
}

func (o *otlpReceiver) keepTraces(request *coltracepb.ExportTraceServiceRequest) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, rs := range request.GetResourceSpans() {
		o.keepService(rs.GetResource().GetAttributes())
		for _, ss := range rs.GetScopeSpans() {
			for _, span := range ss.GetSpans() {
				o.spans[span.GetName()] = receivedSpan{
					traceID:  hex.EncodeToString(span.GetTraceId()),
					parentID: hex.EncodeToString(span.GetParentSpanId()),
					kind:     span.GetKind(),
				}
			}
		}
	}
}

func (o *otlpReceiver) keepMetrics(request *colmetricpb.ExportMetricsServiceRequest) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, rm := range request.GetResourceMetrics() {
		o.keepService(rm.GetResource().GetAttributes())
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				o.metrics[m.GetName()] = true
			}
		}
	}
}

func (o *otlpReceiver) keepService(attrs []*commonpb.KeyValue) {
	for _, kv := range attrs {
		if kv.GetKey() == "service.name" {
			o.service = kv.GetValue().GetStringValue()
		}
	}
}

// received returns a copy of what o has kept.
func (o *otlpReceiver) received() (spans map[string]receivedSpan, metrics map[string]bool, service string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return maps.Clone(o.spans), maps.Clone(o.metrics), o.service
}

// serveHTTP starts o on a free port of 127.0.0.1, until the test ends, and
// returns its URL.
func (o *otlpReceiver) serveHTTP(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(o)
	t.Cleanup(server.Close)
	return server.URL
}

// serveGRPC starts o over gRPC on a free port of 127.0.0.1, until the test
// ends, and returns its URL.
func (o *otlpReceiver) serveGRPC(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	coltracepb.RegisterTraceServiceServer(server, grpcTraces{receiver: o})
	colmetricpb.RegisterMetricsServiceServer(server, grpcMetrics{receiver: o})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return "http://" + listener.Addr().String()
}

type grpcTraces struct {
	coltracepb.UnimplementedTraceServiceServer
	receiver *otlpReceiver
}

func (g grpcTraces) Export(_ context.Context, request *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	g.receiver.keepTraces(request)
	return &coltracepb.ExportTraceServiceResponse{}, nil
}

type grpcMetrics struct {
	colmetricpb.UnimplementedMetricsServiceServer
	receiver *otlpReceiver
}

func (g grpcMetrics) Export(_ context.Context, request *colmetricpb.ExportMetricsServiceRequest) (*colmetricpb.ExportMetricsServiceResponse, error) {
	g.receiver.keepMetrics(request)
	return &colmetricpb.ExportMetricsServiceResponse{}, nil
}

// otelEnv sets the variables (name=value) in the process, where the
// exporters read them, until the test ends, and returns them in the form of
// os.Environ, for planExport.
func otelEnv(t *testing.T, variables ...string) []string {
	t.Helper()
	for _, v := range variables {
		name, value, _ := strings.Cut(v, "=")
		t.Setenv(name, value)
	}
	return variables
}

// The providers send behemoth's spans and metrics, and the Go runtime's
// metrics, over either protocol. shutdown sends what they still hold.
func TestStartExporting(t *testing.T) {
	for _, p := range []protocol{protocolHTTP, protocolGRPC} {
		t.Run(string(p), func(t *testing.T) {
			receiver := newOTLPReceiver()
			url := receiver.serveHTTP(t)
			if p == protocolGRPC {
				url = receiver.serveGRPC(t)
			}
			environ := otelEnv(t, "OTEL_EXPORTER_OTLP_ENDPOINT="+url, "OTEL_EXPORTER_OTLP_PROTOCOL="+string(p))
			plan, problems := planExport(environ)
			require.Empty(t, problems)

			exported, err := startExporting(t.Context(), plan, slog.DiscardHandler)
			require.NoError(t, err)
			tel := exported.telemetry(telemetry.New(nil, nil, nil))
			ctx, span := tel.StartSpan(t.Context(), telemetry.SpanRequest, nil)
			tel.Metrics.Counter(ctx, telemetry.MetricSignIn, 1, nil)
			span.End()
			require.NoError(t, exported.shutdown(t.Context()))

			spans, metrics, service := receiver.received()
			assert.Contains(t, spans, telemetry.SpanRequest)
			assert.True(t, metrics[telemetry.MetricSignIn], "%v", metrics)
			assert.True(t, metrics["go.memory.used"], "the Go runtime's metrics: %v", metrics)
			assert.Equal(t, program, service)
		})
	}
}

// OTEL_SERVICE_NAME names the service in place of the program.
func TestStartExportingWithAServiceName(t *testing.T) {
	receiver := newOTLPReceiver()
	environ := otelEnv(t, "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="+receiver.serveHTTP(t)+"/v1/traces", "OTEL_SERVICE_NAME=auth")
	plan, _ := planExport(environ)
	exported, err := startExporting(t.Context(), plan, slog.DiscardHandler)
	require.NoError(t, err)
	_, span := exported.telemetry(telemetry.New(nil, nil, nil)).StartSpan(t.Context(), telemetry.SpanRequest, nil)
	span.End()
	require.NoError(t, exported.shutdown(t.Context()))
	spans, metrics, service := receiver.received()
	assert.Contains(t, spans, telemetry.SpanRequest)
	assert.Empty(t, metrics)
	assert.Equal(t, "auth", service)
}

// Without a signal to send, startExporting builds nothing, and leaves the
// telemetry and OpenTelemetry's globals as they are.
func TestStartExportingNothing(t *testing.T) {
	var handler errorHandlerFunc = func(error) {}
	otel.SetErrorHandler(handler)
	exported, err := startExporting(t.Context(), exportPlan{}, slog.DiscardHandler)
	require.NoError(t, err)
	assert.Equal(t, &exporting{}, exported)
	tel := telemetry.New(nil, nil, nil)
	assert.False(t, exported.telemetry(tel).TracingEnabled())
	assert.False(t, exported.telemetry(tel).MetricsEnabled())
	assert.NoError(t, exported.shutdown(t.Context()))
	_, isOurs := otel.GetErrorHandler().(errorHandlerFunc)
	assert.True(t, isOurs, "the error handler was replaced")
}

type errorHandlerFunc func(error)

func (f errorHandlerFunc) Handle(err error) { f(err) }

// What OpenTelemetry reports in the background goes to the service's log, as
// JSON lines: to its error handler, and to its logger.
func TestStartExportingLogsOpenTelemetrysProblems(t *testing.T) {
	receiver := newOTLPReceiver()
	environ := otelEnv(t, "OTEL_EXPORTER_OTLP_ENDPOINT="+receiver.serveHTTP(t),
		"OTEL_TRACES_SAMPLER=sometimes",   // the SDK reports it to the error handler
		"OTEL_EXPORTER_OTLP_TIMEOUT=soon") // the exporters report it to the logger
	plan, _ := planExport(environ)
	log := &logBuffer{}
	exported, err := startExporting(t.Context(), plan, slog.NewJSONHandler(log, nil))
	require.NoError(t, err)
	exported.metrics.Meter("") // a warning of OpenTelemetry's logger
	require.NoError(t, exported.shutdown(t.Context()))

	lines := log.lines(t)
	require.NotEmpty(t, lines)
	var handled, logged, warned bool
	for _, line := range lines {
		assert.Equal(t, "opentelemetry", line["component"], line)
		switch {
		case line["msg"] == "opentelemetry failed":
			handled = true
			assert.Equal(t, "WARN", line["level"])
			assert.Contains(t, line["error"], "unsupported sampler")
		case line["msg"] == "Invalid Meter name.":
			warned = true
			assert.Equal(t, "WARN", line["level"])
		case line["level"] == "ERROR":
			logged = true
		}
	}
	assert.True(t, handled, "no line from the error handler: %s", log)
	assert.True(t, logged, "no error from the logger: %s", log)
	assert.True(t, warned, "no warning from the logger: %s", log)
	assert.NotContains(t, log.String(), "TracerProvider created", "a message at the verbosity 4 is at Debug")
	// The value of a variable can be a secret set in the wrong place.
	assert.NotContains(t, log.String(), "sometimes", "the SDK leaves the value out")
}

// The handler of OpenTelemetry's logger keeps the levels of log/slog, and
// raises those of OpenTelemetry's warnings.
func TestWarnings(t *testing.T) {
	log := &logBuffer{}
	var handler slog.Handler = warnings{slog.NewJSONHandler(log, nil)}
	handler = handler.WithGroup("otel").WithAttrs([]slog.Attr{slog.String("scope", "sdk")})
	assert.True(t, handler.Enabled(t.Context(), -1))
	assert.False(t, handler.Enabled(t.Context(), slog.LevelDebug))
	logger := slog.New(handler)
	logger.Log(t.Context(), -1, "a warning")
	logger.Error("an error")
	lines := log.lines(t)
	require.Len(t, lines, 2)
	assert.Equal(t, "WARN", lines[0]["level"])
	assert.Equal(t, "ERROR", lines[1]["level"])
	assert.Equal(t, map[string]any{"scope": "sdk"}, lines[0]["otel"])
}

// A resource that can't be read fails the start of the exporters.
func TestStartExportingWithAResourceThatCantBeRead(t *testing.T) {
	environ := otelEnv(t, "OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:1", "OTEL_RESOURCE_ATTRIBUTES=team")
	plan, _ := planExport(environ)
	_, err := startExporting(t.Context(), plan, slog.DiscardHandler)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "OTEL_RESOURCE_ATTRIBUTES or OTEL_SERVICE_NAME can't be read")
}

// A send that fails at the stop is a line at Warn. The provider of the
// metrics returns its failure to flush, and that of the traces reports it to
// OpenTelemetry's error handler.
func TestFlushLogsAFailedSend(t *testing.T) {
	receiver := newOTLPReceiver()
	receiver.refuse = true
	environ := otelEnv(t, "OTEL_EXPORTER_OTLP_ENDPOINT="+receiver.serveHTTP(t))
	plan, _ := planExport(environ)
	log := &logBuffer{}
	exported, err := startExporting(t.Context(), plan, slog.NewJSONHandler(log, nil))
	require.NoError(t, err)
	_, span := exported.telemetry(telemetry.New(nil, nil, nil)).StartSpan(t.Context(), telemetry.SpanRequest, nil)
	span.End()

	exported.flush(t.Context(), telemetry.NewJSONLogger(log, slog.LevelInfo))
	lines := log.withMessage(t, "the traces and metrics weren't all sent")
	require.Len(t, lines, 1, log.String())
	assert.Equal(t, "WARN", lines[0]["level"])
	assert.Contains(t, lines[0]["error"], "the metrics: failed to upload metrics")
	lines = log.withMessage(t, "opentelemetry failed")
	require.Len(t, lines, 1, log.String())
	assert.Equal(t, "WARN", lines[0]["level"])
	assert.Contains(t, lines[0]["error"], "traces export")
}

// callerTrace and callerSpan are the IDs in callerParent, the traceparent of
// a caller whose trace is sampled.
const (
	callerTrace  = "4bf92f3577b34da6a3ce929d0e0e4736"
	callerSpan   = "00f067aa0ba902b7"
	callerParent = "00-" + callerTrace + "-" + callerSpan + "-01"
)

// signInWithTrace sends a sign-in whose body isn't JSON to the service at
// address, with the traceparent header when it isn't empty, and checks the
// answer, 400.
func signInWithTrace(t *testing.T, address, traceparent string) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+address+"/api/auth/sign-in/email", strings.NewReader("not JSON"))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	if traceparent != "" {
		request.Header.Set("traceparent", traceparent)
	}
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	assert.Equal(t, http.StatusBadRequest, response.StatusCode)
}

// serve sends the traces and metrics of its requests, and the log lines
// written in a span carry its IDs. The span of a request is a server span,
// and a child of the caller's span. The stop sends what is left, and a send
// that fails doesn't fail the stop.
func TestServeSendsTracesAndMetrics(t *testing.T) {
	for name, refuse := range map[string]bool{"received": false, "refused": true} {
		t.Run(name, func(t *testing.T) {
			receiver := newOTLPReceiver()
			receiver.refuse = refuse
			environ := otelEnv(t, "OTEL_EXPORTER_OTLP_ENDPOINT="+receiver.serveHTTP(t))
			db := &testDatabase{events: &events{}}
			cmd := serveInBackgroundOn(t, startFile(secretFiles(t), "https://m.example.com", map[string]string{
				"server": "{address: '127.0.0.1:0'}",
				"log":    "{level: debug}",
			}), db, noCgroup, environ...)
			signInWithTrace(t, cmd.address(t), callerParent)
			cmd.signal()
			assert.Equal(t, 0, cmd.wait(t), cmd.stdout.String())

			rejected := cmd.stdout.withMessage(t, "request rejected")
			require.Len(t, rejected, 1, cmd.stdout.String())
			assert.Equal(t, callerTrace, rejected[0]["trace_id"])
			assert.Regexp(t, "^[0-9a-f]{16}$", rejected[0]["span_id"])
			assert.NotEqual(t, callerSpan, rejected[0]["span_id"], "the span is the service's")
			assert.Nil(t, cmd.stdout.withMessage(t, logServing)[0]["trace_id"], "a line outside a span")

			spans, metrics, _ := receiver.received()
			if refuse {
				assert.Empty(t, spans)
				assert.NotEmpty(t, cmd.stdout.withMessage(t, "the traces and metrics weren't all sent"), cmd.stdout.String())
				assert.Equal(t, logStopped, cmd.stdout.messages(t)[len(cmd.stdout.messages(t))-1])
				return
			}
			request := spans[telemetry.SpanRequest]
			assert.Equal(t, receivedSpan{traceID: callerTrace, parentID: callerSpan, kind: tracepb.Span_SPAN_KIND_SERVER}, request)
			assert.True(t, metrics[telemetry.MetricHTTPRequests], "%v", metrics)
			assert.Empty(t, cmd.stdout.withMessage(t, "the traces and metrics weren't all sent"))
		})
	}
}

// Without traces to send, the log lines of a request still carry the
// caller's trace, and its span. A request without a traceparent, or with one
// that isn't valid, has no trace.
func TestServeContinuesTheCallersTraceWithoutSendingIt(t *testing.T) {
	db := &testDatabase{events: &events{}}
	cmd := serveInBackground(t, startFile(secretFiles(t), "https://m.example.com", map[string]string{
		"server": "{address: '127.0.0.1:0'}",
		"log":    "{level: debug}",
	}), db)
	address := cmd.address(t)
	signInWithTrace(t, address, callerParent)
	signInWithTrace(t, address, "")
	signInWithTrace(t, address, "00-"+callerTrace+"-0000000000000000-01") // a span ID of zeros isn't valid
	cmd.signal()
	assert.Equal(t, 0, cmd.wait(t), cmd.stdout.String())

	rejected := cmd.stdout.withMessage(t, "request rejected")
	require.Len(t, rejected, 3, cmd.stdout.String())
	assert.Equal(t, callerTrace, rejected[0]["trace_id"])
	assert.Equal(t, callerSpan, rejected[0]["span_id"])
	for _, line := range rejected[1:] {
		assert.NotContains(t, line, "trace_id")
		assert.NotContains(t, line, "span_id")
	}
}

// A variable that serve can't honor is a problem of the configuration, with
// those of the file.
func TestServeLogsTheProblemsOfTheVariables(t *testing.T) {
	path := writeFile(t, fileWith(map[string]string{"router": ""}))
	stdout := &logBuffer{}
	code := serve(failingStart(t), []string{"-config", path}, []string{"OTEL_TRACES_EXPORTER=console"}, noCgroup, stdout, &logBuffer{}, Factories(), Openers())
	assert.Equal(t, 1, code)
	lines := stdout.withMessage(t, "the configuration can't be used")
	require.Len(t, lines, 2, stdout.String())
	assert.Contains(t, lines[0]["error"], path+": router.base_url: it is required")
	assert.Contains(t, lines[1]["error"], `OTEL_TRACES_EXPORTER: want otlp or none, got "console"`)
}

// When the exporters can't start, serve stops before it opens the database.
func TestServeWhenTheExportersCantStart(t *testing.T) {
	environ := otelEnv(t, "OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:1", "OTEL_RESOURCE_ATTRIBUTES=team")
	db := &testDatabase{events: &events{}}
	stdout := &logBuffer{}
	file := startFile(secretFiles(t), "https://m.example.com", map[string]string{"server": "{address: '127.0.0.1:0'}"})
	code := serve(failingStart(t), []string{"-config", writeFile(t, file)}, environ, noCgroup, stdout, &logBuffer{}, Factories(), []database.Opener{db.opener()})
	assert.Equal(t, 1, code)
	assert.Len(t, stdout.withMessage(t, "the traces and metrics can't be sent"), 1, stdout.String())
	assert.Empty(t, db.dsn, "the database was opened")
}

// A start that fails sends what the providers hold before the process ends.
func TestServeFlushesAfterAStartThatFails(t *testing.T) {
	receiver := newOTLPReceiver()
	environ := otelEnv(t, "OTEL_EXPORTER_OTLP_ENDPOINT="+receiver.serveHTTP(t))
	db := &testDatabase{events: &events{}, lacksTable: "sessions"}
	stdout := &logBuffer{}
	file := startFile(secretFiles(t), "https://m.example.com", map[string]string{"server": "{address: '127.0.0.1:0'}"})
	code := serve(failingStart(t), []string{"-config", writeFile(t, file)}, environ, noCgroup, stdout, &logBuffer{}, Factories(), []database.Opener{db.opener()})
	assert.Equal(t, 1, code)
	require.Len(t, stdout.withMessage(t, "the service can't start"), 1, stdout.String())
	_, metrics, service := receiver.received()
	assert.True(t, metrics["go.memory.used"], "nothing was sent: %v", metrics)
	assert.Equal(t, program, service)
}

// config validate checks the variables that serve reads.
func TestConfigValidateChecksTheVariables(t *testing.T) {
	stdout, stderr := &logBuffer{}, &logBuffer{}
	environ := []string{"OTEL_EXPORTER_OTLP_ENDPOINT=http://collector:4318", "OTEL_EXPORTER_OTLP_PROTOCOL=http/json"}
	code := run(t.Context(), []string{"config", "validate", "-config", writeFile(t, fileWith(nil))}, environ, noCgroup, nil, stdout, stderr, Factories(), Openers())
	assert.Equal(t, 1, code)
	assert.Empty(t, stdout.String())
	assert.Equal(t, 2, strings.Count(stderr.String(), `OTEL_EXPORTER_OTLP_PROTOCOL: "http/json" isn't supported`), stderr.String())
}

// A stop whose time has run out names each signal that it couldn't send.
func TestShutdownWithNoTimeLeft(t *testing.T) {
	environ := otelEnv(t, "OTEL_EXPORTER_OTLP_ENDPOINT="+newOTLPReceiver().serveHTTP(t))
	plan, _ := planExport(environ)
	exported, err := startExporting(t.Context(), plan, slog.DiscardHandler)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = exported.shutdown(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, err.Error(), "the traces: ")
	assert.Contains(t, err.Error(), "the metrics: ")
}

// continueTrace puts the caller's trace on the request's context, and leaves
// a request without one as it came.
func TestContinueTrace(t *testing.T) {
	var got trace.SpanContext
	handler := continueTrace(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = trace.SpanContextFromContext(r.Context())
	}))
	for traceparent, want := range map[string]string{
		callerParent:                           callerTrace,
		"":                                     "",
		"00-" + callerTrace + "-" + callerSpan: "", // no flags
	} {
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		if traceparent != "" {
			request.Header.Set("traceparent", traceparent)
		}
		request.Header.Set("tracestate", "vendor=value")
		handler.ServeHTTP(httptest.NewRecorder(), request)
		if want == "" {
			assert.False(t, got.IsValid(), traceparent)
			continue
		}
		assert.Equal(t, want, got.TraceID().String())
		assert.Equal(t, callerSpan, got.SpanID().String())
		assert.True(t, got.IsRemote())
		assert.True(t, got.IsSampled())
		assert.Equal(t, "vendor=value", got.TraceState().String())
	}
}
