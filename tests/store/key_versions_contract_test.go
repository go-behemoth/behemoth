package store_test

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// keyVersionRowsContract checks the counts and drops by key version that
// retiring a version of the master secret relies on. Each table gets rows
// under version 7 that can still be used, rows under it that can't, and
// usable rows under versions 6 and 8, which nothing done to version 7 may
// count or drop. No other part writes a row under versions 6 to 9.
func keyVersionRowsContract(t *testing.T, st *store.Store) {
	ctx := context.Background()
	now := st.Now().Truncate(time.Second)
	at := func(d time.Duration) time.Time { return now.Add(d) }

	for i, err := range []error{
		func() error { _, err := st.CountKeyVersionRows(ctx, 0); return err }(),
		func() error { _, err := st.ListSessionIDsWithKeyVersion(ctx, -1, "", 1); return err }(),
		func() error { _, err := st.ListSessionIDsWithKeyVersion(ctx, 7, "", 0); return err }(),
		st.DeleteTokensWithKeyVersion(ctx, 0),
		st.DeleteVerificationCodesWithKeyVersion(ctx, 0),
	} {
		assert.True(t, errs.IsValidationError(err), "%d: %v", i, err)
	}

	none, err := st.CountKeyVersionRows(ctx, 9)
	require.NoError(t, err)
	assert.Equal(t, []store.KeyVersionRows{{Table: models.SessionTable}, {Table: models.TokenTable}, {Table: models.VerificationCodeTable}}, none,
		"a row for each table, even when it counts none")

	session := func(name string, version int, state models.SessionState, expires time.Time) string {
		t.Helper()
		sess := &models.Session{UserID: "u-kv", LookupHash: "kv-" + name, TokenHash: "h", KeyVersion: version,
			State: state, ExpiresAt: expires, LastActiveAt: now, FreshAt: now}
		if state == models.SessionRevoked {
			sess.RevokedAt = &now
		}
		require.NoError(t, st.CreateSession(ctx, sess))
		return sess.ID
	}
	live := []string{
		session("active", 7, models.SessionActive, at(time.Hour)),
		session("pending", 7, models.SessionPending, at(2*time.Hour)),
	}
	session("revoked", 7, models.SessionRevoked, at(3*time.Hour))
	session("expired", 7, models.SessionActive, at(-time.Hour))
	session("lower", 6, models.SessionActive, at(5*time.Hour))
	session("higher", 8, models.SessionActive, at(5*time.Hour))

	const tokenKind models.TokenKind = "contract.key_version"
	type tokenState int
	const (
		usable tokenState = iota
		consumed
		revoked
	)
	var dead []string
	token := func(name string, version int, expires time.Time, state tokenState) {
		t.Helper()
		tok := &models.Token{Kind: tokenKind, Subject: "u-kv", LookupHash: "kv-" + name, TokenHash: "h", KeyVersion: version, ExpiresAt: expires}
		switch state {
		case consumed:
			tok.ConsumedAt = &now
		case revoked:
			tok.RevokedAt = &now
		}
		require.NoError(t, st.CreateToken(ctx, tok))
		if version == 7 && (state != usable || !expires.IsZero() && expires.Before(now)) {
			dead = append(dead, tok.ID)
		}
	}
	var never time.Time
	token("soon", 7, at(time.Hour), usable)
	token("later", 7, at(4*time.Hour), usable)
	token("forever", 7, never, usable)
	token("expired", 7, at(-time.Hour), usable)
	token("consumed", 7, at(6*time.Hour), consumed)
	token("revoked", 7, at(7*time.Hour), revoked)
	token("consumed-forever", 7, never, consumed)
	token("revoked-forever", 7, never, revoked)
	token("lower", 6, at(8*time.Hour), usable)
	token("lower-forever", 6, never, usable)
	token("higher", 8, at(8*time.Hour), usable)
	token("higher-forever", 8, never, usable)
	require.Len(t, dead, 5)

	const codeKind models.CodeKind = "contract.key_version"
	code := func(subject string, version, attempts int, expires time.Time) {
		t.Helper()
		require.NoError(t, st.ReplaceVerificationCode(ctx, &models.VerificationCode{Kind: codeKind, Subject: subject,
			CodeHash: "h", KeyVersion: version, AttemptsLeft: attempts, ExpiresAt: expires}))
	}
	code("soon", 7, 3, at(10*time.Minute))
	code("later", 7, 1, at(20*time.Minute))
	code("spent", 7, 0, at(30*time.Minute))
	code("expired", 7, 3, at(-10*time.Minute))
	code("lower", 6, 3, at(40*time.Minute))
	code("higher", 8, 3, at(40*time.Minute))

	counted := func(version int) []store.KeyVersionRows {
		t.Helper()
		rows, err := st.CountKeyVersionRows(ctx, version)
		require.NoError(t, err)
		require.Len(t, rows, 3)
		return rows
	}
	expect := func(got store.KeyVersionRows, table string, count, noExpiry int, last time.Time) {
		t.Helper()
		assert.Equal(t, table, got.Table)
		assert.Equal(t, count, got.Count, table)
		assert.Equal(t, noExpiry, got.NoExpiry, table)
		assert.True(t, got.LastExpiresAt.Equal(last), "%s: last expiry %v, want %v", table, got.LastExpiresAt, last)
		assert.Equal(t, time.UTC, got.LastExpiresAt.Location(), table)
	}
	rows := counted(7)
	expect(rows[0], models.SessionTable, 2, 0, at(2*time.Hour))
	expect(rows[1], models.TokenTable, 3, 1, at(4*time.Hour))
	expect(rows[2], models.VerificationCodeTable, 2, 0, at(20*time.Minute))

	// The session IDs come in pages, in the order of the IDs. The loop stops
	// after one page too many, should the cursor not move.
	sort.Strings(live)
	var paged []string
	for after := ""; len(paged) <= len(live); {
		page, err := st.ListSessionIDsWithKeyVersion(ctx, 7, after, 1)
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}
		require.Len(t, page, 1)
		paged = append(paged, page...)
		after = page[0]
	}
	assert.Equal(t, live, paged)
	all, err := st.ListSessionIDsWithKeyVersion(ctx, 7, "", 10)
	require.NoError(t, err)
	assert.Equal(t, live, all)

	// The drops remove the usable tokens and codes, and keep the others for
	// the purge. Twice is the same as once.
	for range 2 {
		require.NoError(t, st.DeleteTokensWithKeyVersion(ctx, 7))
		require.NoError(t, st.DeleteVerificationCodesWithKeyVersion(ctx, 7))
	}
	rows = counted(7)
	expect(rows[0], models.SessionTable, 2, 0, at(2*time.Hour))
	expect(rows[1], models.TokenTable, 0, 0, time.Time{})
	expect(rows[2], models.VerificationCodeTable, 0, 0, time.Time{})
	for _, id := range dead {
		_, err := st.FindTokenByID(ctx, id)
		assert.NoError(t, err, "a token that can't be used stays")
	}
	for _, subject := range []string{"spent", "expired"} {
		_, err := st.FindVerificationCode(ctx, codeKind, subject)
		assert.NoError(t, err, "the %s code stays", subject)
	}
	for _, version := range []int{6, 8} {
		rows := counted(version)
		expect(rows[0], models.SessionTable, 1, 0, at(5*time.Hour))
		expect(rows[1], models.TokenTable, 2, 1, at(8*time.Hour))
		expect(rows[2], models.VerificationCodeTable, 1, 0, at(40*time.Minute))
	}
}
