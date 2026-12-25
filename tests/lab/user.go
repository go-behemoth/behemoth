package lab

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// User is a person with an account, or one who is about to have it. The
// methods of a Client keep it as Behemoth should have it: a password reset
// that was done changes Password, for example.
type User struct {
	ID       string
	Email    string
	Password string // empty for a user who has none
	Username string // empty for a user who has none
	Phone    string // empty until the user confirmed it

	mu             sync.Mutex
	state          presence
	unsureEmail    bool            // a change of Email had no clear answer
	oldPasswords   []string        // never work again
	maybePasswords []string        // one works if a change without a clear answer was made
	factors        map[string]bool // the second-factor methods that are certainly on
	totpSecret     string
	totpStep       int64 // the last step whose code was used
	recovery       []string
	sessionsEnd    time.Time // when the last operation that ended all their sessions was answered
	eventsGivenUp  bool      // see EventsGivenUp
}

// presence is whether Behemoth has a user.
type presence int

const (
	absent     presence = iota // never created, or deleted
	maybeThere                 // a sign-up or a deletion had no clear answer
	there
)

// NewUser returns a person without an account, with an address and a password
// of their own.
func (l *Lab) NewUser() *User {
	name := strings.ToLower(rand.Text()[:10])
	u := &User{Email: name + "@example.com", Password: "correct horse " + rand.Text(), factors: map[string]bool{}}
	l.record.mu.Lock()
	defer l.record.mu.Unlock()
	l.record.users = append(l.record.users, u)
	return u
}

// NewPhone returns a phone number that nobody has.
func (l *Lab) NewPhone() string {
	var b [4]byte
	_, _ = rand.Read(b[:]) // never fails
	return fmt.Sprintf("+1415%010d", binary.BigEndian.Uint32(b[:]))
}

// NewPassword returns a password that nobody has.
func NewPassword() string { return "battery staple " + rand.Text() }

// SignUp returns a new user who signed up with an email and a password.
func (l *Lab) SignUp() *User {
	l.Helper()
	u := l.NewUser()
	l.Client().SignUp(u).MustBeDone()
	return u
}

// Users are people with an account.
type Users struct {
	all []*User
	l   *Lab
}

// SignUpMany returns n new users who signed up, ten at a time.
func (l *Lab) SignUpMany(n int) Users {
	l.Helper()
	users := make([]*User, n)
	for i := range users {
		users[i] = l.NewUser()
	}
	answers := make([]*Answer, n)
	var wg sync.WaitGroup
	for first := range 10 {
		wg.Go(func() {
			for i := first; i < n; i += 10 {
				answers[i] = l.Client().SignUp(users[i])
			}
		})
	}
	wg.Wait()
	for _, a := range answers {
		a.MustBeDone()
	}
	return Users{users, l}
}

// All returns every one of them.
func (u Users) All() []*User { return u.all }

// Any returns one of the users at random. -seed makes a run choose the same ones
// in the same order.
func (u Users) Any() *User { return u.all[u.l.choose(len(u.all))] }

// SignedIn returns a new user, and the client they are signed in at.
func (l *Lab) SignedIn() (*Client, *User) {
	l.Helper()
	u, c := l.SignUp(), l.Client()
	c.SignIn(u).MustBeDone()
	return c, u
}

// created records that Behemoth has the user, under id. The first ID stays, so
// that a later answer with another one is noticed.
func (u *User) created(id string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.state = there
	if u.ID == "" {
		u.ID = id
	}
}

// signedIn records that u signed in, and so exists. A sign-in can be answered
// after the user's deletion, when it was sent before.
func (u *User) signedIn(id string) {
	if deleted, _ := u.sessionsEnded(); !deleted {
		u.created(id)
	}
}

// sessionsEnded returns whether the user was deleted, and when the last
// operation that ended all their sessions was answered.
func (u *User) sessionsEnded() (deleted bool, last time.Time) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.state == absent && u.ID != "", u.sessionsEnd
}

// endedSessions records that such an operation has been answered now.
func (u *User) endedSessions() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.sessionsEnd = time.Now()
}

func (u *User) mayExist() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.state = maybeThere
}

func (u *User) deleted() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.state = absent
}

func (u *User) setPassword(password string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, old := range append(u.maybePasswords, u.Password) {
		if old != "" && old != password {
			u.oldPasswords = append(u.oldPasswords, old)
		}
	}
	u.Password, u.maybePasswords = password, nil
}

// maySetPassword records a change to password that had no clear answer.
func (u *User) maySetPassword(password string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.maybePasswords = append(u.maybePasswords, password)
}

func (u *User) mayHave(password string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Contains(u.maybePasswords, password)
}

func (u *User) mayChangeEmail() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.unsureEmail = true
}

// hasSecondFactor reports whether a method of the second factor is on.
func (u *User) hasSecondFactor() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.factors) > 0
}

func (u *User) setFactor(method string, on bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if on {
		u.factors[method] = true
	} else {
		delete(u.factors, method)
	}
}

// RecoveryCode returns a recovery code that the user has not used.
func (u *User) RecoveryCode() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.recovery) == 0 {
		return ""
	}
	code := u.recovery[0]
	u.recovery = u.recovery[1:]
	return code
}

// totpPeriod is the length of a step of TOTP.
const totpPeriod = 30 * time.Second

// TOTPCode returns a code of the user's authenticator app that it has not
// returned before. Behemoth takes each code once, and accepts the code of the
// next 30-second step too. A second call within a step therefore returns the
// next step's code, and a third call waits until that step begins.
func (u *User) TOTPCode() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	step := max(time.Now().Unix()/int64(totpPeriod.Seconds()), u.totpStep+1)
	u.totpStep = step
	time.Sleep(time.Until(time.Unix((step-1)*int64(totpPeriod.Seconds()), 0)))
	return totpCode(u.totpSecret, step)
}

// totpCode computes a code as RFC 6238 describes, with SHA-1 and six digits.
// It shares no code with the plugin, so that a mistake in the plugin shows.
func totpCode(secret string, step int64) string {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.TrimRight(secret, "="))
	if err != nil {
		return ""
	}
	mac := hmac.New(sha1.New, key)
	_ = binary.Write(mac, binary.BigEndian, step) // a hash takes every write
	sum := mac.Sum(nil)
	at := sum[len(sum)-1] & 0xf
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[at:])&0x7fffffff)%1_000_000)
}
