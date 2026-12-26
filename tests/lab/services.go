package lab

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"
)

// Service makes a service outside Behemoth fail: the receiver of its messages or
// webhooks, or an OAuth provider. Each method replaces the service's fault before
// it, and Lab.Restore ends every fault. Restore also fails the test for a fault
// that no request met, because such a test shows nothing.
//
// The lab runs the services itself, so these faults work with every combination
// of components, and in a Bubble.
type Service struct {
	l    *Lab
	name string // for the timeline
	at   string // the host, and the path when only that one fails
}

// MailReceiver returns the service that Behemoth posts its mail to.
func (l *Lab) MailReceiver() Service {
	return Service{l, "the mail receiver", placeOf(messagesURL + pathMail)}
}

// SMSReceiver returns the service that Behemoth posts its text messages to.
func (l *Lab) SMSReceiver() Service {
	return Service{l, "the SMS receiver", placeOf(messagesURL + pathSMS)}
}

// CalloutReceiver returns the service that the webhooks plugin asks about each
// sign-up.
func (l *Lab) CalloutReceiver() Service {
	return Service{l, "the callout receiver", placeOf(hooksURL + pathSignUp)}
}

// EventReceiver returns the service that the webhooks plugin sends events to.
func (l *Lab) EventReceiver() Service {
	return Service{l, "the event receiver", placeOf(hooksURL + pathEvents)}
}

// Provider returns an OAuth provider: Acme or Globex.
func (l *Lab) Provider(id string) Service { return Service{l, id, placeOf(issuerOf(id))} }

// At returns only a path of a service, such as "/token" of a provider, or "/2" of
// the secret manager.
func (s Service) At(path string) Service {
	return Service{s.l, s.name + path, s.at + path}
}

// placeOf returns the host and the path of an address.
func placeOf(address string) string { return strings.TrimPrefix(address, "https://") }

// Delay makes the service answer each request after d.
func (s Service) Delay(d time.Duration) {
	s.l.Helper()
	s.fail("answers "+d.String()+" late", &outage{delay: d})
}

// Slow makes the service answer each request after d, for the rest of the run. It
// is no fault, unlike Delay: a service may take that long, so every answer of
// Behemoth still has to be right, and Restore doesn't end it. While the service
// has a fault, the fault replaces it.
func (s Service) Slow(d time.Duration) {
	s.l.Helper()
	s.l.timeline.note("%s takes %s for each request", s.name, d)
	s.l.outside.mu.Lock()
	defer s.l.outside.mu.Unlock()
	s.l.outside.slow[s.at] = d
}

// Hang stops the service from answering until Restore. It then goes on with the
// requests whose callers still wait.
func (s Service) Hang() {
	s.l.Helper()
	s.fail("hangs", &outage{hang: true})
}

// Refuse makes the service end each connection without an answer. It does
// nothing with the request.
func (s Service) Refuse() {
	s.l.Helper()
	s.fail("ends each connection", &outage{refuse: true})
}

// Fail makes the service answer each request with status, and do nothing else.
func (s Service) Fail(status int) {
	s.l.Helper()
	s.fail(fmt.Sprintf("answers %d", status), &outage{status: status})
}

// LoseAnswers makes the service do what each request asks, and end the
// connection without an answer.
func (s Service) LoseAnswers() {
	s.l.Helper()
	s.fail("loses its answers", &outage{lose: true})
}

// Await waits until n requests have met the service's fault, and ends the test
// when that takes too long. Behemoth sends messages and events in the background.
func (s Service) Await(n int) {
	s.l.Helper()
	ctx, cancel := context.WithTimeout(s.l.Context(), answerLimit)
	defer cancel()
	if err := s.l.outside.awaitMeeting(ctx, s.at, n); err != nil {
		s.l.Fatalf("%s: %v", s.name, err)
	}
}

func (s Service) fail(what string, o *outage) {
	s.l.Helper()
	o.what, o.over, o.meeting = s.name+" "+what, make(chan struct{}), make(chan struct{})
	s.l.breaks(o.what)
	s.l.outside.fail(s.at, o)
}

// outage is what a service does with each request while it fails.
type outage struct {
	what   string // for the timeline
	delay  time.Duration
	hang   bool
	refuse bool
	lose   bool
	status int

	over    chan struct{} // closed when the fault ends
	met     int           // the requests that met it
	meeting chan struct{} // closed when a request meets it, and replaced
}

// fail gives the service at a place an outage, which replaces the one before.
func (o *outsideServices) fail(at string, outage *outage) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if before := o.outages[at]; before != nil {
		close(before.over)
	}
	o.outages[at] = outage
}

// restore ends the faults of every service, and returns those that no request
// met.
func (o *outsideServices) restore() (unmet []string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for at, outage := range o.outages {
		if outage.met == 0 {
			unmet = append(unmet, outage.what)
		}
		close(outage.over)
		delete(o.outages, at)
	}
	return unmet
}

// meet returns the outage that a request meets, or nil. A fault at the request's
// path goes before one of its whole host.
func (o *outsideServices) meet(r *http.Request) *outage {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, at := range placesOf(r) {
		if outage := o.outages[at]; outage != nil {
			outage.met++
			close(outage.meeting)
			outage.meeting = make(chan struct{})
			return outage
		}
	}
	return nil
}

// placesOf returns the places that a request goes to: its path, and its whole host.
func placesOf(r *http.Request) []string { return []string{r.Host + r.URL.Path, r.Host} }

// slowness returns how long the service takes for a request, as Slow says.
func (o *outsideServices) slowness(r *http.Request) time.Duration {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, at := range placesOf(r) {
		if d := o.slow[at]; d > 0 {
			return d
		}
	}
	return 0
}

func (o *outsideServices) awaitMeeting(ctx context.Context, at string, n int) error {
	for {
		o.mu.Lock()
		outage := o.outages[at]
		if outage == nil {
			o.mu.Unlock()
			return fmt.Errorf("it has no fault to wait for")
		}
		met, meeting := outage.met, outage.meeting
		o.mu.Unlock()
		if met >= n {
			return nil
		}
		select {
		case <-meeting:
		case <-ctx.Done():
			return fmt.Errorf("%d of %d requests met its fault: %w", met, n, ctx.Err())
		}
	}
}

// handle does with a request what the outage says. serve is what the service
// does otherwise.
func (o *outage) handle(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
	// The server notices that the caller gave up only after it has read the
	// body.
	body, err := io.ReadAll(r.Body)
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	switch {
	case o.refuse:
		panic(http.ErrAbortHandler)
	case o.status != 0:
		w.WriteHeader(o.status)
		return
	case o.lose:
		serve(httptest.NewRecorder(), r)
		panic(http.ErrAbortHandler)
	case o.hang:
		select {
		case <-o.over:
		case <-r.Context().Done():
			panic(http.ErrAbortHandler)
		}
	case o.delay > 0:
		select {
		case <-time.After(o.delay):
		case <-r.Context().Done():
			panic(http.ErrAbortHandler)
		}
	}
	serve(w, r)
}
