package lab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/webhook"
)

// The paths under hooksURL that the webhooks plugin posts to.
const (
	pathSignUp = "/sign-up"
	pathEvents = "/events"
)

// The receiver of the webhooks plugin rejects the sign-up of an address at
// BlockedDomain with the code BlockedCode.
const (
	BlockedDomain = "blocked.example.com"
	BlockedCode   = "blocked_address"
)

// Event is an event that the webhooks plugin sent.
type Event struct {
	ID    string         `json:"-"` // the same each time that the event is sent
	Point core.HookPoint `json:"type"`
	Data  map[string]any `json:"data"`
}

// userID returns the ID of the user that the event is about, or an empty text.
func (e Event) userID() string {
	for _, key := range []string{"user", "subject"} {
		if about, ok := e.Data[key].(map[string]any); ok {
			id, _ := about["id"].(string)
			return id
		}
	}
	return ""
}

// receiver is the application's service that the webhooks plugin calls. It
// answers a callout on each sign-up, and keeps the events.
type receiver struct {
	mu      sync.Mutex
	events  []Event
	bodies  []string      // of every request
	signUps []signUp      // that the plugin asked about
	arrived chan struct{} // closed when an event arrives, and replaced
}

// signUp is what a callout says about a sign-up.
type signUp struct{ email, address string }

func newReceiver() *receiver { return &receiver{arrived: make(chan struct{})} }

// serve answers a request of the plugin.
func (r *receiver) serve(w http.ResponseWriter, req *http.Request) error {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return err
	}
	if err := webhook.Verify(req.Header, body, time.Now(), hookSecret); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bodies = append(r.bodies, string(body))
	switch req.URL.Path {
	case pathSignUp:
		var callout struct {
			Data struct {
				Payload struct{ Email string }
				Caller  struct {
					Address string `json:"ip_address"`
				}
			}
		}
		if err := json.Unmarshal(body, &callout); err != nil {
			return err
		}
		r.signUps = append(r.signUps, signUp{callout.Data.Payload.Email, callout.Data.Caller.Address})
		answer := map[string]string{"action": "continue"}
		if strings.HasSuffix(callout.Data.Payload.Email, "@"+BlockedDomain) {
			answer = map[string]string{"action": "reject", "code": BlockedCode, "message": "Use another address."}
		}
		return json.NewEncoder(w).Encode(answer)
	case pathEvents:
		var event Event
		if err := json.Unmarshal(body, &event); err != nil {
			return err
		}
		event.ID = req.Header.Get(webhook.HeaderID)
		r.add(event)
		return nil
	}
	return errors.New("no such path")
}

// add keeps an event, and wakes those who wait for one. r.mu is held.
func (r *receiver) add(event Event) {
	r.events = append(r.events, event)
	close(r.arrived)
	r.arrived = make(chan struct{})
}

// await returns the events of point about a user, once n of them have arrived.
// It waits for them until ctx is done, since Behemoth sends in the background.
func (r *receiver) await(ctx context.Context, point core.HookPoint, userID string, n int) ([]Event, error) {
	for {
		r.mu.Lock()
		var found []Event
		for _, event := range r.events {
			if event.Point == point && event.userID() == userID {
				found = append(found, event)
			}
		}
		arrived := r.arrived
		r.mu.Unlock()
		if len(found) >= n {
			return found, nil
		}
		select {
		case <-arrived:
		case <-ctx.Done():
			return found, fmt.Errorf("%d of %d %s events arrived: %w", len(found), n, point, ctx.Err())
		}
	}
}

// received returns the bodies of the requests so far.
func (r *receiver) received() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.bodies...)
}

// Event waits for the event of point about u, and ends the test when none
// arrives.
func (l *Lab) Event(point core.HookPoint, u *User) Event {
	l.Helper()
	return l.Events(point, u, 1)[0]
}

// EventsGivenUp says that Behemoth has stopped sending the events of u, because
// the receiver failed for longer than it tries. The check at the end then expects
// that none has arrived.
func (l *Lab) EventsGivenUp(u *User) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.eventsGivenUp = true
}

// Events waits until n events of point about u have arrived, and returns all
// that have. An event that is sent again counts each time, under one ID.
func (l *Lab) Events(point core.HookPoint, u *User, n int) []Event {
	l.Helper()
	l.fakes()
	if !l.events {
		l.Fatal("lab: a Bubble has no events: pass SendsEvents to it")
	}
	ctx, cancel := context.WithTimeout(l.Context(), l.eventLimit)
	defer cancel()
	events, err := l.fakes().receiver.await(ctx, point, u.ID, n)
	if err != nil {
		l.Fatalf("%s: %v", u.Email, err)
	}
	return events
}
