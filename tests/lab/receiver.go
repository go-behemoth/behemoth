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
	arrived chan struct{} // closed when an event arrives, and replaced
}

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
			}
		}
		if err := json.Unmarshal(body, &callout); err != nil {
			return err
		}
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
		r.events = append(r.events, event)
		close(r.arrived)
		r.arrived = make(chan struct{})
		return nil
	}
	return errors.New("no such path")
}

// await returns the first event of point about a user. It waits for one until
// ctx is done, since Behemoth sends in the background.
func (r *receiver) await(ctx context.Context, point core.HookPoint, userID string) (Event, error) {
	for {
		r.mu.Lock()
		for _, event := range r.events {
			if event.Point == point && event.userID() == userID {
				r.mu.Unlock()
				return event, nil
			}
		}
		arrived := r.arrived
		r.mu.Unlock()
		select {
		case <-arrived:
		case <-ctx.Done():
			return Event{}, fmt.Errorf("no %s event arrived: %w", point, ctx.Err())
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
	if l.bubble {
		l.Fatal("lab: a Bubble has no events")
	}
	ctx, cancel := context.WithTimeout(l.Context(), l.eventLimit)
	defer cancel()
	event, err := l.outside.receiver.await(ctx, point, u.ID)
	if err != nil {
		l.Fatalf("%s: %v", u.Email, err)
	}
	return event
}
