package lab_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/tests/lab"
)

// elsewhere prepares one request of each kind at one replica, and sends it to the
// other. Each works, so the second replica accepts the sessions, links, codes, and
// OAuth states of the first, and opens what it sealed. The same goes for a JWT.
func elsewhere(l *lab.Lab, stage string) {
	l.Helper()
	for _, way := range [][2]int{{1, 2}, {2, 1}} {
		from, to := way[0], way[1]
		for _, r := range repeats(l.On(from)) {
			sent(l, r, from, to, stage)
		}
		c, u := l.On(from).SignedIn()
		verified(l.On(to), c.SessionToken().MustBeDone(), u)
	}
}

// sent sends r, which replica from has prepared, to replica to. It must work.
func sent(l *lab.Lab, r repeated, from, to int, stage string) {
	l.Helper()
	if a := r.send(r.client.On(to)); !a.Done() {
		l.Errorf("%s: %s, prepared at replica %d and sent to replica %d: %v", stage, r.name, from, to, a)
	}
	if r.check != nil {
		r.check()
	}
}

// verified checks a JWT of u with the public keys that l's replica publishes.
func verified(l *lab.Lab, jwt *lab.Answer, u *lab.User) {
	l.Helper()
	token, _ := jwt.Body["token"].(string)
	id, err := l.VerifyJWT(token)
	assert.NoError(l, err)
	assert.Equal(l, u.ID, id)
}

// TestMasterSecretRotation rotates the master secret in the two steps of
// docs/api/secrets.md, while users sign up, in, and out. Each step reaches one
// replica before the other. No request fails, and what was made under the first
// version works to the end.
func TestMasterSecretRotation(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		secrets := l.Secrets()
		first := repeats(l)
		signedIn, u := l.SignedIn()
		jwt := signedIn.SessionToken().MustBeDone()
		who := lab.Identity{Subject: u.Email, Email: u.Email}
		signedIn.VerifyEmail(signedIn.Mail(u, lab.MailVerification)).MustBeDone()
		signedIn.LinkAt(lab.Acme, who).MustBeDone()

		load := l.Load(10, time.Minute, func(c *lab.Client) {
			visitor := l.NewUser()
			c.SignUp(visitor)
			c.SignIn(visitor)
			c.MustBe(visitor)
			c.SignOut()
		})
		secrets.HoldBack(2)
		version := secrets.Add()
		secrets.Await()
		elsewhere(l, "one replica holds the new version")
		secrets.CatchUp()
		secrets.Await()

		secrets.HoldBack(2)
		secrets.Use(version)
		secrets.Await()
		elsewhere(l, "one replica uses the new version")
		secrets.CatchUp()
		secrets.Await()
		load.End()

		for i, r := range first {
			sent(l, r, 1, 1+i%2, "both replicas use the new version")
		}
		signedIn.MustBe(u)
		verified(l, jwt, u)
		_, err := l.AccessToken(u, lab.Acme, who)
		assert.NoError(l, err)
	}, lab.NeedsReplicas(2), lab.RotatesSecrets)
}

// TestReplicaBehindARotation makes a version current that one replica doesn't hold,
// which docs/api/secrets.md warns about. The replica refuses what the other one
// makes. Once it has the version, it accepts the same sessions, links, and codes.
func TestReplicaBehindARotation(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		secrets := l.Secrets()
		before := repeats(l.On(1))
		secrets.HoldBack(2)
		secrets.Use(secrets.Add())
		secrets.Await()

		made := repeats(l.On(1))
		for _, r := range made {
			if r.name == "sign up" { // which needs nothing that the other replica made
				continue
			}
			if a := r.send(r.client.Twin().On(2)); a.Done() {
				l.Errorf("%s, at a replica without the version: %v", r.name, a)
			}
		}
		for _, r := range before {
			sent(l, r, 1, 2, "one replica lacks the current version")
		}
		l.Restore()
		for _, r := range made {
			sent(l, r, 1, 2, "after the replica got the version")
		}
	}, lab.NeedsReplicas(2), lab.RotatesSecrets)
}

// TestRetiredVersion takes the first version out of use after a rotation. Behemoth
// refuses to retire it while a password, a session, or a recovery code depends on
// it. Each of them moves when its user signs in, and the sealed values move with
// Reseal. The replicas then start without the version, and everyone still gets in.
// Without the retirement, they refuse to start.
func TestRetiredVersion(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		secrets := l.Secrets()
		c, u := l.SignedIn()
		c.VerifyEmail(c.Mail(u, lab.MailVerification)).MustBeDone()
		c.EnrollTwoFactor(u, lab.TOTP, "").MustBeDone()
		c.ConfirmTwoFactor(u, lab.TOTP, u.TOTPCode()).MustBeDone()
		who := lab.Identity{Subject: u.Email, Email: u.Email}
		c.LinkAt(lab.Acme, who).MustBeDone()

		version := secrets.Add()
		secrets.Await()
		secrets.Use(version)
		secrets.Await()

		refused := func(left string) {
			l.Helper()
			assert.ErrorContains(l, l.RetireVersion(1), left)
		}
		putBack := secrets.Remove(1)
		assert.ErrorContains(l, l.RestartFails(2), "aren't retired: 1.")
		putBack()
		l.Restart(2)

		refused("session")
		c.MustBe(u)
		refused("password")
		again := l.Client()
		again.SignIn(u).MustBeDone()
		again.FinishSignIn(lab.RecoveryCode, u.RecoveryCode()).MustBeDone()
		refused("recovery")
		c.NewRecoveryCodes(u).MustBeDone()
		require.NoError(l, l.RetireVersion(1))

		secrets.Remove(1)
		l.Restart(1)
		l.Restart(2)
		c.MustBe(u)
		for _, n := range []int{1, 2} {
			one := l.On(n).Client()
			one.SignIn(u).MustBeDone()
			one.FinishSignIn(lab.RecoveryCode, u.RecoveryCode()).MustBeDone()
		}
		app := l.Client()
		app.SignIn(u).MustBeDone()
		app.FinishSignIn(lab.TOTP, u.TOTPCode()).MustBeDone()
		_, err := l.AccessToken(u, lab.Acme, who)
		assert.NoError(l, err)
	}, lab.NeedsReplicas(2), lab.RotatesSecrets)
}

// TestSecretManagerOutage makes the secret manager fail. The replicas go on with
// the versions they hold. No replica can start meanwhile, and the error says why. A
// rotation made during the outage arrives after it.
func TestSecretManagerOutage(t *testing.T) {
	lab.MostlyWaits(t)
	lab.Run(t, func(l *lab.Lab) {
		for _, outage := range []struct {
			name   string
			begin  func()
			reason string
		}{
			{"hanging", l.SecretManager().Hang, "exceeded"},
			{"failing", func() { l.SecretManager().Fail(503) }, "503"},
		} {
			l.Part(outage.name, func(l *lab.Lab) {
				all := requests(l)
				outage.begin()
				time.Sleep(300 * time.Millisecond) // so that each replica asks for the secrets
				undisturbed(l, all)
				assert.ErrorContains(l, l.RestartFails(2), outage.reason)
				l.Secrets().Use(l.Secrets().Add())
				l.Restore()
				l.Restart(2)
				l.Secrets().Await()
				elsewhere(l, "after the outage")
			})
		}
	}, lab.NeedsReplicas(2), lab.NeedsSecretManager)
}
