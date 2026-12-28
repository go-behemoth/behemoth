package lab

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Keep starts the system that the flags name, and leaves it running until
// Ctrl+C, to try things by hand. It prints where the replicas answer, and the
// commands that cause and end a fault. Without -keep it skips the test.
//
// It checks nothing, because the lab doesn't know what someone did by hand.
func Keep(t *testing.T) {
	t.Helper()
	switch {
	case !chosen.keep:
		t.Skip("lab: pass -keep, -v, and -timeout 0 to start a system and leave it running")
	case !testing.Verbose():
		t.Fatal("lab: -keep needs -v, or go test shows the addresses only at the end")
	case len(chosen.combinations) != 1:
		t.Fatalf("lab: -keep runs one system, and the flags name %d", len(chosen.combinations))
	}
	if end, ok := t.Deadline(); ok {
		t.Logf("go test ends this at %s. Pass -timeout 0 to keep it.", end.Format(time.TimeOnly))
	}
	interrupted, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// l := &Lab{TB: t, t: t, running: newRunning()}
	l := newLab(t)
	components := chosen.combinations[0]
	RotatesSecrets(&components)
	l.start(components)
	desk := httptest.NewServer(l.desk())
	defer desk.Close()
	l.Log(l.instructions(desk.URL))
	<-interrupted.Done()
	for _, replica := range l.living() {
		if err := replica.stop(); err != nil {
			l.Error(err)
		}
	}
}

// byHand is a fault that the desk can cause.
type byHand struct {
	path  string // with an example of its settings
	cause func(l *Lab, settings url.Values) error
}

// faultsByHand returns the faults that the desk can cause.
func faultsByHand() []byHand {
	number := func(settings url.Values, name string, cause func(n int)) error {
		n, err := strconv.Atoi(settings.Get(name))
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		cause(n)
		return nil
	}
	delay := func(settings url.Values, cause func(time.Duration)) error {
		d, err := time.ParseDuration(settings.Get("for"))
		if err != nil {
			return fmt.Errorf("for: %w", err)
		}
		cause(d)
		return nil
	}
	service := func(l *Lab, settings url.Values, cause func(Service) error) error {
		s, err := l.serviceNamed(settings.Get("name"))
		if err != nil {
			return err
		}
		return cause(s)
	}
	return []byHand{
		{"/database/delay?for=300ms", func(l *Lab, s url.Values) error { return delay(s, l.Database().Delay) }},
		{"/database/hang", func(l *Lab, _ url.Values) error { l.Database().Hang(); return nil }},
		{"/database/refuse", func(l *Lab, _ url.Values) error { l.Database().Refuse(); return nil }},
		{"/database/cut?after=1000", func(l *Lab, s url.Values) error { return number(s, "after", l.Database().Cut) }},
		{"/database/break?table=users&after=0", func(l *Lab, s url.Values) error {
			return number(s, "after", func(n int) { l.Database().Break(s.Get("table"), n) })
		}},
		{"/database/lose-commit?after=0", func(l *Lab, s url.Values) error { return number(s, "after", l.Database().LoseCommit) }},
		{"/database/fail-commit?after=0", func(l *Lab, s url.Values) error { return number(s, "after", l.Database().FailCommit) }},
		{"/redis/delay?for=300ms", func(l *Lab, s url.Values) error { return delay(s, l.Redis().Delay) }},
		{"/redis/hang", func(l *Lab, _ url.Values) error { l.Redis().Hang(); return nil }},
		{"/redis/refuse", func(l *Lab, _ url.Values) error { l.Redis().Refuse(); return nil }},
		{"/service/delay?name=acme&for=300ms", func(l *Lab, s url.Values) error {
			return service(l, s, func(at Service) error { return delay(s, at.Delay) })
		}},
		{"/service/hang?name=mail", func(l *Lab, s url.Values) error {
			return service(l, s, func(at Service) error { at.Hang(); return nil })
		}},
		{"/service/refuse?name=events", func(l *Lab, s url.Values) error {
			return service(l, s, func(at Service) error { at.Refuse(); return nil })
		}},
		{"/service/fail?name=callouts&status=503", func(l *Lab, s url.Values) error {
			return service(l, s, func(at Service) error { return number(s, "status", at.Fail) })
		}},
		{"/service/lose-answers?name=acme/token", func(l *Lab, s url.Values) error {
			return service(l, s, func(at Service) error { at.LoseAnswers(); return nil })
		}},
		{"/replica/kill?n=1", func(l *Lab, s url.Values) error { return number(s, "n", l.Kill) }},
		{"/replica/freeze?n=1", func(l *Lab, s url.Values) error { return number(s, "n", l.Freeze) }},
		{"/replica/restart?n=1", func(l *Lab, s url.Values) error { return number(s, "n", l.Restart) }},
		{"/secrets/add", func(l *Lab, _ url.Values) error { l.Secrets().Add(); l.Secrets().Await(); return nil }},
		{"/secrets/use?version=2", func(l *Lab, s url.Values) error {
			return number(s, "version", func(n int) { l.Secrets().Use(n); l.Secrets().Await() })
		}},
		{"/restore", func(l *Lab, _ url.Values) error { l.Restore(); return nil }},
	}
}

// serviceNamed returns an outside service by the name that the desk's commands
// use.
func (l *Lab) serviceNamed(name string) (Service, error) {
	switch name {
	case "mail":
		return l.MailReceiver(), nil
	case "sms":
		return l.SMSReceiver(), nil
	case "callouts":
		return l.CalloutReceiver(), nil
	case "secrets":
		return l.SecretManager(), nil
	case "events":
		return l.EventReceiver(), nil
	}
	switch id, path, one := strings.Cut(name, "/"); {
	case id != Acme && id != Globex:
		return Service{}, fmt.Errorf("name: %q is not mail, sms, callouts, events, secrets, %s, %s, or a path of a provider such as %s/token", name, Acme, Globex, Acme)
	case one:
		return l.Provider(id).At("/" + path), nil
	default:
		return l.Provider(id), nil
	}
}

// desk returns the handler that takes the commands of someone who tries things
// by hand.
func (l *Lab) desk() http.Handler {
	mux := http.NewServeMux()
	for _, fault := range faultsByHand() {
		path, _, _ := strings.Cut(fault.path, "?")
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			if err := l.try(func(l *Lab) error { return fault.cause(l, r.URL.Query()) }); err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			fmt.Fprintln(w, "done")
		})
	}
	mux.HandleFunc("GET /inbox", func(w http.ResponseWriter, _ *http.Request) {
		l.outside.inbox.mu.Lock()
		defer l.outside.inbox.mu.Unlock()
		out := json.NewEncoder(w)
		out.SetEscapeHTML(false) // a link has an &
		out.SetIndent("", "  ")
		_ = out.Encode(l.outside.inbox.messages)
	})
	mux.HandleFunc("GET /log/{n}", func(w http.ResponseWriter, r *http.Request) {
		n, err := strconv.Atoi(r.PathValue("n"))
		if err != nil || n < 1 || n > len(l.replicas) {
			http.Error(w, "no such replica", http.StatusNotFound)
			return
		}
		fmt.Fprintln(w, strings.Join(l.replicas[n-1].log(), "\n"))
	})
	return mux
}

// try runs do, which may fail or skip the test, and returns that as an error.
func (l *Lab) try(do func(l *Lab) error) (err error) {
	defer func() {
		switch ended := recover().(type) {
		case nil:
		case refusal:
			err = ended
		default:
			panic(ended)
		}
	}()
	return do(&Lab{
		TB:       attempt{l.TB},
		t:        l.t,
		running:  l.running,
		only:     l.only,
		coverDir: l.coverDir,
	})
}

// refusal is the error of something that would have ended the test.
type refusal string

func (r refusal) Error() string { return string(r) }

// attempt is a testing.TB that panics with a refusal where the test would end.
// The desk works on the goroutines of its server, which can't end a test.
type attempt struct{ testing.TB }

func (attempt) Errorf(format string, args ...any) { panic(refusal(fmt.Sprintf(format, args...))) }
func (attempt) Fatalf(format string, args ...any) { panic(refusal(fmt.Sprintf(format, args...))) }
func (attempt) Fatal(args ...any)                 { panic(refusal(fmt.Sprint(args...))) }
func (attempt) Skip(args ...any)                  { panic(refusal(fmt.Sprint(args...))) }

// instructions returns what Keep prints. desk is the URL of the desk.
func (l *Lab) instructions(desk string) string {
	var text strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&text, format+"\n", args...) }
	line("the system runs until Ctrl+C")
	for _, replica := range l.replicas {
		line("  %s: http://%s%s", replica.name, replica.now.Load().address, basePath)
	}
	if l.gateway != nil {
		line("  %s: http://%s:%d%s, with the client's address from the PROXY protocol, which curl --haproxy-protocol sends",
			l.gateway.name, l.gateway.address, firstLane, basePath)
	}
	line("  the database: %s", l.dsn)
	line("\nsign a user up:")
	line("  curl -i http://%s%s/sign-up/email -H 'Origin: %s' -H 'Content-Type: application/json' -d '%s'",
		l.replicas[0].now.Load().address, basePath, appURL, `{"email": "ada@example.com", "password": "correct horse battery"}`)
	line("\nread the messages that Behemoth sent, and the log of a replica:")
	line("  curl %s/inbox", desk)
	line("  curl %s/log/1", desk)
	line("\nbreak something, and end that with the last one:")
	for _, fault := range faultsByHand() {
		if l.redis == nil && strings.HasPrefix(fault.path, "/redis/") {
			continue
		}
		line("  curl -X POST '%s%s'", desk, fault.path)
	}
	return text.String()
}
