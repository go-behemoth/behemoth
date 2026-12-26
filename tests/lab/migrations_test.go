package lab_test

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/go-behemoth/behemoth/tests/lab"
)

// killedAgainAndAgain kills a migration, and starts it again, until one comes to
// its end. Each gets a few statements further than the one before. after runs after
// each kill. The database rolls back what a killed one did, so the next one starts
// where the first did. It returns whether the last one came to its end.
//
// MySQL can't roll back, so M54 stops the migrations after the first kill that
// leaves something behind. There, only one is killed: before its statement number
// partway.
func killedAgainAndAgain(l *lab.Lab, partway int, after func()) (ended bool) {
	l.Helper()
	if l.Database().Product() == "mysql" {
		assert.True(l, l.KillMigration(partway), "the migration has fewer statements")
		after()
		l.KnownIssue("M54", "the next migration", func(l *lab.Lab) { l.Migrate() })
		return false
	}
	kills, further := 0, 3
	if l.Database().Product() == "sqlite" {
		further = 10 // it has several times the statements, and pull requests wait for it
	}
	for n := 1; l.KillMigration(n); n += further {
		kills++
		after()
	}
	l.Logf("the migration ended after %d kills", kills)
	assert.Greater(l, kills, 5)
	return true
}

// TestFirstMigrationKilled kills the migration that creates the tables, at one
// statement after the other. The one that comes to its end leaves a database that
// a replica can use.
func TestFirstMigrationKilled(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		if !killedAgainAndAgain(l, 60, func() {}) {
			return
		}
		l.Restart(1)
		stillServes(l, l.SignUp())
	}, lab.StartsEmpty)
}

// TestUpdateKilled kills the migration to a new release while the replicas of the
// older one serve. They go on working after each kill, on MySQL too, where some of
// the new columns and tables stay. Once a migration comes to its end, the new
// release starts, and its users can use what it brings.
func TestUpdateKilled(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		l.Migrate()
		l.Restart(1)
		l.Restart(2)
		c, u := l.SignedIn()
		l.Update()
		if !killedAgainAndAgain(l, 30, func() { stillServes(l, u) }) {
			return
		}
		stillServes(l, u)
		l.Restart(1)
		l.Restart(2)
		c.MustBe(u)
		usesNewPlugins(l, c, u)
	}, lab.StartsEmpty, lab.NeedsReplicas(2))
}

// TestMigrationsAtOnce starts three migrations at the same time, as when each
// replica migrates at its start. One changes the database, and the others find
// nothing left to do. The second time, the older release serves meanwhile, and the
// new one replaces it replica by replica. No request fails, except for M73.
func TestMigrationsAtOnce(t *testing.T) {
	lab.Run(t, func(l *lab.Lab) {
		atOnce := func() {
			l.Helper()
			applied := make([]bool, 3)
			var wg sync.WaitGroup
			for i := range applied {
				m := l.StartMigration()
				wg.Go(func() {
					var err error
					applied[i], err = m.Wait()
					assert.NoError(l, err)
				})
			}
			wg.Wait()
			changed := 0
			for _, one := range applied {
				if one {
					changed++
				}
			}
			assert.Equal(l, 1, changed, "the migrations that changed the database")
		}
		atOnce()
		l.Restart(1)
		l.Restart(2)
		c, u := l.SignedIn()

		load := l.Load(10, time.Minute, func(c *lab.Client) {
			visitor := l.NewUser()
			if c.SignUp(visitor).Unknown() || c.SignIn(visitor).Unknown() {
				return // it lost a deadlock with the migration, which is M73
			}
			c.MustBe(visitor)
			c.SignOut()
		})
		time.Sleep(300 * time.Millisecond)
		l.Update()
		atOnce()
		l.Restart(1)
		l.Restart(2)
		load.End()
		c.MustBe(u)
		usesNewPlugins(l, c, u)
	}, lab.StartsEmpty, lab.NeedsReplicas(2))
}

// halfway is a statement in the middle of the first migration, and one in the
// middle of the update, by database. Some of the changes have been made there.
var halfway = map[string]struct{ first, update int }{
	"sqlite": {120, 100}, "postgres": {40, 16}, "mysql": {60, 30}, "sqlserver": {100, 35},
}

// TestMigrationDuringAnother starts a migration while another one is halfway. It
// waits for the other one, and then finds nothing left to do.
func TestMigrationDuringAnother(t *testing.T) {
	lab.MostlyWaits(t)
	lab.Run(t, func(l *lab.Lab) {
		at := halfway[l.Database().Product()]
		during := func(n int) {
			l.Helper()
			one := l.PauseMigration(n, time.Second)
			other := l.StartMigration()
			applied, err := other.Wait()
			assert.NoError(l, err)
			assert.False(l, applied, "the second migration changed the database")
			applied, err = one.Wait()
			assert.NoError(l, err)
			assert.True(l, applied, "the first migration changed the database")
		}
		during(at.first)
		l.Restart(1)
		_, u := l.SignedIn()
		l.Update()
		during(at.update)
		stillServes(l, u)
	}, lab.StartsEmpty)
}

// stillServes signs a new user up, and u in.
func stillServes(l *lab.Lab, u *lab.User) {
	l.Helper()
	l.Client().SignUp(l.NewUser()).MustBeDone()
	c := l.Client()
	c.SignIn(u).MustBeDone()
	c.MustBe(u)
}

// usesNewPlugins gives u, who signed up with the older release, what only the
// current one has: a phone number, an account at a provider, and a second factor.
func usesNewPlugins(l *lab.Lab, c *lab.Client, u *lab.User) {
	l.Helper()
	phone := l.NewPhone()
	c.SendPhoneCode(phone).MustBeDone()
	c.ConfirmPhone(u, c.MessageTo(phone, lab.SMSVerification)).MustBeDone()
	u.Phone = phone
	l.Client().SignInByPhone(u).MustBeDone()
	c.LinkAt(lab.Acme, lab.Identity{Subject: u.Email, Email: u.Email}).MustBeDone()
	c.EnrollTwoFactor(u, lab.TOTP, "").MustBeDone()
	c.ConfirmTwoFactor(u, lab.TOTP, u.TOTPCode()).MustBeDone()
	again := l.Client()
	again.SignIn(u).MustBeDone()
	again.FinishSignIn(lab.TOTP, u.TOTPCode()).MustBeDone()
	again.MustBe(u)
}
