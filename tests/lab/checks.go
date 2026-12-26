package lab

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
)

// checkSystem ends every fault, and checks the invariants that need a running
// system. It sends each request from a new client, whose rate limits are
// unused.
func (l *Lab) checkSystem() {
	l.Helper()
	l.Restore()
	l.record.mu.Lock()
	links := l.record.links
	users := append([]*User(nil), l.record.users...)
	sessions := make(map[string]session, len(l.record.sessions))
	for token, s := range l.record.sessions {
		if s.known != "" {
			continue
		}
		known, until := *s, l.record.until[token]
		// The cookie's date has no fraction of a second, so within that second
		// the session may work or not.
		if now := time.Now(); known.ended == "" && !until.IsZero() && now.After(until) {
			if now.Before(until.Add(time.Second)) {
				continue
			}
			known.ended = "its expiry"
		}
		sessions[token] = known
	}
	l.record.mu.Unlock()

	asked := l.living()
	if l.target != nil {
		asked = []*Replica{{name: "the deployment"}} // which chooses the replica itself
	} else {
		for _, refusal := range l.outside.refusals() {
			l.Errorf("a service outside Behemoth refused a request: %s", refusal)
		}
		l.checkAddresses()
	}
	for _, replica := range asked {
		for token, s := range sessions {
			l.checkSession(replica, token, s)
		}
	}
	for _, link := range links {
		// The password is for a link that resets one. Behemoth checks it before
		// the link, so it has to be a valid one.
		a := l.Client().post(link.path, fields{"token": link.token, "password": NewPassword()})
		if !a.Refused() {
			l.Errorf("a link that was used works again: %s", a)
		}
	}
	for _, user := range users {
		l.checkUser(user)
	}
	if !l.events {
		return
	}
	limit := l.eventLimit
	if l.faulted() {
		limit += claimLimit
	}
	ctx, cancel := context.WithTimeout(l.Context(), limit)
	defer cancel()
	for _, user := range users {
		l.checkEvents(ctx, user)
	}
	l.checkDuplicates()
}

// checkSession checks that a session that ended is refused, and that one that
// did not still works, or still waits for the second factor.
func (l *Lab) checkSession(replica *Replica, token string, s session) {
	l.Helper()
	c := l.at(replica).Client()
	c.hold(token)
	a := c.Session()
	if s.ended != "" {
		// GET /session is also refused when only the user is gone. A JWT needs
		// nothing but the session.
		c.hold(token)
		if jwt := c.SessionToken(); !jwt.Refused() {
			l.Errorf("%s: %s gives a JWT for a session of %s after %s", jwt, replica.name, s.user.Email, s.ended)
		}
	}
	switch {
	case s.unsure && s.ended == "":
		if a.Unknown() || a.Done() && a.userID() != s.user.ID {
			l.Errorf("%s: a session of %s that may have ended, on %s", a, s.user.Email, replica.name)
		}
	case s.ended != "" && (!a.Refused() || a.Code == "session_pending"):
		l.Errorf("%s: a session of %s works on %s after %s", a, s.user.Email, replica.name, s.ended)
	case s.ended == "" && s.pending && a.Code != "session_pending":
		l.Errorf("%s: a session of %s waits for a second factor on %s", a, s.user.Email, replica.name)
	case s.ended == "" && !s.pending && !a.Done():
		l.Errorf("%s: a session of %s ended on %s, and nothing ended it", a, s.user.Email, replica.name)
	case s.ended == "" && !s.pending && a.userID() != s.user.ID:
		l.Errorf("%s: a session of %s is another user's on %s", a, s.user.Email, replica.name)
	}
}

// checkAddresses checks that Behemoth knew the address of each client that asked
// for a sign-up. Behemoth names the address in the callout, and counts the rate
// limits by it.
func (l *Lab) checkAddresses() {
	l.Helper()
	l.outside.receiver.mu.Lock()
	heard := slices.Clone(l.outside.receiver.signUps)
	l.outside.receiver.mu.Unlock()
	l.record.mu.Lock()
	defer l.record.mu.Unlock()
	for _, one := range heard {
		from, asked := l.record.signUps[one.email]
		if asked && !slices.Contains(from, one.address) {
			l.Errorf("%s signed up from %v, and Behemoth took %s for the client's address", one.email, from, one.address)
		}
	}
}

// checkUser checks that a user who was created is there, and that only their
// newest password signs them in. After a password change without a clear answer,
// the old or the new one may work, but not both.
func (l *Lab) checkUser(u *User) {
	l.Helper()
	u.mu.Lock()
	state, unsure, newest, maybe, old := u.state, u.unsureEmail, u.Password, slices.Clone(u.maybePasswords), slices.Clone(u.oldPasswords)
	u.mu.Unlock()
	if newest == "" || unsure {
		return
	}
	if state == absent {
		old = append(old, newest) // never signed up, or deleted
	} else {
		var works []string
		var a *Answer
		for _, password := range append(maybe, newest) {
			a = l.Client().SignInWith(u, password)
			if a.Done() {
				works = append(works, password)
			} else if a.Code != "invalid_credentials" {
				l.Errorf("%s: a sign-in of %s, want it done or invalid_credentials", a, u.Email)
			}
		}
		if len(works) == 0 && state == there {
			l.Errorf("%s: %s can't sign in with their password", a, u.Email)
		}
		if len(works) > 1 {
			l.Errorf("%s signed in with %d passwords", u.Email, len(works))
		}
	}
	for _, password := range old {
		if a := l.Client().post("/sign-in/email", fields{"email": u.Email, "password": password}); a.Code != "invalid_credentials" {
			l.Errorf("%s: %s signed in with a password that is not theirs, want invalid_credentials", a, u.Email)
		}
	}
}

// checkEvents checks that the receiver got the events of a user's creation and
// deletion. Behemoth stores them in the transaction of the change, so none may
// be missing. It sends one again only after a failure, and under the same ID.
func (l *Lab) checkEvents(ctx context.Context, u *User) {
	l.Helper()
	u.mu.Lock()
	id, state, givenUp := u.ID, u.state, u.eventsGivenUp
	u.mu.Unlock()
	if id == "" {
		return // never created, or with an answer that did not arrive
	}
	points := []core.HookPoint{hooks.HookUserCreated}
	if state == absent {
		points = append(points, hooks.HookUserDeleted)
	}
	for _, point := range points {
		if givenUp {
			if events, _ := l.outside.receiver.await(ctx, point, id, 0); len(events) > 0 {
				l.Errorf("%s: a %s event arrived after it was given up", u.Email, point)
			}
			continue
		}
		events, err := l.outside.receiver.await(ctx, point, id, 1)
		if err != nil {
			l.Errorf("%s: %v", u.Email, err)
			continue
		}
		if len(events) > 1 && !l.faulted() {
			l.Errorf("%s: nothing was wrong, and the %s event was sent %d times", u.Email, point, len(events))
		}
		for _, event := range events {
			if event.ID == "" || event.ID != events[0].ID {
				l.Errorf("%s: one %s event has the IDs %q and %q", u.Email, point, events[0].ID, event.ID)
			}
		}
	}
}

// checkDuplicates checks that no email address has two users, such as after a
// sign-up that was sent twice. The event of each user that was created names the
// address. A user who was deleted may sign up again.
func (l *Lab) checkDuplicates() {
	l.Helper()
	l.outside.receiver.mu.Lock()
	events := slices.Clone(l.outside.receiver.events)
	l.outside.receiver.mu.Unlock()
	gone, holder := map[string]bool{}, map[string]string{}
	for _, event := range events {
		if event.Point == hooks.HookUserDeleted {
			gone[event.userID()] = true
		}
	}
	for _, event := range events {
		id := event.userID()
		user, _ := event.Data["user"].(map[string]any)
		email, _ := user["email"].(string)
		if event.Point != hooks.HookUserCreated || email == "" || gone[id] {
			continue
		}
		if other := holder[email]; other != "" && other != id {
			l.Errorf("%s has two users, %s and %s", email, other, id)
		}
		holder[email] = id
	}
}

// excusedLine reports whether a log line was written while something was broken.
func (l *Lab) excusedLine(entry map[string]any) bool {
	at, ok := timeOf(entry)
	return ok && l.excused(at, at)
}

// timeOf returns the time of a log line.
func timeOf(entry map[string]any) (at time.Time, ok bool) {
	text, _ := entry["time"].(string)
	at, err := time.Parse(time.RFC3339Nano, text)
	return at, err == nil
}

// fraction matches the fraction of a second in a time, whose digits can look
// like a code.
var fraction = regexp.MustCompile(`\.\d+(Z|[+-]\d\d:\d\d)`)

// shortCode matches what can be a one-time code of digits.
var shortCode = regexp.MustCompile(`\b\d{6}\b`)

// secretsIn returns what each secret in text is. secrets holds what each value
// is.
func secretsIn(text string, secrets map[string]string) []string {
	text = fraction.ReplaceAllString(text, "$1")
	codes := map[string]bool{}
	for _, code := range shortCode.FindAllString(text, -1) {
		codes[code] = true
	}
	var found []string
	for value, what := range secrets {
		if codes[value] || (len(value) > 6 && strings.Contains(text, value)) {
			found = append(found, what)
		}
	}
	return found
}

// checkLogs checks the logs of the replicas, once they have stopped: they hold
// no secret, and no error that nothing explains. It also checks that the
// receiver of the webhooks plugin got no secret.
func (l *Lab) checkLogs() {
	l.Helper()
	l.record.mu.Lock()
	defer l.record.mu.Unlock()
	secrets := l.record.secrets
	for _, value := range l.outside.inbox.secrets() {
		secrets[value] = "a message"
	}
	for _, provider := range l.outside.providers {
		for _, value := range provider.secrets() {
			secrets[value] = "a token of " + provider.id
		}
	}
	for value, what := range map[string]string{messageSecret: "the secret of the messages", hookSecret: "the secret of the webhooks", oauthSecret: "the client secret", serviceKey: "the service key"} {
		secrets[value] = what
	}
	for name, lines := range l.logs() {
		for n, line := range lines.copy() {
			var entry map[string]any
			if err := json.Unmarshal([]byte(line), &entry); err != nil && !lines.isCut(n) {
				l.Errorf("%s logged a line that is no JSON: %.300s", name, line)
				continue
			}
			if entry["level"] == "ERROR" && !l.excusedLine(entry) && !l.deadlockLine(entry) {
				l.Errorf("nothing was wrong, and %s logged an error: %s", name, line)
			}
			for _, what := range secretsIn(line, secrets) {
				l.Errorf("%s logged a secret (%s): %s", name, what, line)
			}
		}
	}
	if l.gateway != nil {
		for _, line := range l.gateway.log() {
			for _, what := range secretsIn(line, secrets) {
				l.Errorf("the log of %s, which has the path of each request, has a secret (%s): %s", l.gateway.name, what, line)
			}
		}
	}
	for _, body := range l.outside.receiver.received() {
		for _, what := range secretsIn(body, secrets) {
			l.Errorf("the receiver of the webhooks got a secret (%s): %s", what, body)
		}
	}
}
