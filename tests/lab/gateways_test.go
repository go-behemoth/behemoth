package lab_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth/tests/lab"
)

// TestForgedAddress has a client that names another address in X-Forwarded-For
// each time. Behemoth counts its attempts as those of one client all the same,
// and none of them as the attempts of the client whose address it names.
//
// Without a gateway, the lab adds a second line after the client's, as HAProxy
// does.
func TestForgedAddress(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		u := l.SignUp()
		owner, forger := l.Client(), l.Client()
		forged := [][]string{
			{"203.0.113.1"},
			{"203.0.113.2, 203.0.113.3"},
			{"203.0.113.4", "203.0.113.5"},
			{"203.0.113.6:4711"},
			{"[2001:db8::1]:4711"},
			{"127.0.0.1"}, // a trusted proxy, when the replicas are processes without a gateway
			{"unknown"},
			{""},
			{owner.Address()},
			{owner.Address() + ", " + owner.Address()},
		}
		for _, lines := range forged {
			forger.Header("X-Forwarded-For", lines...).SignInWith(u, lab.NewPassword()).MustBeRefused("invalid_credentials")
		}
		for n := range 3 {
			forger.Header("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", 100+n)).SignIn(u).MustBeRefused("rate_limited")
		}
		owner.SignIn(u).MustBeDone()

		// The check at the end compares the address that Behemoth names in the
		// callout of this sign-up.
		l.Client().Header("X-Forwarded-For", owner.Address()).SignUp(l.NewUser()).MustBeDone()
	})
}

// TestOriginBehindAGateway sends requests from pages of several origins. The
// gateway ends TLS, so Behemoth gets plain HTTP and compares the origin with its
// public address.
func TestOriginBehindAGateway(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		u := l.SignUp()
		own := l.BaseURL()
		l.Client().Header("Origin", own).SignIn(u).MustBeDone()
		otherScheme := "http" + strings.TrimPrefix(own, "https")
		if !strings.HasPrefix(own, "https") {
			otherScheme = "https" + strings.TrimPrefix(own, "http")
		}
		for _, origin := range []string{otherScheme, "https://evil.example", own + ".evil.example", "null"} {
			// A forwarded host or scheme must not make the origin a trusted one.
			c := l.Client().Header("Origin", origin).Header("X-Forwarded-Host", "evil.example").Header("X-Forwarded-Proto", "http")
			c.SignIn(u).MustBeRefused("untrusted_origin")
		}
	})
}
