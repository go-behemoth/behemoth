package lab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/telemetry"
)

// replicaVariable makes the test binary run a replica instead of the tests.
// Its value is a systemConfig as JSON.
const replicaVariable = "BEHEMOTH_LAB_REPLICA"

// logServing is the line that a replica logs once it answers requests, with
// the addresses of its two listeners.
const logServing = "lab: serving"

// stopLimit is how long a replica may take to stop.
const stopLimit = 15 * time.Second

// runReplica runs one replica until SIGTERM, and returns its exit code. It
// logs JSON lines to standard output, down to the debug level, so that the lab
// can look for secrets in everything that Behemoth logs.
//
// It exits at once when its standard input ends. That is a pipe from the test's
// process, so a replica doesn't outlive a test that was killed.
func runReplica(config string) int {
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(3)
	}()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	if err := replica(ctx, config, telemetry.NewJSONLogger(os.Stdout, slog.LevelDebug)); err != nil {
		fmt.Fprintln(os.Stderr, "lab: the replica failed:", err)
		return 1
	}
	return 0
}

func replica(ctx context.Context, config string, logger telemetry.Logger) error {
	var cfg systemConfig
	if err := json.Unmarshal([]byte(config), &cfg); err != nil {
		return err
	}
	s, err := newSystem(ctx, cfg, &reroute{to: func(*http.Request) string { return cfg.Outside }}, logger)
	if err != nil {
		return err
	}
	public, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	private, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	control := serverOf(s.control())
	failed := make(chan error, 2)
	for _, serve := range []func() error{
		func() error { return s.server.Serve(public) },
		func() error { return control.Serve(private) },
	} {
		go func() { failed <- serve() }()
	}
	logger.Info(ctx, logServing, behemoth.M{"address": public.Addr().String(), "control": private.Addr().String()})

	select {
	case err := <-failed:
		return fmt.Errorf("a listener stopped: %w", err)
	case <-ctx.Done():
	}
	stopping, cancel := context.WithTimeout(context.Background(), stopLimit)
	defer cancel()
	return errors.Join(s.server.Shutdown(stopping), control.Shutdown(stopping), s.close(stopping))
}

// reroute sends each request to the address that to returns, over plain HTTP.
// The request keeps the host that its URL names, as behind a gateway that ends
// TLS. An empty address fails the request.
type reroute struct {
	to func(*http.Request) string
}

// connections is shared by every reroute, so that clients reuse connections.
var connections = &http.Transport{MaxIdleConnsPerHost: 100, IdleConnTimeout: 30 * time.Second}

func (t *reroute) RoundTrip(req *http.Request) (*http.Response, error) {
	address := t.to(req)
	if address == "" {
		return nil, fmt.Errorf("lab: nothing runs at %s", req.URL.Host)
	}
	out := req.Clone(req.Context())
	out.Host = req.URL.Host
	out.URL.Scheme, out.URL.Host = "http", address
	return connections.RoundTrip(out)
}
