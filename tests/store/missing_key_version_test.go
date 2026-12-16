package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth/auth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/tests/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cryptoHolding returns crypto services over a source that holds versions,
// current being the current version.
func cryptoHolding(t *testing.T, current int, versions ...int) crypto.Services {
	t.Helper()
	secrets := map[int]string{}
	for _, v := range versions {
		secrets[v] = strings.Repeat(fmt.Sprintf("%02x", v+0x40), 32)
	}
	c, err := crypto.New(context.Background(), crypto.Config{
		Secrets: crypto.StaticSecretSource{Secrets: secrets, Current: current},
	}, nil)
	require.NoError(t, err)
	return c
}

// A token or a one-time code made under a version the process no longer
// holds can't be checked. Verifying or consuming the token answers
// token_not_found, as for a token whose hash doesn't match, and consuming
// the code answers that the code is wrong. Each refusal keeps the key
// manager's error as its cause, and its message names the version.
func TestTokensAndCodesUnderAMissingKeyVersion(t *testing.T) {
	ctx := context.Background()
	sqlDB, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "versions.db")+"?_foreign_keys=on")
	require.NoError(t, err)
	t.Cleanup(func() { sqlDB.Close() })
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	testutils.MigrateApp(t, sqlDB, prepared)
	st := store.New(sqliteAdapter.NewSQLiteAdapter(sqlDB, prepared.Resolver), store.WithSchema(prepared.Resolver))

	catalog := auth.NewDefaultTokenCatalog()
	require.NoError(t, catalog.Declare(core.TokenKindDef{Kind: kindReset, SingleUse: true, DefaultTTL: time.Hour, Backend: core.TokenBackendDB, Owner: "core"}))
	tokens := func(c crypto.Services) core.TokenManager {
		return auth.NewDefaultTokenManager(st, nil, catalog, c, &passDispatcher{}, core.TokenConfig{}, managersAuth)
	}
	const codeKind models.CodeKind = "contract.missing_version"

	before := cryptoHolding(t, 1, 1)
	_, live, err := tokens(before).Issue(ctx, kindReset, "u1", nil)
	require.NoError(t, err)
	_, used, err := tokens(before).Issue(ctx, kindReset, "u2", nil)
	require.NoError(t, err)
	_, err = tokens(before).Consume(ctx, kindReset, used)
	require.NoError(t, err)
	code, _, err := auth.NewCodeManager(st, before).Issue(ctx, codeKind, "u1", core.CodeOptions{TTL: time.Hour})
	require.NoError(t, err)

	after := cryptoHolding(t, 2, 2) // a restart without version 1
	for name, raw := range map[string]string{"live": live, "used": used} {
		_, err := tokens(after).Verify(ctx, kindReset, raw)
		assert.True(t, errs.IsCode(err, errs.CodeTokenNotFound), "the %s token: %v", name, err)
		assert.True(t, testutils.HoldsCode(err, errs.CodeUnknownKeyVersion), "the %s token's cause: %v", name, err)
		assert.ErrorContains(t, err, "key version 1")
	}
	_, err = tokens(after).Consume(ctx, kindReset, live)
	assert.True(t, errs.IsCode(err, errs.CodeTokenNotFound), "consuming the live token: %v", err)
	assert.True(t, testutils.HoldsCode(err, errs.CodeUnknownKeyVersion), "the consume's cause: %v", err)

	_, err = auth.NewCodeManager(st, after).Consume(ctx, codeKind, "u1", code)
	assert.True(t, errs.IsCodeRejection(err), "the code is wrong: %v", err)
	assert.True(t, testutils.HoldsCode(err, errs.CodeUnknownKeyVersion), "the code's cause: %v", err)
	assert.ErrorContains(t, err, "key version 1")
}
