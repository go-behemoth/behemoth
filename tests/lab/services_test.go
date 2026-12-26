package lab_test

import (
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/tests/lab"
)

// promptly is how long a request may take that doesn't need the service that
// fails. Behemoth waits longer than that for each service, so undisturbed finds a
// request that waits for one.
const promptly = 3 * time.Second

// undisturbed runs every request at once while a service fails that none of them
// needs. Each has to be done, without waiting for the service.
func undisturbed(l *lab.Lab, all []request) {
	l.Helper()
	var wg sync.WaitGroup
	for _, r := range all {
		wg.Go(func() {
			start := time.Now()
			a := r.do()
			if took := time.Since(start); !a.Done() || took > promptly {
				l.Errorf("%s, while another service failed: %v, after %s", r.name, a, took.Round(time.Millisecond))
			}
		})
	}
	wg.Wait()
}

// without returns the requests except the named ones.
func without(all []request, names ...string) []request {
	return slices.DeleteFunc(all, func(r request) bool { return slices.Contains(names, r.name) })
}

// TestMailOutage makes the receivers of the messages fail and hang. Sign-ups and
// sign-ins don't wait for them. A message that they refused is gone, since the
// send queue doesn't try again, and the user can ask for another one. A change of
// the address waits for the mail that warns its owner, and fails without it.
func TestMailOutage(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		l.Part("failing", func(l *lab.Lab) {
			all := requests(l)
			c, changing := l.SignedIn()
			c.VerifyEmail(c.Mail(changing, lab.MailVerification)).MustBeDone()
			newAddress := l.NewUser().Email

			l.MailReceiver().Fail(http.StatusServiceUnavailable)
			lost, unlucky := l.SignedIn()
			l.MailReceiver().Await(1)
			undisturbed(l, all)
			c.RequestEmailChange(newAddress).MustFail()
			l.Restore()

			lost.SendVerification(unlucky).MustBeDone() // the one from their sign-up is gone
			lost.VerifyEmail(lost.Mail(unlucky, lab.MailVerification)).MustBeDone()
			c.RequestEmailChange(newAddress).MustBeDone()
			c.Mail(changing, lab.MailChangeNotice)
			c.ConfirmEmailChange(changing, c.MessageTo(newAddress, lab.MailEmailChange)).MustBeDone()
		})
		l.Part("failing SMS", func(l *lab.Lab) {
			c, u := l.SignedIn()
			number := l.NewPhone()
			l.SMSReceiver().Fail(http.StatusServiceUnavailable)
			c.SendPhoneCode(number).MustBeDone()
			l.SMSReceiver().Await(1)
			l.Restore()
			c.SendPhoneCode(number).MustBeDone()
			c.ConfirmPhone(u, c.MessageTo(number, lab.SMSVerification)).MustBeDone()
		})
		// More mails than the queue has workers wait, and arrive afterwards.
		l.Part("frozen", func(l *lab.Lab) {
			all := requests(l)
			l.MailReceiver().Hang()
			undisturbed(l, all)
			waiting := l.SignUpMany(10)
			l.Restore()
			for _, u := range waiting.All() {
				l.Client().VerifyEmail(l.Client().Mail(u, lab.MailVerification)).MustBeDone()
			}
		})
	})
}

// TestLongMailOutage makes the receiver of the mail hang for longer than one
// send may take, and while more mails wait than the queue holds.
func TestLongMailOutage(t *testing.T) {
	const workers, queue = 4, 256
	lab.Bubble(t, func(l *lab.Lab) {
		l.MailReceiver().Hang()
		users := l.SignUpMany(20).All()
		l.Pass(15 * time.Second) // a send ends after 10 seconds
		l.Restore()
		l.Pass(time.Second)
		assert.Equal(l, len(users)-workers, arrived(l, users), "the first mail of each worker is lost")

		l.MailReceiver().Hang()
		users = l.SignUpMany(workers + queue + 10).All()
		l.Restore()
		l.Pass(time.Second)
		assert.Equal(l, workers+queue, arrived(l, users), "what the queue can't hold is lost")
		missed := users[slices.IndexFunc(users, func(u *lab.User) bool { return l.Mails(u, lab.MailVerification) == 0 })]
		l.Client().SendVerification(missed).MustBeDone()
		l.Client().VerifyEmail(l.Client().Mail(missed, lab.MailVerification)).MustBeDone()
	})
}

// arrived returns how many of the users got the mail of their sign-up.
func arrived(l *lab.Lab, users []*lab.User) (n int) {
	for _, u := range users {
		n += l.Mails(u, lab.MailVerification)
	}
	return n
}

// TestCalloutOutage makes the receiver fail that is asked about each sign-up. A
// sign-up that it can't answer is refused as a failure of the system, and
// nothing else waits for it.
func TestCalloutOutage(t *testing.T) {
	lab.MostlyWaits(t)
	lab.Run(t, func(l *lab.Lab) {
		refused := func(u *lab.User) {
			l.Helper()
			if a := l.Client().SignUp(u); a.Status != http.StatusServiceUnavailable || a.Code != "hook_unavailable" {
				l.Errorf("%v, want a 503 with hook_unavailable", a)
			}
		}
		all := without(requests(l), "sign up", "sign in with OAuth")
		u, other := l.NewUser(), l.NewUser()

		l.CalloutReceiver().Fail(http.StatusInternalServerError)
		refused(u)
		l.CalloutReceiver().Hang()
		start := time.Now()
		undisturbed(l, all)
		refused(u)
		if took := time.Since(start); took > 10*time.Second {
			l.Errorf("a sign-up waited for the receiver for %s, want about 5 seconds", took)
		}

		// A callout is sent up to three times, over 300 milliseconds or more.
		l.CalloutReceiver().Refuse()
		answer := make(chan *lab.Answer)
		go func() { answer <- l.Client().SignUp(other) }()
		l.CalloutReceiver().Await(1)
		l.Restore()
		(<-answer).MustBeDone()
		l.Client().SignUp(u).MustBeDone()
	})
}

// TestEventOutage makes the receiver of the events fail in each way. Every event
// arrives once it works again, and one whose answer was lost arrives twice.
func TestEventOutage(t *testing.T) {
	lab.MostlyWaits(t)
	lab.Run(t, func(l *lab.Lab) {
		during := func(fault func()) *lab.User {
			fault()
			u := l.SignUp()
			l.EventReceiver().Await(1)
			return u
		}
		failed := during(func() { l.EventReceiver().Fail(http.StatusInternalServerError) })
		cut := during(l.EventReceiver().Refuse)
		lost := during(l.EventReceiver().LoseAnswers)
		late := during(l.EventReceiver().Hang)
		l.Restore()

		for _, u := range []*lab.User{failed, cut, late} {
			assert.Len(l, l.Events(hooks.HookUserCreated, u, 1), 1)
		}
		twice := l.Events(hooks.HookUserCreated, lost, 2)
		assert.Equal(l, twice[0], twice[1])
	})
}

// TestLongEventOutage makes the receiver of the events fail for two days, and
// then for four. Behemoth sends an event 10 times over 76 to 83 hours, with up to
// a day between two attempts. The first outage loses nothing. In the second one,
// Behemoth gives up an early event and keeps a later one.
func TestLongEventOutage(t *testing.T) {
	lab.MostlyWaits(t)
	lab.Bubble(t, func(l *lab.Lab) {
		l.EventReceiver().Fail(http.StatusBadGateway)
		first := l.SignUp()
		l.Pass(day)
		second := l.SignUp()
		require.NoError(l, l.DeleteUser(first))
		l.Pass(day)
		l.Restore()
		l.Pass(27 * time.Hour) // a day, and up to a tenth more
		l.Event(hooks.HookUserCreated, first)
		l.Event(hooks.HookUserDeleted, first)
		l.Event(hooks.HookUserCreated, second)

		l.EventReceiver().Hang()
		early := l.SignUp()
		l.Pass(3 * day)
		later := l.SignUp()
		l.Pass(day)
		l.Restore()
		l.Pass(27 * time.Hour)
		l.Event(hooks.HookUserCreated, later)
		l.EventsGivenUp(early)
	}, lab.SendsEvents)
}

// TestProviderOutage makes an OAuth provider slow, frozen, and unreachable.
// Sign-ins there fail as failures of the system, and nothing else waits.
func TestProviderOutage(t *testing.T) {
	lab.MostlyWaits(t)
	lab.Run(t, func(l *lab.Lab) {
		person := func() (*lab.User, lab.Identity) {
			u := l.NewUser()
			u.Password = ""
			return u, lab.Identity{Subject: u.Email, Email: u.Email}
		}
		// Behemoth reads a provider's discovery document at its first sign-in.
		// No sign-in should wait for the call of another one.
		l.KnownIssue("M72", "frozen before the first sign-in", func(l *lab.Lab) {
			one := l.On(1)
			l.Provider(lab.Globex).Hang()
			var wg sync.WaitGroup
			for range 2 {
				wg.Go(func() {
					start := time.Now()
					a := one.Client().BeginOAuth(lab.Globex)
					if took := time.Since(start); took > callLimit+promptly {
						l.Errorf("%v, after %s, and one call may take %s", a, took.Round(time.Millisecond), callLimit)
					}
				})
			}
			wg.Wait()
			l.Restore()
			u, who := person()
			one.Client().SignInAt(u, lab.Globex, who).MustBeDone()
		})
		l.Part("slow", func(l *lab.Lab) {
			l.Provider(lab.Acme).Delay(300 * time.Millisecond)
			u, who := person()
			l.Client().SignInAt(u, lab.Acme, who).MustBeDone()
			c, _ := l.SignedIn()
			c.LinkAt(lab.Acme, lab.Identity{Subject: "linked", Email: "linked@example.com"}).MustBeDone()
			l.Restore()
		})
		for name, breakIt := range map[string]func(lab.Service){
			"frozen":      lab.Service.Hang,
			"unreachable": lab.Service.Refuse,
			"failing":     func(s lab.Service) { s.Fail(http.StatusBadGateway) },
			"no answers":  lab.Service.LoseAnswers,
		} {
			l.Part(name, func(l *lab.Lab) {
				all := without(requests(l), "sign in with OAuth")
				u, who := person()
				c := l.Client()
				callback := c.Approve(lab.Acme, c.BeginOAuth(lab.Acme).MustBeDone(), who)
				breakIt(l.Provider(lab.Acme))
				var wg sync.WaitGroup
				wg.Go(func() { undisturbed(l, all) })
				wg.Go(func() {
					other, at := person()
					l.Client().SignInAt(other, lab.Globex, at).MustBeDone()
				})
				c.CompleteOAuth(u, lab.Acme, callback).MustFail()
				wg.Wait()
				l.Restore()
				// The state of the first try is used up. The user starts again.
				c.CompleteOAuth(u, lab.Acme, callback).MustBeRefused("invalid_oauth_callback")
				c.SignInAt(u, lab.Acme, who).MustBeDone()
			})
		}
	}, lab.CallsLast(callLimit))
}

// callLimit is the limit of a call to a provider in TestProviderOutage. It has to
// be longer than promptly.
const callLimit = 4 * time.Second

// noToken is in the error of a user whose tokens of a provider are gone.
const noToken = "no usable token of this provider is stored"

// TestLongProviderOutage makes parts of a provider fail for hours, and checks
// what Behemoth goes on with: the keys and the refresh tokens that it has.
func TestLongProviderOutage(t *testing.T) {
	lab.Bubble(t, func(l *lab.Lab) {
		signIn := func(provider string) *lab.Answer {
			u := l.NewUser()
			u.Password = ""
			return l.Client().SignInAt(u, provider, lab.Identity{Subject: u.Email, Email: u.Email})
		}

		// The provider changes its key while its key set can't be read. Its
		// sign-ins fail, but not as forged ones, and work again within a minute.
		signIn(lab.Acme).MustBeDone()
		l.Pass(10 * time.Minute)
		l.PublishNewKey(lab.Acme)
		l.UseNewKey(lab.Acme)
		keys := l.Provider(lab.Acme).At("/jwks")
		keys.Fail(http.StatusServiceUnavailable)
		signIn(lab.Acme).MustFail()
		l.Restore()
		l.Pass(time.Minute)
		signIn(lab.Acme).MustBeDone()

		// The keys are kept for an hour, and for another one while the key set
		// can't be read.
		keys.Hang()
		l.Pass(2*time.Hour - time.Minute)
		signIn(lab.Acme).MustBeDone()
		l.Pass(time.Minute)
		signIn(lab.Acme).MustFail()
		l.Restore()
		l.Pass(time.Minute)
		signIn(lab.Acme).MustBeDone()

		// A refresh that the provider can't answer keeps the user's tokens.
		c, u := l.SignedIn()
		who := lab.Identity{Subject: u.Email, Email: u.Email}
		c.LinkAt(lab.Acme, who).MustBeDone()
		l.Provider(lab.Acme).At("/token").Fail(http.StatusServiceUnavailable)
		_, err := l.AccessToken(u, lab.Acme, who)
		require.Error(l, err)
		require.NotContains(l, err.Error(), noToken)
		l.Restore()
		_, err = l.AccessToken(u, lab.Acme, who)
		require.NoError(l, err)

		// When the answer to a refresh is lost, so is the new refresh token, and
		// the old one no longer works. The user has to sign in there again.
		l.OnReuse(lab.Acme, lab.ReuseRefused)
		l.Provider(lab.Acme).At("/token").LoseAnswers()
		_, err = l.AccessToken(u, lab.Acme, who)
		require.Error(l, err)
		l.Restore()
		_, err = l.AccessToken(u, lab.Acme, who)
		require.ErrorContains(l, err, noToken)
		l.Client().SignInAt(u, lab.Acme, who).MustBeDone()
		_, err = l.AccessToken(u, lab.Acme, who)
		require.NoError(l, err)
	})
}
