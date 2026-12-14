package store_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// resealSecrets are the versions of the master secret in the reseal tests.
// Version 1 is testCrypto's, so the other contract parts' tokens open too.
var resealSecrets = map[int]string{1: strings.Repeat("cd", 32), 2: strings.Repeat("ef", 32), 3: strings.Repeat("01", 32)}

// storeAt returns a store over db whose encryptor holds the versions in
// held, and seals under current.
func storeAt(t *testing.T, db behemoth.Database, resolver behemoth.SchemaResolver, current int, held ...int) *store.Store {
	t.Helper()
	secrets := map[int]string{}
	for _, v := range held {
		secrets[v] = resealSecrets[v]
	}
	c, err := crypto.New(context.Background(), crypto.Config{Secrets: crypto.StaticSecretSource{Secrets: secrets, Current: current}}, nil)
	require.NoError(t, err)
	return store.New(db, store.WithSchema(resolver), store.WithEncryptor(c.AtRest))
}

// tokenBinding is the binding the store gives an account's token.
func tokenBinding(row map[string]any, column string) store.SealBinding {
	return store.SealBinding{Purpose: models.AccountTable + "." + column, Owner: fmt.Sprint(row[models.AccountID])}
}

// storedAccount reads the account with id as the database holds it, tokens
// sealed.
func storedAccount(t *testing.T, db behemoth.Database, id string) *models.Account {
	t.Helper()
	found, err := db.FindOne(context.Background(), &models.Account{}, clause.Expression{Conditions: []clause.Condition{
		{Field: models.AccountID, Operator: clause.OpEqual, Value: id}}})
	require.NoError(t, err)
	return found.(*models.Account)
}

// sealedVersion returns the key version of a sealed value.
func sealedVersion(t *testing.T, sealed string) int {
	t.Helper()
	v, err := store.SealedKeyVersion(sealed)
	require.NoError(t, err)
	return v
}

// resealContract checks ResealColumn and Store.Reseal: a reseal moves every
// value to the current version and keeps its plaintext, lists the values
// that don't open, leaves a value that a refresh replaced during the sweep,
// can be run again after it stopped, and is safe with two runs at once. The
// accounts table is emptied first, so that the counts are this part's own.
func resealContract(t *testing.T, db behemoth.Database, resolver behemoth.SchemaResolver) {
	ctx := context.Background()
	v1 := storeAt(t, db, resolver, 1, 1, 2)
	v2 := storeAt(t, db, resolver, 2, 1, 2)

	// seed empties accounts and creates n accounts through st, with an
	// access and a refresh token each, and an ID token on every other one.
	seed := func(t *testing.T, st *store.Store, n int) []*models.Account {
		t.Helper()
		require.NoError(t, db.DeleteAll(ctx, &models.Account{}))
		accounts := make([]*models.Account, n)
		for i := range accounts {
			a := &models.Account{UserID: "u-reseal", ProviderID: "github", AccountID: fmt.Sprintf("gh-%d", i),
				AccessToken: fmt.Sprintf("access-%d", i), RefreshToken: fmt.Sprintf("refresh-%d", i)}
			if i%2 == 0 {
				a.IDToken = fmt.Sprintf("id-%d", i)
			}
			require.NoError(t, st.CreateAccount(ctx, a))
			accounts[i] = a
		}
		return accounts
	}

	t.Run("MovesEveryValueAndKeepsItsPlaintext", func(t *testing.T) {
		accounts := seed(t, v1, 5) // 5 access, 5 refresh, 3 ID tokens
		current := &models.Account{UserID: "u-reseal", ProviderID: "github", AccountID: "gh-current", AccessToken: "access-current"}
		require.NoError(t, v2.CreateAccount(ctx, current))
		before := map[string]*models.Account{}
		for _, a := range append(accounts, current) {
			before[a.ID] = storedAccount(t, db, a.ID)
		}

		dry, err := v2.Reseal(ctx, 1, store.ResealOptions{DryRun: true})
		require.NoError(t, err)
		assert.Equal(t, store.ResealReport{Left: 13}, dry, "a dry run counts the values under version 1")
		for id, stored := range before {
			assert.Equal(t, stored, storedAccount(t, db, id), "a dry run writes nothing")
		}

		report, err := v2.Reseal(ctx, 1, store.ResealOptions{BatchSize: 2})
		require.NoError(t, err)
		assert.Equal(t, store.ResealReport{Resealed: 13}, report, "batches of 2, the last one short")
		for _, a := range accounts {
			stored := storedAccount(t, db, a.ID)
			for _, sealed := range []string{stored.AccessToken, stored.RefreshToken, stored.IDToken} {
				if sealed != "" {
					assert.Equal(t, 2, sealedVersion(t, sealed), "every value moves to the current version")
				}
			}
			assert.True(t, stored.UpdatedAt.Equal(before[a.ID].UpdatedAt), "updated_at stays: %v, was %v", stored.UpdatedAt, before[a.ID].UpdatedAt)

			opened, err := v2.FindAccountByID(ctx, a.ID)
			require.NoError(t, err)
			assert.Equal(t, []string{a.AccessToken, a.RefreshToken, a.IDToken}, []string{opened.AccessToken, opened.RefreshToken, opened.IDToken})
		}
		assert.Equal(t, before[current.ID].AccessToken, storedAccount(t, db, current.ID).AccessToken, "a value under the current version isn't read")

		again, err := v2.Reseal(ctx, 1, store.ResealOptions{})
		require.NoError(t, err)
		assert.Equal(t, store.ResealReport{}, again, "nothing is left to move")
	})

	t.Run("ListsTheValuesThatDontOpen", func(t *testing.T) {
		accounts := seed(t, v1, 3)
		// The access token of account 0 in account 1's row: its binding
		// names account 0. And a refresh token that isn't base64.
		copied := storedAccount(t, db, accounts[0].ID).AccessToken
		require.NoError(t, db.UpdateOne(ctx, &models.Account{}, clause.Expression{Conditions: []clause.Condition{
			{Field: models.AccountID, Operator: clause.OpEqual, Value: accounts[1].ID}}}, behemoth.M{models.AccountAccessToken: copied}))
		require.NoError(t, db.UpdateOne(ctx, &models.Account{}, clause.Expression{Conditions: []clause.Condition{
			{Field: models.AccountID, Operator: clause.OpEqual, Value: accounts[2].ID}}}, behemoth.M{models.AccountRefreshToken: "v1:not base64!"}))

		report, err := v2.Reseal(ctx, 1, store.ResealOptions{BatchSize: 1}) // a batch can hold only a value that doesn't open
		require.NoError(t, err)
		assert.Equal(t, 6, report.Resealed, "3 access, 3 refresh, 2 ID tokens, less the two that don't open")
		assert.Equal(t, 2, report.Left, "the two stay under version 1")
		require.Len(t, report.Failed, 2)
		failures := map[string]store.ResealFailure{}
		for _, f := range report.Failed {
			assert.Equal(t, models.AccountTable, f.Table)
			failures[f.Column] = f
		}
		assert.Equal(t, accounts[1].ID, failures[models.AccountAccessToken].Key)
		assert.True(t, errs.IsCode(failures[models.AccountAccessToken].Err, "invalid_payload"), "%v", failures[models.AccountAccessToken].Err)
		assert.Equal(t, accounts[2].ID, failures[models.AccountRefreshToken].Key)
		assert.True(t, errs.IsCode(failures[models.AccountRefreshToken].Err, "invalid_sealed_value"), "%v", failures[models.AccountRefreshToken].Err)
		assert.Equal(t, copied, storedAccount(t, db, accounts[1].ID).AccessToken, "a value that doesn't open stays as it is")
	})

	t.Run("KeepsAValueRefreshedDuringTheSweep", func(t *testing.T) {
		accounts := seed(t, v1, 3)
		refreshed := accounts[1].ID
		report, err := v2.ResealColumn(ctx, &models.Account{}, models.AccountAccessToken, 1, store.ResealOptions{},
			func(row map[string]any) store.SealBinding {
				if row[models.AccountID] == refreshed {
					_, err := v2.UpdateAccount(ctx, refreshed, behemoth.M{models.AccountAccessToken: "access-refreshed"})
					require.NoError(t, err)
				}
				return tokenBinding(row, models.AccountAccessToken)
			})
		require.NoError(t, err)
		assert.Equal(t, store.ResealReport{Resealed: 2, Changed: 1}, report)
		opened, err := v2.FindAccountByID(ctx, refreshed)
		require.NoError(t, err)
		assert.Equal(t, "access-refreshed", opened.AccessToken, "the refresh stays")
	})

	t.Run("RunsAgainAfterItStopped", func(t *testing.T) {
		accounts := seed(t, v1, 5)
		stopped, stop := context.WithCancel(ctx)
		defer stop()
		calls := 0
		first, err := v2.ResealColumn(stopped, &models.Account{}, models.AccountAccessToken, 1, store.ResealOptions{BatchSize: 2},
			func(row map[string]any) store.SealBinding {
				if calls++; calls == 2 {
					stop() // the write of the second value fails
				}
				return tokenBinding(row, models.AccountAccessToken)
			})
		require.Error(t, err, "the reseal ends with the context")
		assert.Equal(t, 1, first.Resealed, "the report so far")

		second, err := v2.ResealColumn(ctx, &models.Account{}, models.AccountAccessToken, 1, store.ResealOptions{BatchSize: 2},
			func(row map[string]any) store.SealBinding { return tokenBinding(row, models.AccountAccessToken) })
		require.NoError(t, err)
		assert.Equal(t, store.ResealReport{Resealed: 4}, second, "the next run moves what is left")
		for _, a := range accounts {
			assert.Equal(t, 2, sealedVersion(t, storedAccount(t, db, a.ID).AccessToken))
		}
	})

	t.Run("TwoRunsAtOnce", func(t *testing.T) {
		accounts := seed(t, v1, 20) // 50 values
		var wg sync.WaitGroup
		reports := make([]store.ResealReport, 2)
		for i := range reports {
			wg.Go(func() {
				var err error
				reports[i], err = v2.Reseal(ctx, 1, store.ResealOptions{BatchSize: 5})
				assert.NoError(t, err)
			})
		}
		wg.Wait()
		assert.Equal(t, 50, reports[0].Resealed+reports[1].Resealed, "each value is written once: %+v", reports)
		assert.Zero(t, reports[0].Left+reports[1].Left)
		for _, a := range accounts {
			opened, err := v2.FindAccountByID(ctx, a.ID)
			require.NoError(t, err)
			assert.Equal(t, []string{a.AccessToken, a.RefreshToken, a.IDToken}, []string{opened.AccessToken, opened.RefreshToken, opened.IDToken})
			assert.Equal(t, 2, sealedVersion(t, storedAccount(t, db, a.ID).AccessToken))
		}
	})

	t.Run("RefusesWhatItCantDo", func(t *testing.T) {
		accounts := seed(t, v2, 1)
		sealed := storedAccount(t, db, accounts[0].ID).AccessToken
		_, err := v2.Reseal(ctx, 2, store.ResealOptions{})
		assert.True(t, errs.IsValidationError(err), "the current version: %v", err)
		assert.Equal(t, sealed, storedAccount(t, db, accounts[0].ID).AccessToken, "nothing is written")

		binding := func(row map[string]any) store.SealBinding { return tokenBinding(row, models.AccountAccessToken) }
		for name, call := range map[string]func() error{
			"version 0": func() error { _, err := v2.Reseal(ctx, 0, store.ResealOptions{}); return err },
			"a negative batch size": func() error {
				_, err := v2.Reseal(ctx, 1, store.ResealOptions{BatchSize: -1})
				return err
			},
			"an unknown column": func() error {
				_, err := v2.ResealColumn(ctx, &models.Account{}, "no_such_column", 1, store.ResealOptions{}, binding)
				return err
			},
			"the primary key": func() error {
				_, err := v2.ResealColumn(ctx, &models.Account{}, models.AccountID, 1, store.ResealOptions{}, binding)
				return err
			},
		} {
			assert.True(t, errs.IsValidationError(call()), name)
		}

		_, err = store.New(db, store.WithSchema(resolver)).Reseal(ctx, 1, store.ResealOptions{})
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "no encryptor: %v", err)

		// A value under version 3, which v2's encryptor doesn't hold: every
		// value would fail alike, so the reseal ends with the error.
		v3 := storeAt(t, db, resolver, 3, 1, 2, 3)
		require.NoError(t, v3.CreateAccount(ctx, &models.Account{UserID: "u-reseal", ProviderID: "github", AccountID: "gh-v3", AccessToken: "access-v3"}))
		report, err := v2.Reseal(ctx, 3, store.ResealOptions{})
		assert.True(t, errs.IsCode(err, errs.CodeUnknownKeyVersion), "%v", err)
		assert.Empty(t, report.Failed, "it isn't listed as a value that doesn't open")
	})
}
