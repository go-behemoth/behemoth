package lab

import (
	"encoding/json"
	"regexp"
	"strings"
)

// checkSystem checks the invariants that need a running system. It sends each
// request from a new client, whose rate limits are unused.
//
// The lab can't inject faults yet, so every request with an unknown outcome is
// a failure. With faults, some of them will be expected.
func (l *Lab) checkSystem() {
	l.Helper()
	l.record.mu.Lock()
	unknown, links := l.record.unknown, l.record.links
	users := append([]*User(nil), l.record.users...)
	sessions := make(map[string]session, len(l.record.sessions))
	for token, s := range l.record.sessions {
		sessions[token] = *s
	}
	l.record.mu.Unlock()

	for _, request := range unknown {
		l.Errorf("nothing was wrong, and a request had no clear answer: %s", request)
	}
	for _, refusal := range l.outside.refusals() {
		l.Errorf("a service outside Behemoth refused a request: %s", refusal)
	}
	for _, replica := range l.replicas {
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
}

// checkSession checks that a session that ended is refused, and that one that
// did not still works, or still waits for the second factor.
func (l *Lab) checkSession(replica *Replica, token string, s session) {
	l.Helper()
	c := l.Client()
	c.only = replica
	c.hold(token)
	a := c.Session()
	switch {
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

// checkUser checks that a user who was created is there, and that only their
// newest password signs them in.
func (l *Lab) checkUser(u *User) {
	l.Helper()
	u.mu.Lock()
	exists, password, old := u.exists, u.Password, append([]string(nil), u.oldPasswords...)
	u.mu.Unlock()
	if password == "" {
		return
	}
	if !exists {
		old = append(old, password) // never signed up, or deleted
	} else if a := l.Client().SignIn(u); !a.Done() {
		l.Errorf("%s: %s can't sign in with their password", a, u.Email)
	}
	for _, password := range old {
		if a := l.Client().post("/sign-in/email", fields{"email": u.Email, "password": password}); a.Code != "invalid_credentials" {
			l.Errorf("%s: %s signed in with a password that is not theirs, want invalid_credentials", a, u.Email)
		}
	}
}

// shortCode matches what can be a one-time code of digits.
var shortCode = regexp.MustCompile(`\b\d{6}\b`)

// checkLogs checks the logs of the replicas, once they have stopped: they hold
// no secret, and no error that nothing explains.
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
	for value, what := range map[string]string{messageSecret: "the secret of the messages", oauthSecret: "the client secret", serviceKey: "the service key"} {
		secrets[value] = what
	}
	for _, replica := range l.replicas {
		for _, line := range replica.log() {
			var entry map[string]any
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				l.Errorf("%s logged a line that is no JSON: %.300s", replica.name, line)
				continue
			}
			if entry["level"] == "ERROR" {
				l.Errorf("nothing was wrong, and %s logged an error: %s", replica.name, line)
			}
			delete(entry, "time") // its fraction of a second can look like a code
			rest, _ := json.Marshal(entry)
			codes := map[string]bool{}
			for _, code := range shortCode.FindAllString(string(rest), -1) {
				codes[code] = true
			}
			for value, what := range secrets {
				if codes[value] || (len(value) > 6 && strings.Contains(string(rest), value)) {
					l.Errorf("%s logged a secret (%s): %s", replica.name, what, line)
				}
			}
		}
	}
}
