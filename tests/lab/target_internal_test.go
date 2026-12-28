package lab

import (
	"flag"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/core/hooks"
)

// deployed starts a system of the lab's on the first combination of the flags, and
// returns a Lab for which it is a deployment.
func deployed(t *testing.T) (system, l *Lab) {
	t.Helper()
	// system = &Lab{TB: t, t: t, running: newRunning()}
	system = newLab(t)
	components := chosen.combinations[0]
	components.gateway = gatewayNone
	system.start(components)
	d, err := newDeployment("http://"+system.replicas[0].now.Load().address, authURL)
	require.NoError(t, err)
	require.NoError(t, d.answers())
	// l = &Lab{TB: t, t: t, running: newRunning()}
	l = newLab(t)
	l.target, l.addressOf = d, clientAddresses()
	return system, l
}

// On a deployment, a scenario runs as far as HTTP goes. What needs more is skipped,
// and nothing fails.
func TestRunsOnADeployment(t *testing.T) {
	system, l := deployed(t)
	parts, visits := 0, 0
	t.Run("deployment", func(t *testing.T) {
		runOn(t, l.target, func(l *Lab) {
			c, u := l.SignedIn()
			c.MustBe(u)
			for _, needsMore := range []func(l *Lab){
				func(l *Lab) { c.RequestPasswordReset(u).MustBeDone(); c.Mail(u, MailPasswordReset) },
				func(l *Lab) { l.Database().Delay(time.Second) },
				func(l *Lab) { l.MailReceiver().Hang() },
				func(l *Lab) { l.Event(hooks.HookUserCreated, u) },
				func(l *Lab) { l.Kill(1) },
				func(l *Lab) { l.On(1) },
				func(l *Lab) { _ = l.DeleteUser(u) },
				func(l *Lab) { l.Service() },
				func(l *Lab) { _, _ = l.VerifyJWT("") },
			} {
				l.Part("part", func(l *Lab) {
					parts++
					needsMore(l)
					t.Errorf("part %d went on", parts)
				})
			}
			load := l.Load(50, 10*time.Second, func(c *Client) { c.SignUp(l.NewUser()).MustBeDone() })
			time.Sleep(200 * time.Millisecond)
			load.mu.Lock()
			visits = load.visits
			load.mu.Unlock()
			l.Redis().Flush() // while visits are on their way
			t.Error("the scenario went on")
		}, nil)
	})
	assert.Equal(t, 9, parts)
	assert.Positive(t, visits)
	require.NoError(t, system.replicas[0].stop())
}

// The checks at the end need no more than HTTP, and find what is wrong.
func TestChecksOnADeployment(t *testing.T) {
	system, l := deployed(t)
	c, u := l.SignedIn()
	require.NoError(t, system.RevokeSessions(u)) // which l doesn't know
	stranger := l.SignUp()
	require.NoError(t, system.DeleteUser(&User{ID: stranger.ID})) // which l doesn't know either
	heard := &complaints{TB: t}
	l.TB = heard
	l.checking.Store(true)
	l.checkSystem()
	require.Len(t, heard.found, 2)
	assert.Contains(t, heard.found[0], "a session of "+u.Email+" ended on the deployment, and nothing ended it")
	assert.Contains(t, heard.found[1], stranger.Email+" can't sign in with their password")
	assert.NotEmpty(t, c.token())
	require.NoError(t, system.replicas[0].stop())
}

// A route that a deployment doesn't have skips the part, and is a refusal for the
// checks.
func TestMissingRoute(t *testing.T) {
	_, l := deployed(t)
	t.Run("skipped", func(t *testing.T) {
		one := *l
		one.TB, one.t = t, t
		one.Client().get("/no-such-route")
		t.Error("it went on")
	})
	l.checking.Store(true)
	assert.True(t, l.Client().get("/no-such-route").Refused())
}

// Needs that the components of a deployment may not meet skip the scenario.
func TestUnmetNeeds(t *testing.T) {
	assert.Empty(t, unmet([]Need{NeedsReplicas(3), WithoutEvents, DefaultHashCost}))
	for _, need := range []Need{
		StartsEmpty, RotatesSecrets, NeedsSecretManager, NeedsRedis, NeedsMemoryLimit(300),
		SessionsLast(time.Minute), MaxConnections(2), CallsLast(time.Second),
	} {
		assert.NotEmpty(t, unmet([]Need{need}))
	}
}

func TestTargetFlags(t *testing.T) {
	parse := func(args ...string) (choices, error) {
		options, flags := newOptions(), flag.NewFlagSet("lab", flag.ContinueOnError)
		options.register(flags)
		require.NoError(t, flags.Parse(args))
		return options.choices()
	}
	none, err := parse()
	require.NoError(t, err)
	assert.Nil(t, none.target)

	_, err = parse("-target", "https://auth.example.com")
	assert.ErrorIs(t, err, errNoTestSystem)
	_, err = parse("-target", "https://auth.example.com", "-target-is-a-test-system", "-keep")
	assert.ErrorIs(t, err, errKeepTarget)
	_, err = parse("-target-is-a-test-system")
	assert.ErrorContains(t, err, "-target, which is missing")
	_, err = parse("-target", "auth.example.com", "-target-is-a-test-system")
	assert.ErrorContains(t, err, "it takes a URL")

	found, err := parse("-target", "http://127.0.0.1:18080/custom/", "-target-base-url", "https://auth.example.com", "-target-is-a-test-system")
	require.NoError(t, err)
	l := &Lab{running: newRunning()}
	l.target = found.target
	assert.Equal(t, "https://auth.example.com", l.BaseURL())
	assert.Equal(t, "/custom/session", l.path("/session"))
	assert.Contains(t, commandOf("TestVisitors/target", found.target, combination{}, 7),
		" -run '^TestVisitors$' -count 1 -artifacts -target http://127.0.0.1:18080/custom -target-base-url https://auth.example.com -target-is-a-test-system -seed 7")
}

// Something else than Behemoth, or Behemoth at another path, is no deployment.
func TestDeploymentHasToAnswer(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	d, err := newDeployment(server.URL, "")
	require.NoError(t, err)
	assert.ErrorContains(t, d.answers(), "got 404")
	server.Close()
	d, err = newDeployment(server.URL, "")
	require.NoError(t, err)
	assert.Error(t, d.answers())
}
