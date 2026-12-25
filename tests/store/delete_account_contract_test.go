package store_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/store"
)

// errLastAccount is what keepOne returns when no account is left.
var errLastAccount = errors.New("the last account")

// keepOne is a check for DeleteAccountIf that keeps the user's last account.
func keepOne(remaining []*models.Account) error {
	if len(remaining) == 0 {
		return errLastAccount
	}
	return nil
}

// userWithAccounts creates a user with an account at acme and one at globex.
func userWithAccounts(t *testing.T, st *store.Store, name string) (user *models.User, acme, globex *models.Account) {
	t.Helper()
	ctx := context.Background()
	user = &models.User{Email: name + "@example.com"}
	require.NoError(t, st.CreateUser(ctx, user))
	acme = &models.Account{UserID: user.ID, ProviderID: "acme", AccountID: name, AccessToken: "token-" + name}
	require.NoError(t, st.CreateAccount(ctx, acme))
	globex = &models.Account{UserID: user.ID, ProviderID: "globex", AccountID: name}
	require.NoError(t, st.CreateAccount(ctx, globex))
	return user, acme, globex
}

// race runs the calls at the same moment and returns their errors.
func race(calls ...func() error) []error {
	results := make([]error, len(calls))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, call := range calls {
		wg.Go(func() {
			<-start
			results[i] = call()
		})
	}
	close(start)
	wg.Wait()
	return results
}

// deleteAccountIfContract checks Store.DeleteAccountIf: it deletes an account
// only if the check accepts the accounts that are left, also when two calls for
// one user, or a call and the user's deletion, happen at the same moment.
func deleteAccountIfContract(t *testing.T, name string, st *store.Store) {
	ctx := context.Background()

	t.Run("OneAtATime", func(t *testing.T) {
		user, acme, globex := userWithAccounts(t, st, "delete-if")
		other, _, _ := userWithAccounts(t, st, "delete-if-other")

		var seen []*models.Account
		require.NoError(t, st.DeleteAccountIf(ctx, user.ID, globex.ID, func(remaining []*models.Account) error {
			seen = remaining
			return nil
		}))
		require.Len(t, seen, 1, "the check sees the accounts that are left")
		assert.Equal(t, acme.ID, seen[0].ID)
		assert.Equal(t, "token-delete-if", seen[0].AccessToken, "with their tokens opened")

		before, err := st.FindAccountByID(ctx, acme.ID)
		require.NoError(t, err)
		err = st.DeleteAccountIf(ctx, user.ID, acme.ID, keepOne)
		assert.Equal(t, errLastAccount, err, "the check's error, as it is")
		after, err := st.FindAccountByID(ctx, acme.ID)
		require.NoError(t, err, "a refused delete is rolled back")
		assert.True(t, after.UpdatedAt.Equal(before.UpdatedAt), "with updated_at: %v became %v", before.UpdatedAt, after.UpdatedAt)

		unasked := func([]*models.Account) error {
			t.Error("the check ran without a deleted account")
			return nil
		}
		err = st.DeleteAccountIf(ctx, user.ID, globex.ID, unasked)
		assert.True(t, errs.IsNotFound(err), "an account that is gone: %v", err)
		err = st.DeleteAccountIf(ctx, other.ID, acme.ID, unasked)
		assert.True(t, errs.IsNotFound(err), "another user's account: %v", err)
		_, err = st.FindAccountByID(ctx, acme.ID)
		assert.NoError(t, err)
	})

	t.Run("TwoAtOnce", func(t *testing.T) {
		rounds := 20
		if strings.HasSuffix(name, "/sqlserver") {
			rounds = 5 // SQL Server can take seconds to find a deadlock
		}
		for n := range rounds {
			user, acme, globex := userWithAccounts(t, st, fmt.Sprintf("two-at-once-%d", n))
			got := race(
				func() error { return st.DeleteAccountIf(ctx, user.ID, acme.ID, keepOne) },
				func() error { return st.DeleteAccountIf(ctx, user.ID, globex.ID, keepOne) },
			)
			assert.ElementsMatch(t, []error{nil, errLastAccount}, got, "round %d", n)
			left, err := st.ListAccountsForUser(ctx, user.ID)
			require.NoError(t, err)
			require.Len(t, left, 1, "round %d", n)
		}
	})

	t.Run("DuringADeletion", func(t *testing.T) {
		// The deletion reads before it writes. On SQLite it then fails with
		// "database is locked", and on SQL Server it can lose a deadlock (M12
		// and M13 in docs/ongoing.md).
		if strings.HasSuffix(name, "/sqlite") || strings.HasSuffix(name, "/sqlserver") {
			t.Skip("the deletion can fail here whatever it meets")
		}
		for n := range 20 {
			user, acme, _ := userWithAccounts(t, st, fmt.Sprintf("during-a-deletion-%d", n))
			got := race(
				func() error { return st.DeleteAccountIf(ctx, user.ID, acme.ID, keepOne) },
				func() error { return st.DeleteUser(ctx, user.ID) },
			)
			assert.True(t, got[0] == nil || errs.IsNotFound(got[0]), "round %d, the account: %v", n, got[0])
			assert.NoError(t, got[1], "round %d, the user", n)
			left, err := st.ListAccountsForUser(ctx, user.ID)
			require.NoError(t, err)
			assert.Empty(t, left, "round %d", n)
		}
	})
}

// deadlockedTransactions ends the first transactions with a deadlock, after their
// writes. fail is how many.
type deadlockedTransactions struct {
	behemoth.Database
	fail, ran int
}

func (d *deadlockedTransactions) Transaction(ctx context.Context, fn behemoth.TransactionFunc) error {
	d.ran++
	return d.Database.Transaction(ctx, func(ctx context.Context, tx behemoth.Database) (any, error) {
		result, err := fn(ctx, tx)
		if err == nil && d.ran <= d.fail {
			err = errs.NewDeadlock("DeleteOne", errors.New("deadlock found"))
		}
		return result, err
	})
}

// DeleteAccountIf runs a transaction that lost a deadlock again, up to four
// times in all. In a caller's transaction it returns the error, because the
// deadlock ended the caller's writes too.
func TestDeleteAccountIfRetriesAfterADeadlock(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T, fail int) (*deadlockedTransactions, *store.Store, *models.Account) {
		tables, resolver := coreSchema(t)
		db := &deadlockedTransactions{Database: contractBackends()["sql/sqlite"](t, tables, resolver)}
		st := store.New(db, store.WithSchema(resolver))
		account := &models.Account{UserID: "u1", ProviderID: "acme", AccountID: "a1"}
		require.NoError(t, st.CreateAccount(ctx, account))
		db.fail, db.ran = fail, 0
		return db, st, account
	}
	accept := func([]*models.Account) error { return nil }

	t.Run("and succeeds", func(t *testing.T) {
		db, st, account := setup(t, 3)
		require.NoError(t, st.DeleteAccountIf(ctx, "u1", account.ID, accept))
		assert.Equal(t, 4, db.ran)
		_, err := st.FindAccountByID(ctx, account.ID)
		assert.True(t, errs.IsNotFound(err), "%v", err)
	})
	t.Run("and gives up", func(t *testing.T) {
		db, st, account := setup(t, 10)
		err := st.DeleteAccountIf(ctx, "u1", account.ID, accept)
		assert.True(t, errs.IsDeadlock(err), "%v", err)
		assert.Equal(t, 4, db.ran)
		_, err = st.FindAccountByID(ctx, account.ID)
		assert.NoError(t, err, "the account stays")
	})
	t.Run("but not after another error", func(t *testing.T) {
		db, st, account := setup(t, 0)
		assert.Equal(t, errLastAccount, st.DeleteAccountIf(ctx, "u1", account.ID, keepOne))
		assert.Equal(t, 1, db.ran)
	})
	t.Run("nor in a caller's transaction", func(t *testing.T) {
		_, st, account := setup(t, 0)
		checks := 0
		err := st.Transaction(ctx, func(ctx context.Context, tx *store.Store) error {
			return tx.DeleteAccountIf(ctx, "u1", account.ID, func([]*models.Account) error {
				checks++
				return errs.NewDeadlock("check", errors.New("deadlock found"))
			})
		})
		assert.True(t, errs.IsDeadlock(err), "%v", err)
		assert.Equal(t, 1, checks)
	})
}
