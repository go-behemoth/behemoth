package lab

import (
	"sync"
	"time"
)

// record is what the clients of a run did and were told. The checks at the
// end of the run read it.
type record struct {
	mu       sync.Mutex
	users    []*User
	sessions map[string]*session  // by token
	until    map[string]time.Time // when the cookie of a session token expires
	links    []usedLink
	secrets  map[string]string   // what must stay out of the logs, and what it is
	signUps  map[string][]string // the addresses of the clients that asked for a sign-up, by email
}

// session is a session that a client was given.
type session struct {
	user    *User
	pending bool   // it waits for a second factor
	ended   string // what ended it, or empty while it works
	unsure  bool   // whether an operation without a clear answer may have ended it
	known   string // the open entry that lets it work after it ended, or empty
}

// usedLink is a link of a message that did what it is for.
type usedLink struct{ path, token string }

func newRecord() *record {
	return &record{sessions: map[string]*session{}, until: map[string]time.Time{}, secrets: map[string]string{}, signUps: map[string][]string{}}
}

// signUp records that a client at an address asked to sign up with an email.
func (r *record) signUp(email, address string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.signUps[email] = append(r.signUps[email], address)
}

// secretFields are the fields of a request or an answer whose values must stay
// out of the logs.
var secretFields = map[string]bool{
	"password": true, "code": true, "token": true, "binding": true, "state": true,
	"secret": true, "uri": true, "recovery_codes": true, "authorization_url": true,
}

// keep records the secrets in a request's or an answer's body.
func (r *record) keep(body map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for field, value := range body {
		if !secretFields[field] {
			continue
		}
		switch value := value.(type) {
		case string:
			r.secrets[value] = field
		case []any:
			for _, one := range value {
				if text, ok := one.(string); ok {
					r.secrets[text] = field
				}
			}
		}
	}
}

func (r *record) secret(value, what string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.secrets[value] = what
}

// began records the session of token, which user was given.
func (r *record) began(token string, user *User, pending bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessions[token] = &session{user: user, pending: pending}
}

// lasts records the date of the cookie that carries a session token. It is the
// date of the session, and moves with it.
func (r *record) lasts(token string, until time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.until[token] = until
}

// end records that an operation ended the session of token.
func (r *record) end(token, operation string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.sessions[token]; s != nil && s.ended == "" {
		s.ended = operation
	}
}

// mayEnd records that an operation without a clear answer may have ended the
// session of token.
func (r *record) mayEnd(token string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.sessions[token]; s != nil {
		s.unsure = true
	}
}

// tokensOf returns the tokens of the user's sessions that have not ended. An
// operation that ends them is recorded for those that were there before it
// started: a sign-in during the operation may survive it.
func (r *record) tokensOf(user *User) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var found []string
	for token, s := range r.sessions {
		if s.user == user && s.ended == "" {
			found = append(found, token)
		}
	}
	return found
}

func (r *record) used(path, token string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.links = append(r.links, usedLink{path, token})
}
