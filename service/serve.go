package service

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"runtime/debug"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/plugins/adapters/nethttp"
	"github.com/go-behemoth/behemoth/storage/database"
	"github.com/go-behemoth/behemoth/telemetry"
	behemothotel "github.com/go-behemoth/behemoth/telemetry/adapters/otel"
)

const serveSummary = "Run the service and serve its routes, until SIGTERM or an interrupt stops it."

// The messages of the log lines that serve writes, which a platform or a test
// can wait for.
const (
	logServing  = "serving"
	logStopping = "stopping"
	logStopped  = "stopped"
)

// serve runs "serve" with the arguments after it (args), until ctx ends or
// the service fails. root is the file system at "/", where serve reads the
// memory limit of its container. Its other parameters are those of run.
//
// A wrong flag and the usage go to stderr. Once the flags are read, every
// line goes to stdout, as JSON, since a container's platform collects and
// parses that log: the problems of the file, the log of the running service,
// and the result of its stop.
//
// The steps:
//
//  1. It checks the file and the variables of OpenTelemetry, as config
//     validate does (prepare and planExport), and sets the log's level from
//     log.level. It sizes the password hashes and the Go runtime's memory
//     limit to the container's memory limit (fitMemory).
//  2. It loads the certificate of server.tls, when the file names one, and
//     takes the port. A pair that can't be used, or a port in use, fails the
//     start before the database is opened.
//  3. It starts the exporters of the traces and the metrics that the
//     variables ask for (startExporting).
//  4. It starts the service (start) with the routes on a mux of its own,
//     which has the probes already. In front of the mux are, in this order,
//     the reading of the caller's trace (continueTrace), the answers to CORS,
//     and the limit on a request's body.
//  5. It serves until ctx ends, and then stops (serveUntil). The certificate's
//     files are read again meanwhile, and serve returns once that watch has
//     ended too.
//
// A line written while a span is active has the IDs of its trace and span,
// trace_id and span_id.
func serve(ctx context.Context, args, environ []string, root fs.FS, stdout, stderr io.Writer, factories []core.PluginFactory, openers []database.Opener) int {
	name := program + " serve"
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	var path string
	configFlag(flags, &path)
	flags.Usage = func() {
		fmt.Fprintf(stderr, "Usage: %s [-config file]\n\n%s\nIt writes its log to standard output, as JSON lines. It sends its traces and\nmetrics over OTLP when OTEL_EXPORTER_OTLP_ENDPOINT is set.\n\nFlags:\n", name, serveSummary)
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if flags.NArg() > 0 {
		fmt.Fprintf(stderr, "%s: unexpected argument %q\n\n", name, flags.Arg(0))
		flags.Usage()
		return exitUsage
	}

	// The level is Info until the file is read. The problems of the file are
	// at Error, so they are in the log whatever level the file sets.
	var level slog.LevelVar
	handler := slog.NewJSONHandler(stdout, &slog.HandlerOptions{Level: &level})
	tel := telemetry.New(behemothotel.WithTraceIDs(telemetry.NewSlogLogger(slog.New(handler))), nil, nil)
	logger := telemetry.Named(tel.Logger, program)
	// net/http logs a few errors of its own, such as a failed accept.
	errorLog := slog.NewLogLogger(handler.WithAttrs([]slog.Attr{slog.String(telemetry.FieldComponent, "net/http")}), slog.LevelWarn)

	cfg, app, err := prepare(path, environ, factories, openers)
	var problems []error
	if err != nil {
		problems = problemsOf(err)
	}
	plan, exportProblems := planExport(environ)
	if problems = append(problems, exportProblems...); len(problems) > 0 {
		for _, problem := range problems {
			logger.Error(ctx, "the configuration can't be used", behemoth.M{telemetry.FieldError: problem.Error()})
		}
		return exitFailure
	}
	fileLevel, _ := cfg.Log.level() // prepare has checked it
	level.Set(fileLevel)
	fit := fitMemory(root, environ, cfg, runtime.GOMAXPROCS(0), debug.SetMemoryLimit(-1))
	fit.apply(cfg)
	fit.log(ctx, logger)
	var certs *certificates
	if cfg.Server.TLS.on() {
		if certs, err = loadCertificates(ctx, cfg.Server.TLS, logger); err != nil {
			logger.Error(ctx, "the certificate can't be loaded", behemoth.M{telemetry.FieldError: err.Error()})
			return exitFailure
		}
	}
	listener, err := net.Listen("tcp", cfg.Server.Address)
	if err != nil {
		logger.Error(ctx, "the service can't listen", behemoth.M{telemetry.FieldError: err.Error()})
		return exitFailure
	}
	exported, err := startExporting(ctx, plan, handler)
	if err != nil {
		_ = listener.Close() // nothing has used it
		logger.Error(ctx, "the traces and metrics can't be sent", behemoth.M{telemetry.FieldError: err.Error()})
		return exitFailure
	}
	tel = exported.telemetry(tel)
	mux := http.NewServeMux()
	health := &probes{logger: logger}
	health.register(mux)
	driver := &routeMethods{FrameworkDriver: nethttp.New(mux)}
	svc, err := start(ctx, cfg, app, openers, driver, tel)
	if err != nil {
		_ = listener.Close() // nothing has used it
		logger.Error(ctx, "the service can't start", behemoth.M{telemetry.FieldError: err.Error()})
		// What the failed start traced and measured can show why it failed.
		flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.Server.ShutdownTimeout)
		exported.flush(flushCtx, logger)
		cancel()
		return exitFailure
	}
	svc.flush = func(ctx context.Context) { exported.flush(ctx, logger) }
	health.ready = svc.instance.Ready

	// The header of the request ID, as httpapi.NewRouter picks it.
	requestIDHeader := cfg.Router.RequestIDHeader
	if requestIDHeader == "" {
		requestIDHeader = telemetry.DefaultRequestIDHeader
	}
	// CORS comes before the limit, so that a script on a trusted origin can
	// read the answer of the limit. The caller's trace comes first, so that
	// the lines of both carry it.
	routes := continueTrace(newCORS(limitBodies(mux, cfg.Server.MaxBodyBytes, requestIDHeader, logger),
		svc.instance.Auth.Origins, cfg.Router, requestIDHeader, driver.methods, logger))

	logger.Info(ctx, logServing, behemoth.M{"address": listener.Addr().String()})
	server := cfg.Server.httpServer(routes, errorLog)
	if certs != nil {
		server.TLSConfig = certs.config()
		defer certs.background(ctx)()
	}
	if err := serveUntil(ctx, listener, server, cfg.Server, logger, health.stop, svc.close); err != nil {
		logger.Error(ctx, "the service didn't stop cleanly", behemoth.M{telemetry.FieldError: err.Error()})
		return exitFailure
	}
	logger.Info(ctx, logStopped, nil)
	return exitOK
}

// problemsOf returns the problems that prepare joined in err, one for each
// place to correct.
func problemsOf(err error) []error {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		return joined.Unwrap()
	}
	return []error{err}
}

// serveUntil serves on listener with server until ctx ends or the listener
// fails. It serves TLS when server has a TLSConfig, and HTTP/2 along with
// HTTP/1.1 then, as net/http does by default. Then it stops in this order:
//
//  1. The server turns keep-alives off: it closes its idle connections, and
//     each of the others after its next response. notReady runs, which makes
//     /readyz answer 503. The server goes on taking connections for
//     settings.ShutdownDelay, so that the platform and the load balancers in
//     front have time to stop sending requests.
//  2. The server stops taking connections, and waits for the requests in
//     progress. When the time runs out first, it closes their connections.
//  3. stop runs, which closes the instance, sends the traces and metrics
//     that are left, and closes the database. The instance sends the
//     messages that are still queued.
//
// Steps 2 and 3 share settings.ShutdownTimeout. A listener that fails skips
// step 1, or ends its delay. logger receives the line that says the stop
// began. serveUntil returns the listener's failure, joined with the errors of
// the stop, or nil when the service stopped cleanly after ctx ended.
func serveUntil(ctx context.Context, listener net.Listener, server *http.Server, settings Server, logger telemetry.Logger, notReady func(), stop func(context.Context) error) error {
	served := make(chan error, 1)
	go func() {
		if server.TLSConfig != nil {
			served <- server.ServeTLS(listener, "", "") // the certificate is in TLSConfig
			return
		}
		served <- server.Serve(listener)
	}()

	var failed error
	select {
	case <-ctx.Done():
		logger.Info(ctx, logStopping, nil)
		server.SetKeepAlivesEnabled(false)
		notReady()
		delay := time.NewTimer(settings.ShutdownDelay)
		select {
		case <-delay.C:
		case err := <-served:
			failed = fmt.Errorf("the listener failed: %w", err)
		}
		delay.Stop()
	case err := <-served:
		// Nothing has called Shutdown yet, so Serve returned on a failure.
		failed = fmt.Errorf("the listener failed: %w", err)
	}

	// ctx may have ended, so the stop gets a deadline of its own. It keeps
	// ctx's values.
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settings.ShutdownTimeout)
	defer cancel()
	stopped := server.Shutdown(stopCtx)
	if stopped != nil {
		stopped = errors.Join(fmt.Errorf("the requests in progress didn't finish: %w", stopped), server.Close())
	}
	if failed == nil {
		<-served // http.ErrServerClosed, at once after Shutdown began
	}
	return errors.Join(failed, stopped, stop(stopCtx))
}

// httpServer returns a server for handler with the timeouts of s. errorLog
// receives the errors that net/http logs itself.
func (s Server) httpServer(handler http.Handler, errorLog *log.Logger) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: s.ReadHeaderTimeout,
		ReadTimeout:       s.ReadTimeout,
		WriteTimeout:      s.WriteTimeout,
		IdleTimeout:       s.IdleTimeout,
		ErrorLog:          errorLog,
	}
}
