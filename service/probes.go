package service

import (
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/telemetry"
)

// The paths of the probes, outside router.base_path. A route that the file
// mounts at the same method and path makes the start fail.
const (
	pathHealthz = "/healthz"
	pathReadyz  = "/readyz"
)

// readyTimeout bounds the reads of a /readyz check. It is under the one second
// that Kubernetes gives a probe by default, so that the service answers, and
// logs the reason, before the platform gives up on the probe.
const readyTimeout = 800 * time.Millisecond

// The messages of the lines that /readyz logs when its answer changes.
const (
	logNotReady = "not ready"
	logReady    = "ready again"
)

// The bodies of the probes' answers, in the shapes of every route's answers.
// The code of the 503 is the service's own: no error of the library has it.
const (
	bodyOK       = `{"status":"ok"}`
	bodyNotReady = `{"error":"the service isn't ready","code":"not_ready"}`
)

// probes answers the checks of a container's platform:
//
//   - GET /healthz answers 200 whenever the process serves. A platform that
//     restarts a container when the check fails has no reason to restart
//     this one, even while its database is down.
//   - GET /readyz answers 200 while the instance can read its storage
//     (engine.Instance.Ready), and 503 when it can't, or once a stop has
//     begun. A platform sends requests only to a container that is ready.
//
// The answer of /readyz doesn't say why the service isn't ready, since anyone
// who reaches the listener can ask. The log says it, at Warn when the answer
// turns to 503, and at Info when it turns back to 200. A stop logs nothing
// here, since serveUntil logs the line that says it began.
type probes struct {
	// ready is engine.Instance.Ready. serve sets it once start has returned,
	// before the server takes a connection.
	ready  func(context.Context) error
	logger telemetry.Logger

	stopping atomic.Bool // a stop has begun
	failing  atomic.Bool // the last check of ready failed
}

// register adds the probes to mux. serve calls it before start mounts the
// routes, so that nethttp refuses a route at the same method and path and the
// start fails with an error that names it. Registered later, the probe would
// make the mux panic.
func (p *probes) register(mux *http.ServeMux) {
	mux.HandleFunc(http.MethodGet+" "+pathHealthz, p.healthz)
	mux.HandleFunc(http.MethodGet+" "+pathReadyz, p.readyz)
}

func (p *probes) healthz(w http.ResponseWriter, _ *http.Request) {
	writeProbe(w, http.StatusOK, bodyOK)
}

func (p *probes) readyz(w http.ResponseWriter, r *http.Request) {
	if p.stopping.Load() {
		writeProbe(w, http.StatusServiceUnavailable, bodyNotReady)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
	err := p.ready(ctx)
	cancel()
	if err != nil {
		if p.failing.CompareAndSwap(false, true) {
			p.logger.Warn(r.Context(), logNotReady, behemoth.M{telemetry.FieldError: err.Error()})
		}
		writeProbe(w, http.StatusServiceUnavailable, bodyNotReady)
		return
	}
	if p.failing.CompareAndSwap(true, false) {
		p.logger.Info(r.Context(), logReady, nil)
	}
	writeProbe(w, http.StatusOK, bodyOK)
}

// stop makes /readyz answer 503 from now on, without a check. A check that
// is already running can still answer 200.
func (p *probes) stop() { p.stopping.Store(true) }

// writeProbe writes the answer of a probe. A proxy between the platform and
// the service must not keep it.
func writeProbe(w http.ResponseWriter, status int, body string) {
	header := w.Header()
	header.Set("Content-Type", "application/json")
	header.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}
