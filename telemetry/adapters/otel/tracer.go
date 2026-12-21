package behemothotel

import (
	"context"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/telemetry"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// NewTracer returns a telemetry.Tracer that records behemoth's spans with
// provider. A nil provider means the global one (otel.GetTracerProvider).
//
// Spans are started from the context behemoth is given, so they are
// children of whatever span the application's HTTP middleware put there.
//
// Every span is of the kind internal, except a telemetry.SpanRequest that no
// span of the process encloses: it is of the kind server, since it is then
// the span of the request in the process. That is the case without HTTP
// middleware that starts a span, and with middleware that only reads the
// caller's trace from the request's headers. A trace viewer that draws a
// graph of the services from the kinds of the spans then links the caller to
// behemoth.
func NewTracer(provider trace.TracerProvider) telemetry.Tracer {
	if provider == nil {
		provider = otel.GetTracerProvider()
	}
	return &tracer{tracer: provider.Tracer(scopeName)}
}

type tracer struct {
	tracer trace.Tracer
}

func (t *tracer) Start(ctx context.Context, name string, attrs behemoth.M) (context.Context, telemetry.Span) {
	opts := []trace.SpanStartOption{trace.WithAttributes(attributes(attrs)...)}
	if name == telemetry.SpanRequest && !inProcessParent(ctx) {
		opts = append(opts, trace.WithSpanKind(trace.SpanKindServer))
	}
	ctx, s := t.tracer.Start(ctx, name, opts...)
	return ctx, span{span: s}
}

// inProcessParent reports whether ctx holds a span that the process started,
// as opposed to none, or one that a propagator read from a request.
func inProcessParent(ctx context.Context) bool {
	sc := trace.SpanContextFromContext(ctx)
	return sc.IsValid() && !sc.IsRemote()
}

type span struct {
	span trace.Span
}

func (s span) SetAttributes(attrs behemoth.M) {
	s.span.SetAttributes(attributes(attrs)...)
}

// RecordError adds err as a span event and sets the span's status to Error.
// behemoth calls it for failures of the system only (telemetry.FinishSpan),
// so a refused request does not show as a failed span.
func (s span) RecordError(err error) {
	if err == nil {
		return
	}
	s.span.RecordError(err)
	s.span.SetStatus(codes.Error, err.Error())
}

func (s span) End() { s.span.End() }
