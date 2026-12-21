package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/sdk/trace"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/telemetry"
	behemothotel "github.com/go-behemoth/behemoth/telemetry/adapters/otel"
)

// protocol is a protocol of OTLP that the service sends a signal with: the
// traces or the metrics.
type protocol string

const (
	protocolHTTP protocol = "http/protobuf"
	protocolGRPC protocol = "grpc"
)

// exportPlan says how the traces and the metrics leave the process. An empty
// protocol means that the signal isn't sent anywhere.
type exportPlan struct {
	traces  protocol
	metrics protocol
}

// planExport reads the variables of OpenTelemetry in environ, in the form of
// os.Environ, and returns how the service sends its traces and metrics over
// OTLP. A signal is sent when one of these holds:
//
//   - OTEL_EXPORTER_OTLP_ENDPOINT, or the signal's own endpoint variable,
//     such as OTEL_EXPORTER_OTLP_TRACES_ENDPOINT, is set
//   - the signal's exporter variable, OTEL_TRACES_EXPORTER or
//     OTEL_METRICS_EXPORTER, is "otlp"
//
// OTEL_SDK_DISABLED=true, and "none" in an exporter variable, keep a signal
// in the process. A signal's protocol is "http/protobuf" unless
// OTEL_EXPORTER_OTLP_PROTOCOL, or the signal's own protocol variable, says
// "grpc".
//
// planExport returns a configuration error for each variable that the service
// can't honor, named at the start of its message. It checks the variables of
// a signal that is sent, and none of a signal that isn't. The exporters read
// the other variables of OTLP themselves, such as OTEL_EXPORTER_OTLP_HEADERS.
func planExport(environ []string) (exportPlan, []error) {
	var found []error
	switch disabled := variable(environ, "OTEL_SDK_DISABLED"); strings.ToLower(disabled) {
	case "true":
		return exportPlan{}, nil
	case "", "false":
	default:
		found = append(found, errs.NewConfigurationError("OTEL_SDK_DISABLED", fmt.Sprintf(
			"want true or false, got %q", disabled), nil))
	}
	traces, problems := planSignal(environ, "TRACES")
	found = append(found, problems...)
	metrics, problems := planSignal(environ, "METRICS")
	found = append(found, problems...)
	if len(found) > 0 {
		return exportPlan{}, found
	}
	return exportPlan{traces: traces, metrics: metrics}, nil
}

// planSignal returns the protocol that the signal (signal, "TRACES" or
// "METRICS") is sent with, or "" when it isn't sent. Its problems name the
// variable. planExport describes the variables.
func planSignal(environ []string, signal string) (protocol, []error) {
	exporterName := "OTEL_" + signal + "_EXPORTER"
	exporter := variable(environ, exporterName)
	switch exporter {
	case "", "otlp":
	case "none":
		return "", nil
	default:
		return "", []error{errs.NewConfigurationError(exporterName, fmt.Sprintf(
			"want otlp or none, got %q: the service sends its %s over OTLP only", exporter, strings.ToLower(signal)), nil)}
	}
	// The signal's own variable wins over the general one, as in the
	// exporters.
	endpointName, endpoint := firstVariable(environ, "OTEL_EXPORTER_OTLP_"+signal+"_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT")
	if exporter == "" && endpoint == "" {
		return "", nil
	}

	var found []error
	if endpoint != "" {
		if u, err := url.Parse(endpoint); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			// The value isn't shown: it can hold a user and a password.
			found = append(found, errs.NewConfigurationError(endpointName,
				"want a URL with the scheme http or https, such as http://collector:4318", nil))
		}
	}
	p := protocolHTTP
	protocolName, value := firstVariable(environ, "OTEL_EXPORTER_OTLP_"+signal+"_PROTOCOL", "OTEL_EXPORTER_OTLP_PROTOCOL")
	switch value {
	case "", string(protocolHTTP):
	case string(protocolGRPC):
		p = protocolGRPC
	case "http/json":
		found = append(found, errs.NewConfigurationError(protocolName,
			`"http/json" isn't supported, since the metrics exporter of the OpenTelemetry Go SDK sends protobuf only: use http/protobuf, which every OTLP/HTTP receiver takes`, nil))
	default:
		found = append(found, errs.NewConfigurationError(protocolName, fmt.Sprintf(
			"want http/protobuf or grpc, got %q", value), nil))
	}
	if len(found) > 0 {
		return "", found
	}
	return p, nil
}

// firstVariable returns the first of names that environ gives a value, and
// that value. It returns the last name and "" when environ sets none of them.
func firstVariable(environ []string, names ...string) (name, value string) {
	for _, name = range names {
		if value = variable(environ, name); value != "" {
			return name, value
		}
	}
	return name, ""
}

// exporting holds the providers that send the service's traces and metrics
// over OTLP. A provider is nil when its signal isn't sent.
type exporting struct {
	traces  *trace.TracerProvider
	metrics *metric.MeterProvider
}

// startExporting builds the exporters and the providers that plan asks for,
// and returns an exporting without providers when it asks for none. The
// providers send in the background until shutdown. With metrics, the Go
// runtime's metrics are sent too: the memory, the garbage collector, and the
// goroutines.
//
// The resource that describes the service has service.name "behemothd",
// unless OTEL_SERVICE_NAME or OTEL_RESOURCE_ATTRIBUTES sets another.
//
// OpenTelemetry reports the problems it meets in the background, such as an
// export that failed, to a handler and a logger of its own, which write to
// standard error as text by default. startExporting sends them to log, the
// handler of the service's log, so that the log stays one stream of JSON
// lines. These two are global: they hold for the whole process.
//
// The exporters read their settings, such as OTEL_EXPORTER_OTLP_ENDPOINT,
// from the process's environment. planExport checks the environ that serve
// passes it, which in the program is the same environment.
func startExporting(ctx context.Context, plan exportPlan, log slog.Handler) (*exporting, error) {
	e := &exporting{}
	if plan.traces == "" && plan.metrics == "" {
		return e, nil
	}
	log = log.WithAttrs([]slog.Attr{slog.String(telemetry.FieldComponent, "opentelemetry")})
	otel.SetLogger(logr.FromSlogHandler(warnings{log}))
	failures := slog.New(log)
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		failures.Warn("opentelemetry failed", telemetry.FieldError, err.Error())
	}))

	// A later detector wins over an earlier one, so the variables win over
	// the name of the program.
	res, err := resource.New(ctx,
		resource.WithAttributes(attribute.String("service.name", program)),
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
	)
	if err != nil {
		return nil, fmt.Errorf("OTEL_RESOURCE_ATTRIBUTES or OTEL_SERVICE_NAME can't be read: %w", err)
	}

	if plan.traces != "" {
		var exporter trace.SpanExporter
		if plan.traces == protocolGRPC {
			exporter, err = otlptracegrpc.New(ctx)
		} else {
			exporter, err = otlptracehttp.New(ctx)
		}
		if err != nil {
			return nil, fmt.Errorf("the exporter of the traces: %w", err)
		}
		e.traces = trace.NewTracerProvider(trace.WithBatcher(exporter), trace.WithResource(res))
	}
	if plan.metrics != "" {
		var exporter metric.Exporter
		if plan.metrics == protocolGRPC {
			exporter, err = otlpmetricgrpc.New(ctx)
		} else {
			exporter, err = otlpmetrichttp.New(ctx)
		}
		if err != nil {
			return nil, errors.Join(fmt.Errorf("the exporter of the metrics: %w", err), e.shutdown(ctx))
		}
		e.metrics = metric.NewMeterProvider(metric.WithReader(metric.NewPeriodicReader(exporter)), metric.WithResource(res))
		// runtime is OpenTelemetry's package of the Go runtime's metrics.
		if err := runtime.Start(runtime.WithMeterProvider(e.metrics)); err != nil {
			return nil, errors.Join(fmt.Errorf("the metrics of the Go runtime: %w", err), e.shutdown(ctx))
		}
	}
	return e, nil
}

// warnings is the handler of OpenTelemetry's logger. OpenTelemetry writes its
// warnings at the verbosity 1, which the logr bridge turns into the level -1
// of log/slog, under Info: warnings raises them to Warn. Its messages at the
// verbosity 4, such as the settings of a new provider, stay at Debug.
type warnings struct{ slog.Handler }

// raise returns Warn for the level of OpenTelemetry's warnings, and level
// for any other.
func raise(level slog.Level) slog.Level {
	if level == -1 {
		return slog.LevelWarn
	}
	return level
}

func (w warnings) Enabled(ctx context.Context, level slog.Level) bool {
	return w.Handler.Enabled(ctx, raise(level))
}

func (w warnings) Handle(ctx context.Context, r slog.Record) error {
	r.Level = raise(r.Level)
	return w.Handler.Handle(ctx, r)
}

func (w warnings) WithAttrs(attrs []slog.Attr) slog.Handler {
	return warnings{w.Handler.WithAttrs(attrs)}
}

func (w warnings) WithGroup(name string) slog.Handler {
	return warnings{w.Handler.WithGroup(name)}
}

// telemetry returns tel with the tracer and the metrics of e's providers. A
// signal that e doesn't send keeps tel's no-op. The logger and the audit
// recorder stay tel's.
func (e *exporting) telemetry(tel *telemetry.Telemetry) *telemetry.Telemetry {
	var opts []telemetry.Option
	if e.traces != nil {
		opts = append(opts, telemetry.WithTracer(behemothotel.NewTracer(e.traces)))
	}
	metrics := tel.Metrics
	if e.metrics != nil {
		metrics = behemothotel.NewMetrics(e.metrics)
	}
	return telemetry.New(tel.Logger, tel.Audit, metrics, opts...)
}

// shutdown sends what the providers still hold, and stops them, until ctx is
// done. It returns the errors of the sends that failed.
func (e *exporting) shutdown(ctx context.Context) error {
	var failed []error
	if e.traces != nil {
		if err := e.traces.Shutdown(ctx); err != nil {
			failed = append(failed, fmt.Errorf("the traces: %w", err))
		}
	}
	if e.metrics != nil {
		if err := e.metrics.Shutdown(ctx); err != nil {
			failed = append(failed, fmt.Errorf("the metrics: %w", err))
		}
	}
	return errors.Join(failed...)
}

// flush runs shutdown, and writes a line at Warn to logger when a send
// failed. A failed send doesn't fail the service's stop, since the traces and
// the metrics only describe the service's work.
func (e *exporting) flush(ctx context.Context, logger telemetry.Logger) {
	if err := e.shutdown(ctx); err != nil {
		logger.Warn(ctx, "the traces and metrics weren't all sent", behemoth.M{telemetry.FieldError: err.Error()})
	}
}

// continueTrace returns a handler that reads the caller's trace from a
// request's traceparent and tracestate headers (W3C Trace Context), puts it
// on the request's context, and calls next. The span of the request,
// behemoth.request, is then a child of the caller's span. A request without
// the headers, or with a traceparent that isn't valid, reaches next as it
// came.
//
// It reads the headers also when no trace is sent: the log lines of the
// request then carry the caller's trace ID, and its span ID, so that an
// operator can go from the caller's trace to the service's lines.
func continueTrace(next http.Handler) http.Handler {
	var w3c propagation.TraceContext
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(w3c.Extract(r.Context(), propagation.HeaderCarrier(r.Header))))
	})
}
