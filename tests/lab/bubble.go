package lab

import (
	"context"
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
//   - The webhooks plugin sends no events. It looks for them in the database
//     every 5 seconds, which is 700,000 times in six weeks.
//   - A scenario has no Part, because a subtest can't share the clock.
func Bubble(t *testing.T, scenario func(l *Lab)) {
	t.Helper()
	if len(chosen.combinations) == 0 {
		t.Fatal("lab: no components were chosen: call lab.Main from TestMain")
	}
	inside := func(c *combination) { c.replicas, c.kv, c.in = 1, kvNone, inProcess }
	for _, components := range meeting([]Need{inside}, chosen.combinations) {
		t.Run(components.name(), func(t *testing.T) {
			if components.database.Name == "mongo" {
				t.Skip("lab: the fake clock doesn't work with MongoDB")
			}
			dsn := startDatabase(t, components.database) // a container needs the real time
			synctest.Test(t, func(t *testing.T) {
				l := &Lab{TB: t, t: t, running: newRunning()}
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
	cfg := newConfig(components, dsn)
	cfg.NoEvents = true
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
	replica := &Replica{name: "replica 1", public: inMemory{s.server}, control: inMemory{s.control()}, lines: lines}
	var stopped atomic.Bool
	replica.stop = sync.OnceValue(func() error {
		stopped.Store(true)
		ctx, cancel := context.WithTimeout(ctx, stopLimit)
		defer cancel()
		return s.close(ctx)
	})
	replica.kill = func() { _ = replica.stop() }
	replica.exited = func() string {
		if stopped.Load() {
			return "was stopped"
		}
		return ""
	}
	l.add(replica)
}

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
	t.handler.ServeHTTP(answer, in)
	res := answer.Result()
	res.Request = req
	return res, nil
}
