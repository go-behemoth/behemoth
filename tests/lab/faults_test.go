package lab_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/go-behemoth/behemoth/tests/lab"
)

// request is a valid request that a user has not sent yet. do may run more than
// once.
type request struct {
	name string
	do   func() *lab.Answer
}

// requests prepares one request of each kind, each for a user of its own.
func requests(l *lab.Lab) []request {
	l.Helper()
	in, _ := l.SignedIn()
	out, _ := l.SignedIn()
	fresh, returning := l.NewUser(), l.SignUp()

	magic := l.SignUp()
	l.Client().RequestMagicLink(magic).MustBeDone()
	magicLink := l.Client().Mail(magic, lab.MailMagicLink)

	verified := l.SignUp() // which sends the link
	verification := l.Client().Mail(verified, lab.MailVerification)

	forgetful := l.SignUp()
	l.Client().SignIn(forgetful).MustBeDone()
	l.Client().RequestPasswordReset(forgetful).MustBeDone()
	resetLink := l.Client().Mail(forgetful, lab.MailPasswordReset)
	password := lab.NewPassword()

	calling, caller := l.SignedIn()
	phone := l.NewPhone()
	calling.SendPhoneCode(phone).MustBeDone()
	phoneCode := calling.MessageTo(phone, lab.SMSVerification)

	careful, second := withTwoFactors(l)
	careful.SignIn(second).MustBeDone()
	careful.SendTwoFactorCode(lab.EmailCode).MustBeDone()
	factorCode := careful.Mail(second, lab.MailTwoFactorCode)

	acme, member := l.Client(), l.NewUser()
	member.Password = ""
	callback := acme.Approve(lab.Acme, acme.BeginOAuth(lab.Acme).MustBeDone(), lab.Identity{Subject: member.Email, Email: member.Email})

	return []request{
		{"read the session", in.Session},
		{"get a JWT", in.SessionToken},
		{"sign up", func() *lab.Answer { return l.Client().SignUp(fresh) }},
		{"sign in", func() *lab.Answer { return l.Client().SignIn(returning) }},
		{"follow a magic link", func() *lab.Answer { return l.Client().FollowMagicLink(magic, magicLink) }},
		{"verify an address", func() *lab.Answer { return l.Client().VerifyEmail(verification) }},
		{"reset a password", func() *lab.Answer { return l.Client().ResetPassword(forgetful, resetLink, password) }},
		{"confirm a number", func() *lab.Answer { return calling.ConfirmPhone(caller, phoneCode) }},
		{"pass the second factor", func() *lab.Answer { return careful.FinishSignIn(lab.EmailCode, factorCode.Code) }},
		{"sign in with OAuth", func() *lab.Answer { return acme.CompleteOAuth(member, lab.Acme, callback) }},
		{"sign out", out.SignOut},
	}
}

// withTwoFactors returns a new user with an authenticator app and codes by mail,
// and a client without a session.
func withTwoFactors(l *lab.Lab) (*lab.Client, *lab.User) {
	l.Helper()
	c, u := l.SignedIn()
	c.EnrollTwoFactor(u, lab.TOTP, "").MustBeDone()
	c.ConfirmTwoFactor(u, lab.TOTP, u.TOTPCode()).MustBeDone()
	c.EnrollTwoFactor(u, lab.EmailCode, "").MustBeDone()
	c.ConfirmTwoFactor(u, lab.EmailCode, c.Mail(u, lab.MailTwoFactorSetup).Code).MustBeDone()
	return l.Client(), u
}

// interrupted runs every request at once while something is broken, ends the
// fault after a second, and repeats those that failed. An outage must not look
// like the user's mistake or use up their link or code.
func interrupted(l *lab.Lab, all []request, breakIt func()) {
	l.Helper()
	breakIt()
	answers := make([]*lab.Answer, len(all))
	var wg sync.WaitGroup
	start := time.Now()
	for i, r := range all {
		wg.Go(func() {
			answers[i] = r.do()
			l.Logf("%6s %s: %v", time.Since(start).Round(time.Millisecond), r.name, answers[i])
		})
	}
	time.Sleep(time.Second)
	l.Restore()
	wg.Wait()
	for i, r := range all {
		if answers[i].Refused() {
			l.Errorf("%s, during the fault: %v", r.name, answers[i])
		}
		if answers[i].Done() {
			continue
		}
		// A sign-out that answers 503 because it couldn't write the session
		// cache has still ended the session, so the second try gets
		// session_revoked.
		if a := r.do(); !a.Done() && !(r.name == "sign out" && a.Code == "session_revoked") {
			l.Errorf("%s, after the fault: %v", r.name, a)
		}
	}
}

// TestDatabaseOutage makes the database slow, frozen, or unreachable for a
// second.
func TestDatabaseOutage(t *testing.T) {
	lab.MostlyWaits(t)
	lab.Run(t, func(l *lab.Lab) {
		l.Part("slow", func(l *lab.Lab) {
			interrupted(l, requests(l), func() { l.Database().Delay(200 * time.Millisecond) })
		})
		// A rate-limit count waits for 500 milliseconds by default.
		l.Part("too slow for the rate limits", func(l *lab.Lab) {
			interrupted(l, requests(l), func() { l.Database().Delay(700 * time.Millisecond) })
		})
		l.Part("frozen", func(l *lab.Lab) {
			interrupted(l, requests(l), func() { l.Database().Hang() })
		})
		l.Part("gone", func(l *lab.Lab) {
			interrupted(l, requests(l), func() { l.Database().Refuse() })
		})
	})
}

// TestRedisOutage does the same to Redis, and also makes it unreachable in the
// middle of a password reset.
func TestRedisOutage(t *testing.T) {
	lab.MostlyWaits(t)
	lab.Run(t, func(l *lab.Lab) {
		l.Part("slow", func(l *lab.Lab) {
			interrupted(l, requests(l), func() { l.Redis().Delay(200 * time.Millisecond) })
		})
		l.Part("too slow for the rate limits", func(l *lab.Lab) {
			interrupted(l, requests(l), func() { l.Redis().Delay(700 * time.Millisecond) })
		})
		l.Part("frozen", func(l *lab.Lab) {
			interrupted(l, requests(l), func() { l.Redis().Hang() })
		})
		// Redis stays frozen during the lookup and the deletion. Each takes about
		// half a second, because CacheTimeout limits the wait for the session
		// cache. Without that limit, go-redis holds each for at least 15 seconds.
		// The deletion can't clear the user's copies, so it changes nothing. The
		// second call, after the freeze, deletes the user.
		l.Part("frozen for longer", func(l *lab.Lab) {
			c, _ := l.SignedIn()
			left, leaving := l.SignedIn()
			for range 4 {
				l.Client().SignIn(leaving).MustBeDone()
			}
			l.Redis().Hang()
			start := time.Now()
			c.Session().MustBeDone()
			if err := l.DeleteUser(leaving); err == nil {
				l.Errorf("a user was deleted while Redis was frozen, although it held copies of their sessions")
			}
			if waited := time.Since(start); waited > 5*time.Second {
				l.Errorf("a lookup and a deletion waited for Redis for %s", waited)
			}
			l.Restore()
			left.Session().MustBeDone()
			if err := l.DeleteUser(leaving); err != nil {
				l.Errorf("delete the user again: %v", err)
			}
			refusedEverywhere(l, left)
		})
		l.Part("gone", func(l *lab.Lab) {
			interrupted(l, requests(l), func() { l.Redis().Refuse() })
		})
		l.Part("gone during a password reset", func(l *lab.Lab) {
			_, u := l.SignedIn()
			c := l.Client()
			c.RequestPasswordReset(u).MustBeDone()
			link, password := c.Mail(u, lab.MailPasswordReset), lab.NewPassword()
			// The slow database makes the reset take more than a second. Half a
			// second in, the rate limits have been counted, but the user's
			// sessions have not ended yet.
			l.Database().Delay(100 * time.Millisecond)
			answer := make(chan *lab.Answer)
			go func() { answer <- c.ResetPassword(u, link, password) }()
			time.Sleep(500 * time.Millisecond)
			l.Redis().Refuse()
			(<-answer).MustFail()
			l.Restore()
			l.KnownIssue("M45", "the reset runs again", func(l *lab.Lab) {
				l.Client().ResetPassword(u, link, password).MustBeDone()
			})
		})
	}, lab.NeedsRedis)
}

// oneByOne breaks something before each request, and repeats a request that
// failed after the fault. The second try may find that the first one took effect.
// It returns the requests that were refused during the fault, which should be
// none.
func oneByOne(l *lab.Lab, all []request, breakIt func()) (refused []string) {
	l.Helper()
	var failed []request
	for _, r := range all {
		breakIt()
		switch a := r.do(); {
		case a.Refused():
			refused = append(refused, fmt.Sprintf("%s: %v", r.name, a))
		case a.Unknown():
			l.Logf("%s: %v", r.name, a)
			failed = append(failed, r)
		}
	}
	l.Restore()
	for _, r := range failed {
		r.do()
	}
	return refused
}

// knownOn runs a part of a scenario that an open entry makes fail on one
// database: as a KnownIssue there, and as a Part on the others.
func knownOn(l *lab.Lab, product, entry, name string, part func(l *lab.Lab)) {
	l.Helper()
	if l.Database().Product() == product {
		l.KnownIssue(entry, name, part)
		return
	}
	l.Part(name, part)
}

// TestCutConnections ends the connection to the database at many points of its
// replies. The checks at the end of the run find a change that was half done.
func TestCutConnections(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		for n := 0; n < 2000; n += 230 {
			refused := oneByOne(l, requests(l), func() { l.Database().Cut(n) })
			knownOn(l, "postgres", "M69", fmt.Sprintf("after %d bytes", n), func(l *lab.Lab) {
				assert.Empty(l, refused, "refused during the fault")
			})
		}
	})
}

// TestLostCommits ends the connection at the first commit of each request, then
// at the second, and so on. The replica gets the same error whether or not the
// database carried out the commit.
func TestLostCommits(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		for after := range 4 {
			assert.Empty(l, oneByOne(l, requests(l), func() { l.Database().LoseCommit(after) }))
			assert.Empty(l, oneByOne(l, requests(l), func() { l.Database().FailCommit(after) }))
		}
	})
}

// TestBrokenReads makes the reads of each table fail after none, one, or two of
// their rows. If an adapter ignored that error, a sign-in could skip a second
// factor, and a password reset could leave a session alive. The lab checks both.
func TestBrokenReads(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		for _, table := range l.Tables() {
			_, careful := withTwoFactors(l)
			for after := range 3 {
				forgetful := l.SignUp()
				for range 3 {
					l.Client().SignIn(forgetful).MustBeDone()
				}
				l.Client().RequestPasswordReset(forgetful).MustBeDone()
				link := l.Client().Mail(forgetful, lab.MailPasswordReset)

				l.Database().Break(table, after)
				for _, a := range []*lab.Answer{
					l.Client().SignIn(careful),
					l.Client().ResetPassword(forgetful, link, lab.NewPassword()),
				} {
					if a.Refused() {
						l.Errorf("reads of %s end after %d rows: %v", table, after, a)
					}
				}
				l.Restore()
			}
		}
	})
}
