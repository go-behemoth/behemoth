package lab

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-behemoth/behemoth/telemetry"
)

// Bubble runs a scenario as Run does, on a fake clock: Pass lets days go by at
// once. The clock starts on 1 January 2000, and stands still while anything
// runs. See package testing/synctest.
//
// The clock covers one process, so one replica runs in the test's, whatever
// -replicas and -in say, and requests reach it without a network. These things
// differ from Run:
//
//   - MongoDB is skipped: its driver always waits on the network, and the clock
//     then never moves.
//   - There is no Redis, whatever -kv says, because it has a clock of its own.
//   - The webhooks plugin sends no events, unless the scenario passes
//     SendsEvents. It looks for them in the database every 5 seconds, which is
//     700,000 times in six weeks.
//   - A scenario has no Part, because a subtest can't share the clock.
//   - The storages have no faults. The services outside Behemoth do. Send one
//     request at a time to an OAuth provider that hangs: a second one can wait
//     for the first at a lock, and the clock then never moves.
func Bubble(t *testing.T, scenario func(l *Lab), needs ...Need) {
	t.Helper()
	if len(chosen.combinations) == 0 {
		t.Fatal("lab: no components were chosen: call lab.Main from TestMain")
	}
	if chosen.target != nil {
		t.Skip("lab: not on a deployment (-target): this needs a fake clock")
	}
	inside := func(c *combination) { c.replicas, c.kv, c.in, c.gateway = 1, kvNone, inProcess, gatewayNone }
	for _, components := range meeting(append(needs, inside), chosen.combinations) {
		t.Run(components.name(), func(t *testing.T) {
			if components.database.Name == "mongo" {
				t.Skip("lab: the fake clock doesn't work with MongoDB")
			}
			dsn := startDatabase(t, components.database) // a container needs the real time
			synctest.Test(t, func(t *testing.T) {
				// 	// l := &Lab{TB: t, t: t, running: newRunning()}
				l := newLab(t)
				l.Cleanup(func() { l.explain(components, chosen.seed) })
				l.bubble = true
				l.startInside(components, dsn)
				scenario(l)
				l.finish()
			})
		})
	}
}

// Pass lets time go by in a Bubble. What is due by then has run when it
// returns, such as a purge.
func (l *Lab) Pass(d time.Duration) {
	l.Helper()
	if !l.bubble {
		l.Fatal("lab: Pass needs a Bubble")
	}
	time.Sleep(d)
	synctest.Wait()
	l.timeline.note("%s have passed", d)
}

// startInside starts the fakes and a replica in the test's process, on the
// database at dsn.
func (l *Lab) startInside(components combination, dsn string) {
	l.Helper()
	l.startOutside()
	l.events = components.events
	cfg := newConfig(components, dsn)
	cfg.NoEvents = !components.events
	if err := createTables(l.Context(), components.database, dsn); err != nil {
		l.Fatalf("create the tables: %v", err)
	}
	lines := &logLines{}
	// The instance outlives the test's context, which ends before the cleanup
	// that stops it.
	ctx := context.WithoutCancel(l.Context())
	s, err := newSystem(ctx, cfg, inMemory{l.outside}, telemetry.NewJSONLogger(lines, slog.LevelDebug))
	if err != nil {
		l.Fatal(err)
	}
	inside := &program{public: inMemory{s.server}, control: inMemory{s.control(nil)}}
	var stopped atomic.Bool
	inside.stop = sync.OnceValue(func() error {
		stopped.Store(true)
		ctx, cancel := context.WithTimeout(ctx, stopLimit)
		defer cancel()
		return s.close(ctx)
	})
	inside.kill = func() { _ = inside.stop() }
	inside.exited = func() string {
		if stopped.Load() {
			return "was stopped"
		}
		return ""
	}
	l.add(newReplica("replica 1", lines, inside))
}

// SendsEvents makes the webhooks plugin send events in a Bubble, as it does in
// Run. A day then takes about half a second.
func SendsEvents(c *combination) { c.events = true }

// inMemory passes each request to a handler, without a network.
type inMemory struct{ handler http.Handler }

func (t inMemory) RoundTrip(req *http.Request) (*http.Response, error) {
	in := req.Clone(req.Context())
	in.Host, in.RemoteAddr, in.RequestURI = req.URL.Host, "127.0.0.1:1", req.URL.RequestURI()
	in.URL = &url.URL{Path: req.URL.Path, RawPath: req.URL.RawPath, RawQuery: req.URL.RawQuery}
	if in.Body == nil {
		in.Body = http.NoBody
	}
	defer in.Body.Close()
	answer := httptest.NewRecorder()
	if aborted := serveInMemory(t.handler, answer, in); aborted {
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		return nil, io.ErrUnexpectedEOF
	}
	res := answer.Result()
	res.Request = req
	return res, nil
}

// serveInMemory reports whether the handler ended the connection, as net/http
// lets it do with a panic.
func serveInMemory(handler http.Handler, w http.ResponseWriter, r *http.Request) (aborted bool) {
	defer func() {
		switch v := recover(); v {
		case nil:
		case http.ErrAbortHandler:
			aborted = true
		default:
			panic(v)
		}
	}()
	handler.ServeHTTP(w, r)
	return false
}
