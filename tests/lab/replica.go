package lab

import (
	"cmp"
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

	"github.com/go-sql-driver/mysql"
	goredis "github.com/redis/go-redis/v9"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/telemetry"
)

// replicaVariable makes the test binary run a replica instead of the tests.
// Its value is a systemConfig as JSON. The program is a migration when that says so.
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
	signal.Ignore(os.Interrupt) // Ctrl+C reaches every process of the terminal, and the test stops the replica
	logger := telemetry.NewJSONLogger(os.Stdout, slog.LevelDebug)
	_ = mysql.SetLogger(driverLog{logger}) // it returns an error only for nil
	goredis.SetLogger(driverLog{logger})
	if err := replica(ctx, config, logger); err != nil {
		fmt.Fprintln(os.Stderr, "lab: the program failed:", err)
		return 1
	}
	return 0
}

// driverLog writes what the clients of MySQL and Redis log, such as a closed
// connection, to the replica's log. By default they write to standard error,
// where the lab looks for panics.
type driverLog struct{ logger telemetry.Logger }

// Print is the method that MySQL's driver calls.
func (l driverLog) Print(args ...any) {
	l.logger.Warn(context.Background(), "the MySQL driver: "+fmt.Sprint(args...), nil)
}

// Printf is the method that go-redis calls.
func (l driverLog) Printf(ctx context.Context, format string, args ...any) {
	l.logger.Warn(ctx, "go-redis: "+fmt.Sprintf(format, args...), nil)
}

func replica(ctx context.Context, config string, logger telemetry.Logger) error {
	var cfg systemConfig
	if err := json.Unmarshal([]byte(config), &cfg); err != nil {
		return err
	}
	if cfg.Migrate {
		return migrate(ctx, cfg, logger)
	}
	s, err := newSystem(ctx, cfg, reroute{cfg.Outside}, logger)
	if err != nil {
		return err
	}
	host, err := ownAddress(cfg.Outside)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", cmp.Or(cfg.Listen, net.JoinHostPort(host, "0")))
	if err != nil {
		return err
	}
	public := &withholding{Listener: listener}
	private, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		return err
	}
	control := serverOf(s.control(public))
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

// ownAddress returns the address of this process that the lab, at address,
// reaches: the one that a connection to the lab starts from. In a container, that
// is the container's own address. A UDP connection sends nothing when it starts.
func ownAddress(address string) (string, error) {
	conn, err := net.Dial("udp", address)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	host, _, err := net.SplitHostPort(conn.LocalAddr().String())
	return host, err
}

// reroute sends each request to one address, over plain HTTP. The request keeps
// the host that its URL names, as behind a gateway that ends TLS.
type reroute struct{ address string }

// connections is shared by every reroute, so that clients reuse connections.
var connections = &http.Transport{MaxIdleConnsPerHost: 100, IdleConnTimeout: 30 * time.Second}

func (t reroute) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.Host = req.URL.Host
	out.URL.Scheme, out.URL.Host = "http", t.address
	return connections.RoundTrip(out)
}
