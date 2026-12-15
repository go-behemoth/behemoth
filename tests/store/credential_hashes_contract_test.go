package store_test

import (
	"context"
	"testing"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// CountCredentialAccountsWithHash and DeleteCredentialAccountsWithHash
// select the credential accounts by a piece of their password hash, taken
// literally: ",kv=1$" matches a hash under key version 1, and neither one
// under version 10 nor another provider's account. An empty piece is
// refused. The accounts table is emptied first, so that the counts are
// this part's own.
func credentialHashesContract(t *testing.T, st *store.Store, db behemoth.Database) {
	ctx := context.Background()
	require.NoError(t, db.DeleteAll(ctx, &models.Account{}))
	hash := func(version string) string { return "$argon2id$v=19$m=8,t=1,p=1,kv=" + version + "$c2FsdA$a2V5" }
	for i, a := range []*models.Account{
		{UserID: "u-1", ProviderID: models.ProviderCredential, AccountID: "u-1", PasswordHash: hash("1")},
		{UserID: "u-10", ProviderID: models.ProviderCredential, AccountID: "u-10", PasswordHash: hash("10")},
		{UserID: "u-2", ProviderID: models.ProviderCredential, AccountID: "u-2", PasswordHash: hash("2")},
		{UserID: "u-gh", ProviderID: "github", AccountID: "gh-1", PasswordHash: hash("1")},
	} {
		require.NoError(t, st.CreateAccount(ctx, a), i)
	}

	n, err := st.CountCredentialAccountsWithHash(ctx, ",kv=1$")
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	require.NoError(t, st.DeleteCredentialAccountsWithHash(ctx, ",kv=1$"))
	_, err = st.FindAccount(ctx, models.ProviderCredential, "u-1")
	assert.True(t, errs.IsNotFound(err), "%v", err)
	for _, kept := range [][2]string{{models.ProviderCredential, "u-10"}, {models.ProviderCredential, "u-2"}, {"github", "gh-1"}} {
		_, err := st.FindAccount(ctx, kept[0], kept[1])
		assert.NoError(t, err, kept)
	}
	n, err = st.CountCredentialAccountsWithHash(ctx, ",kv=1$")
	require.NoError(t, err)
	assert.Zero(t, n)

	_, err = st.CountCredentialAccountsWithHash(ctx, "")
	assert.True(t, errs.IsValidationError(err), "%v", err)
	assert.True(t, errs.IsValidationError(st.DeleteCredentialAccountsWithHash(ctx, "")))
	n, err = st.CountCredentialAccountsWithHash(ctx, "$argon2id$")
	require.NoError(t, err)
	assert.Equal(t, 2, n, "an empty piece deleted nothing")
}
