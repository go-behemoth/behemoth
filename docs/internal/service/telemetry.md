# The service: traces, metrics, and logs

This page holds the decisions about what the service sends over OTLP and what it logs. [ADR-0035](../decisions/0035-running-behemoth-as-a-service.md) has the choice of the OpenTelemetry variables. The code is in `service/otel.go`.

## OTLP over `http/protobuf` and `grpc`

**Context:** `OTEL_EXPORTER_OTLP_PROTOCOL` takes `grpc`, `http/protobuf`, or `http/json`. In SDK v1.47.0, the HTTP exporter of the traces has JSON and that of the metrics doesn't.

**Options considered:**

- *`http/protobuf` alone,* as `examples/init` does. A collector listens on 4318 for it by default.
- *`http/protobuf` and `grpc`.* Operators often point the variables at port 4317, which is gRPC. The HTTP exporters link gRPC already, since `go.opentelemetry.io/proto/otlp` imports it, so the gRPC exporters add 0.44 MB.
- *All three.* With `http/json`, the metrics would go out as protobuf, unlike what the variable says.

**Decision:** `http/protobuf`, the default, and `grpc`, chosen by the user on 2026-12-21. `http/json` is refused. With the SDK, the stripped binary grew from 15.4 MB to 24.6 MB, nearly all of it the SDK, protobuf, and gRPC.

## `serve` sets OpenTelemetry's error handler and logger

**Context:** OpenTelemetry reports the problems it meets in the background, such as a failed send, to a global error handler, and its own messages to a global logger. Both write text to standard error by default, which breaks the one stream of JSON lines.

**Decision:** `startExporting` sets both, to the JSON handler of the log, with the component `opentelemetry`. They are package-level state of OpenTelemetry, set by the composition root, and only when a signal is sent: the other commands, and a `serve` that sends nothing, leave them alone. The logger is the logr bridge over slog, which writes a message of verbosity `n` at the slog level `-n`. OpenTelemetry writes its warnings, such as attributes dropped at a limit, at verbosity 1, which would be under Info, so the handler `warnings` raises the level -1 to Warn. Its messages at verbosity 4, such as the settings of a provider, stay at Debug.

## A send that fails doesn't fail the stop

**Context:** The stop sends what the providers still hold, after the instance has closed and before the database does. A collector that is down makes the send fail.

**Options considered:**

- *Join the error to those of the stop.* The exit code would be 1, as when the queued messages weren't sent.
- *A line at Warn, and the exit code stays.*

**Decision:** a line at Warn. The traces and metrics describe the service's work and are no part of it: a mail that wasn't sent is lost work, and a span that wasn't sent is lost information about it. A collector outage during a rollout would otherwise mark every stopped pod as failed. The provider of the metrics returns its failure to `flush`, which logs `the traces and metrics weren't all sent`. That of the traces reports it to the error handler, which logs `opentelemetry failed`.

## The Go runtime's metrics go out with Behemoth's

**Context:** `serve` sets Go's memory limit from the container's (`fitMemory`). An operator who tunes it needs the heap and the garbage collector over time.

**Decision:** with the metrics, `startExporting` starts OpenTelemetry's runtime instrumentation (`go.opentelemetry.io/contrib/instrumentation/runtime`), chosen by the user on 2026-12-21. It sends `go.memory.used`, `go.memory.limit`, `go.goroutine.count`, and the other metrics of the Go semantic conventions.

## The listener continues a caller's trace

**Context:** The router starts `behemoth.request` from the request's context, and reads no trace header: in library mode, the application's middleware puts the caller's trace there, and often starts a server span of its own. The service has no such middleware. A trace viewer draws the graph of the services from the kinds of the spans, and needs a server span under the caller's client span.

**Options considered:**

- *`otelhttp` in front of the mux.* It reads the headers and starts a server span with the attributes of the HTTP semantic conventions. Each request would then have two spans, `otelhttp`'s and `behemoth.request`, and two sets of HTTP metrics, and the probes would need a filter. It adds a module of `contrib`.
- *A handler that only reads the headers, and `behemoth.request` as the server span.* `behemothotel`'s tracer starts `behemoth.request` as a server span when no span of the process encloses it: its parent is absent, or remote. Under an application's middleware span it stays internal, so library mode doesn't change. The route's span has the method, the route's pattern, and the status already.

**Decision:** the handler, `continueTrace`, and the server span, chosen by the user on 2026-12-21. It reads W3C Trace Context only, with `propagation.TraceContext` and not the global propagator, so `OTEL_PROPAGATORS` does nothing. It runs in front of CORS, so that the lines of a refused preflight and of a 413 carry the trace too. A request that the routes don't reach, such as a probe or a 404 of the mux, gets no span. The calls that Behemoth makes to other services carry no trace on: L90 in `docs/ongoing.md`.

## The caller's trace is read when no trace is sent

**Context:** Without a provider, the router starts no span, and `WithTraceIDs` finds none.

**Decision:** `continueTrace` runs whatever the variables say, chosen by the user on 2026-12-21. The context then holds the caller's span context, and `WithTraceIDs` writes the caller's trace ID and span ID on the request's lines. An operator who traces the gateway and not the service can still find the service's lines from a trace. A client chooses the IDs, as it can choose the request ID, so they help to find lines, and no check should trust them. The propagator accepts only IDs in hex of the right length, so a header can't put other text in the log.

## go-redis writes to the service's log

**Context:** go-redis reports some problems to a logger of its own besides returning them, such as a connection it can't open. By default the logger writes text to standard error.

**Decision:** `openKeyValue` sets go-redis's logger to `redisLog`, which writes to the service's log at Warn, with the component `go-redis`. The logger holds for the whole process, so the composition root sets it, and `redis.Opener` doesn't. go-redis passes no level with a message, so every line is at Warn.
