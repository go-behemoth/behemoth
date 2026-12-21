package service

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/plugins/adapters/nethttp"
	"github.com/go-behemoth/behemoth/storage/database"
	"github.com/go-behemoth/behemoth/telemetry"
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
// the service fails. Its other parameters are those of run.
//
// A wrong flag and the usage go to stderr. Once the flags are read, every
// line goes to stdout, as JSON, since a container's platform collects and
// parses that log: the problems of the file, the log of the running service,
// and the result of its stop.
//
// The steps:
//
//  1. It checks the file, as config validate does.
//  2. It takes the port, so that a port in use fails the start before the
//     database is opened.
//  3. It starts the service (start) with the routes on a mux of its own.
//  4. It serves until ctx ends, and then stops (serveUntil).
func serve(ctx context.Context, args, environ []string, stdout, stderr io.Writer, factories []core.PluginFactory, openers []database.Opener) int {
	name := program + " serve"
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	var path string
	configFlag(flags, &path)
	flags.Usage = func() {
		fmt.Fprintf(stderr, "Usage: %s [-config file]\n\n%s\nIt writes its log to standard output, as JSON lines.\n\nFlags:\n", name, serveSummary)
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

	handler := slog.NewJSONHandler(stdout, &slog.HandlerOptions{Level: slog.LevelInfo})
	tel := telemetry.New(telemetry.NewSlogLogger(slog.New(handler)), nil, nil)
	logger := telemetry.Named(tel.Logger, program)
	// net/http logs a few errors of its own, such as a failed accept.
	errorLog := slog.NewLogLogger(handler.WithAttrs([]slog.Attr{slog.String(telemetry.FieldComponent, "net/http")}), slog.LevelWarn)

	cfg, app, err := prepare(path, environ, factories, openers)
	if err != nil {
		for _, problem := range problemsOf(err) {
			logger.Error(ctx, "the configuration can't be used", behemoth.M{telemetry.FieldError: problem.Error()})
		}
		return exitFailure
	}
	listener, err := net.Listen("tcp", cfg.Server.Address)
	if err != nil {
		logger.Error(ctx, "the service can't listen", behemoth.M{telemetry.FieldError: err.Error()})
		return exitFailure
	}
	mux := http.NewServeMux()
	svc, err := start(ctx, cfg, app, openers, nethttp.New(mux), tel)
	if err != nil {
		_ = listener.Close() // nothing has used it
		logger.Error(ctx, "the service can't start", behemoth.M{telemetry.FieldError: err.Error()})
		return exitFailure
	}

	logger.Info(ctx, logServing, behemoth.M{"address": listener.Addr().String()})
	if err := serveUntil(ctx, listener, mux, cfg.Server, errorLog, logger, svc.close); err != nil {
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

// serveUntil serves handler on listener, with the timeouts of settings, until
// ctx ends or the listener fails. Then it stops in this order, within
// settings.ShutdownTimeout in all:
//
//  1. The server stops taking connections, and waits for the requests in
//     progress. When the time runs out first, it closes their connections.
//  2. stop runs, which closes the instance and then the database. The
//     instance sends the messages that are still queued.
//
// errorLog receives the errors that net/http logs itself, and logger the line
// that says the stop began. serveUntil returns the listener's failure,
// joined with the errors of the stop, or nil when the service stopped
// cleanly after ctx ended.
func serveUntil(ctx context.Context, listener net.Listener, handler http.Handler, settings Server, errorLog *log.Logger, logger telemetry.Logger, stop func(context.Context) error) error {
	server := settings.httpServer(handler, errorLog)
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()

	var failed error
	select {
	case <-ctx.Done():
		logger.Info(ctx, logStopping, nil)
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
