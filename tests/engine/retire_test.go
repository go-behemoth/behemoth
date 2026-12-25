package engine_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/identity"
	"github.com/go-behemoth/behemoth/models"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/go-behemoth/behemoth/tests/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// aboutRetiring returns the lines at level that are about a retirement.
func aboutRetiring(rec *telemetrytest.Recorder, level slog.Level) []telemetrytest.LogEntry {
	var out []telemetrytest.LogEntry
	for _, line := range rec.Logger.At(level) {
		if strings.Contains(line.Message, "retire") {
			out = append(out, line)
		}
	}
	return out
}

// retiredAt returns the time version was marked retired in secret_versions,
// nil when it isn't, and whether it has a row.
func retiredAt(t *testing.T, inst *engine.Instance, version int) (*time.Time, bool) {
	t.Helper()
	rows, err := inst.Auth.Store.ListSecretVersions(t.Context())
	require.NoError(t, err)
	for _, row := range rows {
		if row.Version == version {
			return row.RetiredAt, true
		}
	}
	return nil, false
}

// underVersion writes, under version, a session that can still be used, a
// token, and a one-time code of a user it creates, and returns the session's
// ID and the token's.
func underVersion(t *testing.T, st *store.Store, version int, email string) (string, string) {
	t.Helper()
	ctx := t.Context()
	now := st.Now()
	user := &models.User{Email: email}
	require.NoError(t, st.CreateUser(ctx, user))
	sess := &models.Session{UserID: user.ID, LookupHash: "l-" + email, TokenHash: "h", KeyVersion: version,
		State: models.SessionActive, ExpiresAt: now.Add(time.Hour), LastActiveAt: now, FreshAt: now}
	require.NoError(t, st.CreateSession(ctx, sess))
	tok := &models.Token{Kind: "test.retire", Subject: user.ID, LookupHash: "l-" + email, TokenHash: "h", KeyVersion: version, ExpiresAt: now.Add(time.Hour)}
	require.NoError(t, st.CreateToken(ctx, tok))
	require.NoError(t, st.ReplaceVerificationCode(ctx, &models.VerificationCode{Kind: "test.retire", Subject: user.ID,
		CodeHash: "h", KeyVersion: version, AttemptsLeft: 3, ExpiresAt: now.Add(time.Hour)}))
	return sess.ID, tok.ID
}

// RetireVersion refuses a version under 1, the current version, a version
// with sealed values left, and, without Drop, one with rows or hashes left.
// Each refusal is a validation error with a readable message, changes
// nothing, and logs and records nothing.
func TestRetireVersionRefuses(t *testing.T) {
	var calls []string
	a := &resealer{name: "a", calls: &calls, report: store.ResealReport{Left: 3}}
	h := &hasher{name: "h", calls: &calls, counts: []store.VersionCount{{Table: "h_codes", Column: "code_hash", Count: 5}}}
	inst, rec, _ := bootResealing(t, a, h)
	underVersion(t, inst.Auth.Store, 3, "ada@example.com")

	for _, tc := range []struct {
		version int
		want    []string
	}{
		{0, []string{"under 1"}},
		{2, []string{"current version"}},
		{1, []string{`plugin "a": 3`, "Instance.Reseal"}},
	} {
		calls = nil
		_, err := inst.RetireVersion(t.Context(), tc.version, engine.RetireOptions{Drop: true})
		assert.True(t, errs.IsValidationError(err), "version %d: %v", tc.version, err)
		assert.True(t, strings.HasPrefix(err.Error(), "Instance.RetireVersion: "), "%v", err)
		assert.NotContains(t, err.Error(), "Instance.VersionUsage", "refused before the count")
		for _, want := range tc.want {
			assert.ErrorContains(t, err, want)
		}
		assert.NotContains(t, calls, "h:drop:1")
	}

	a.report = store.ResealReport{}
	calls = nil
	usage, err := inst.RetireVersion(t.Context(), 3, engine.RetireOptions{})
	assert.True(t, errs.IsValidationError(err), "%v", err)
	for _, want := range []string{"1 row of sessions", "1 row of tokens", "1 row of verification_codes", "5 hashes in h_codes.code_hash", "RetireOptions.Drop"} {
		assert.ErrorContains(t, err, want)
	}
	assert.Equal(t, 3, usage.Version, "the counts come back with the refusal")
	assert.Equal(t, []string{"a:3:true", "h:count:3"}, calls, "counted, and nothing dropped")
	mark, recorded := retiredAt(t, inst, 3)
	assert.True(t, recorded)
	assert.Nil(t, mark)

	assert.Empty(t, rec.Audit.OfType(telemetry.AuditSecretRetired))
	assert.Empty(t, aboutRetiring(rec, slog.LevelInfo))
	assert.Empty(t, aboutRetiring(rec, slog.LevelError))
}

// A version with nothing left retires without Drop: it is marked, one Info
// line and one audit event record the counts, with the caller in the
// context as the event's actor. Retiring it again keeps the first mark. A
// version the key manager doesn't hold and that has no row gets one,
// marked, without a fingerprint.
func TestRetireVersionMarksAVersionWithNothingLeft(t *testing.T) {
	var calls []string
	inst, rec, _ := bootResealing(t, &resealer{name: "a", calls: &calls})

	ctx := identity.WithCaller(t.Context(), identity.System("ops-cli"))
	usage, err := inst.RetireVersion(ctx, 1, engine.RetireOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, usage.Version)
	first, _ := retiredAt(t, inst, 1)
	require.NotNil(t, first)

	info := aboutRetiring(rec, slog.LevelInfo)
	require.Len(t, info, 1)
	for key, want := range map[string]any{"version": 1, "current": 2, "drop": false, "marked": true, "sessions": 0, "hashes": 0} {
		assert.EqualValues(t, want, info[0].Fields[key], key)
	}
	events := rec.Audit.OfType(telemetry.AuditSecretRetired)
	require.Len(t, events, 1)
	assert.Equal(t, telemetry.OutcomeSuccess, events[0].Outcome)
	assert.Equal(t, telemetry.ActorSystem, events[0].ActorType)
	assert.Equal(t, "ops-cli", events[0].ActorID)
	for key, want := range map[string]any{"version": 1, "current_version": 2, "drop": false, "marked": true, "tokens": 0, "codes": 0} {
		assert.EqualValues(t, want, events[0].Metadata[key], key)
	}

	_, err = inst.RetireVersion(ctx, 1, engine.RetireOptions{})
	require.NoError(t, err)
	again, _ := retiredAt(t, inst, 1)
	assert.True(t, first.Equal(*again), "the first mark stays")

	_, err = inst.RetireVersion(ctx, 4, engine.RetireOptions{})
	require.NoError(t, err, "a version the key manager doesn't hold")
	mark, recorded := retiredAt(t, inst, 4)
	assert.True(t, recorded)
	assert.NotNil(t, mark)
	rows, err := inst.Auth.Store.ListSecretVersions(t.Context())
	require.NoError(t, err)
	last := rows[len(rows)-1]
	assert.Equal(t, 4, last.Version)
	assert.Empty(t, last.Fingerprint, "the instance doesn't know the version's secret")
}

// With Drop, RetireVersion ends the sessions under the version through the
// session manager, deletes its tokens and codes, runs each plugin's
// DropHashed in boot order, and marks it. What is under another version
// stays. The event counts what was dropped.
func TestRetireVersionDropsWhatIsLeft(t *testing.T) {
	var calls []string
	h := &hasher{name: "h", calls: &calls, counts: []store.VersionCount{{Table: "h_codes", Column: "code_hash", Count: 2}}}
	g := &hasher{name: "g", after: "h", calls: &calls}
	inst, rec, _ := bootResealing(t, g, h)
	st := inst.Auth.Store
	oldSession, oldToken := underVersion(t, st, 1, "ada@example.com")
	newSession, newToken := underVersion(t, st, 3, "bob@example.com")
	require.NoError(t, st.CreateToken(t.Context(), &models.Token{Kind: "test.retire", Subject: "s", LookupHash: "l-second", TokenHash: "h",
		KeyVersion: 1, ExpiresAt: st.Now().Add(time.Hour)}))

	_, err := inst.RetireVersion(t.Context(), 1, engine.RetireOptions{Drop: true})
	require.NoError(t, err)
	assert.Equal(t, []string{"h:count:1", "g:count:1", "h:drop:1", "g:drop:1"}, calls, "h before g, which depends on it")

	ended, err := st.FindSessionByID(t.Context(), oldSession)
	require.NoError(t, err)
	assert.Equal(t, models.SessionRevoked, ended.State)
	assert.Equal(t, engine.RevokeReasonKeyVersionRetired, ended.RevokedReason, "ended by the session manager")
	_, err = st.FindTokenByID(t.Context(), oldToken)
	assert.True(t, errs.IsNotFound(err), "%v", err)
	rows, err := st.CountKeyVersionRows(t.Context(), 1)
	require.NoError(t, err)
	for _, r := range rows {
		assert.Zero(t, r.Count, r.Table)
	}

	kept, err := st.FindSessionByID(t.Context(), newSession)
	require.NoError(t, err)
	assert.Equal(t, models.SessionActive, kept.State)
	_, err = st.FindTokenByID(t.Context(), newToken)
	assert.NoError(t, err)
	rows, err = st.CountKeyVersionRows(t.Context(), 3)
	require.NoError(t, err)
	assert.Equal(t, 1, rows[2].Count, "version 3's code stays")

	mark, _ := retiredAt(t, inst, 1)
	assert.NotNil(t, mark)
	events := rec.Audit.OfType(telemetry.AuditSecretRetired)
	require.Len(t, events, 1)
	for key, want := range map[string]any{"drop": true, "sessions": 1, "tokens": 2, "codes": 1, "hashes": 2} {
		assert.EqualValues(t, want, events[0].Metadata[key], key)
	}
}

// An error while dropping stops the retirement: the plugins after it don't
// run, and the version isn't marked. The error names the plugin and wraps
// its error, and an Error line and an audit event with the outcome failure
// record where it stopped. Once the cause is gone, running it again
// finishes.
func TestRetireVersionStopsAtADropError(t *testing.T) {
	var calls []string
	diskFull := errors.New("disk full")
	h := &hasher{name: "h", calls: &calls, counts: []store.VersionCount{{Table: "h_codes", Column: "code_hash", Count: 2}}, dropErr: diskFull}
	g := &hasher{name: "g", after: "h", calls: &calls}
	inst, rec, _ := bootResealing(t, h, g)

	_, err := inst.RetireVersion(t.Context(), 1, engine.RetireOptions{Drop: true})
	assert.ErrorIs(t, err, diskFull)
	assert.ErrorContains(t, err, `plugin "h"`)
	assert.NotContains(t, calls, "g:drop:1")
	mark, _ := retiredAt(t, inst, 1)
	assert.Nil(t, mark)

	lines := aboutRetiring(rec, slog.LevelError)
	require.Len(t, lines, 1)
	assert.Equal(t, `plugin "h"`, lines[0].Fields["stoppedAt"])
	assert.Equal(t, false, lines[0].Fields["marked"])
	events := rec.Audit.OfType(telemetry.AuditSecretRetired)
	require.Len(t, events, 1)
	assert.Equal(t, telemetry.OutcomeFailure, events[0].Outcome)
	assert.Equal(t, `plugin "h"`, events[0].Metadata["stopped_at"])
	assert.Equal(t, "disk full", events[0].Metadata["cause"])
	assert.Equal(t, false, events[0].Metadata["marked"])

	h.dropErr = nil
	_, err = inst.RetireVersion(t.Context(), 1, engine.RetireOptions{Drop: true})
	require.NoError(t, err)
	mark, _ = retiredAt(t, inst, 1)
	assert.NotNil(t, mark)
}

// A failed count stops RetireVersion before anything is dropped, and, like
// a refusal, records nothing.
func TestRetireVersionStopsAtACountError(t *testing.T) {
	var calls []string
	busy := errors.New("database busy")
	inst, rec, _ := bootResealing(t, &hasher{name: "h", calls: &calls, err: busy})

	_, err := inst.RetireVersion(t.Context(), 1, engine.RetireOptions{Drop: true})
	assert.ErrorIs(t, err, busy)
	assert.ErrorContains(t, err, `plugin "h"`)
	assert.Equal(t, []string{"h:count:1"}, calls, "nothing dropped")
	mark, _ := retiredAt(t, inst, 1)
	assert.Nil(t, mark)
	assert.Empty(t, rec.Audit.OfType(telemetry.AuditSecretRetired))
}

// The sessions are read a page of 500 IDs at a time, until none is left.
func TestRetireVersionEndsMoreThanAPageOfSessions(t *testing.T) {
	inst, _, db := bootResealing(t)
	st := inst.Auth.Store
	underVersion(t, st, 1, "ada@example.com")
	_, err := db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 600)
		INSERT INTO sessions (id, user_id, lookup_hash, token_hash, key_version, state, expires_at, last_active_at, fresh_at, created_at, updated_at)
		SELECT printf('s-%04d', i), s.user_id, 'l-' || i, s.token_hash, 1, s.state, s.expires_at, s.last_active_at, s.fresh_at, s.created_at, s.updated_at
		FROM n, (SELECT * FROM sessions LIMIT 1) AS s`)
	require.NoError(t, err)
	rows, err := st.CountKeyVersionRows(t.Context(), 1)
	require.NoError(t, err)
	require.Equal(t, 601, rows[0].Count)

	_, err = inst.RetireVersion(t.Context(), 1, engine.RetireOptions{Drop: true})
	require.NoError(t, err)
	rows, err = st.CountKeyVersionRows(t.Context(), 1)
	require.NoError(t, err)
	assert.Zero(t, rows[0].Count, "every page")
}

// When the session manager can't end a session, RetireVersion stops there,
// before the tokens and the plugins, and names the session manager.
func TestRetireVersionStopsWhenASessionDoesntEnd(t *testing.T) {
	var calls []string
	inst, _, db := bootResealing(t, &hasher{name: "h", calls: &calls})
	_, token := underVersion(t, inst.Auth.Store, 1, "ada@example.com")
	_, err := db.Exec("CREATE TRIGGER sessions_stay BEFORE UPDATE ON sessions BEGIN SELECT RAISE(FAIL, 'sessions stay'); END")
	require.NoError(t, err)

	_, err = inst.RetireVersion(t.Context(), 1, engine.RetireOptions{Drop: true})
	require.Error(t, err)
	assert.ErrorContains(t, err, "the session manager stopped")
	_, err = inst.Auth.Store.FindTokenByID(t.Context(), token)
	assert.NoError(t, err, "the tokens stay")
	assert.NotContains(t, calls, "h:drop:1")
}

// The store's drops run before the plugins': when one fails, no plugin's
// DropHashed runs, and the error names the store.
func TestRetireVersionStopsAtTheStoresDropError(t *testing.T) {
	var calls []string
	h := &hasher{name: "h", calls: &calls}
	inst, _, db := bootResealing(t, h)
	underVersion(t, inst.Auth.Store, 1, "ada@example.com")
	_, err := db.Exec("CREATE TRIGGER no_token_delete BEFORE DELETE ON tokens BEGIN SELECT RAISE(FAIL, 'tokens are kept'); END")
	require.NoError(t, err)

	_, err = inst.RetireVersion(t.Context(), 1, engine.RetireOptions{Drop: true})
	require.Error(t, err)
	assert.ErrorContains(t, err, "the store stopped")
	assert.NotContains(t, calls, "h:drop:1")
}

// With PrepareConfig.SkipSecretVersions, RetireVersion counts, refuses, and
// drops as it does with the table, and records its event without a mark.
func TestRetireVersionWithoutTheTableMarksNothing(t *testing.T) {
	var calls []string
	h := &hasher{name: "h", calls: &calls, counts: []store.VersionCount{{Table: "h_codes", Column: "code_hash", Count: 1}}}
	prepared, err := engine.Prepare([]core.Plugin{h}, engine.PrepareConfig{SkipSecretVersions: true})
	require.NoError(t, err)
	db := versionsDB(t, prepared)
	tel, rec := telemetrytest.New()
	inst, err := testutils.Boot(t, t.Context(), prepared, sqliteAdapter.NewSQLiteAdapter(db, prepared.Resolver), engine.BootConfig{
		Crypto:    crypto.Config{Secrets: crypto.StaticSecretSource{Secrets: secrets(1, 2), Current: 2}},
		Telemetry: tel,
	})
	require.NoError(t, err)

	_, err = inst.RetireVersion(t.Context(), 1, engine.RetireOptions{})
	assert.True(t, errs.IsValidationError(err), "%v", err)
	_, err = inst.RetireVersion(t.Context(), 1, engine.RetireOptions{Drop: true})
	require.NoError(t, err)
	assert.Contains(t, calls, "h:drop:1")
	events := rec.Audit.OfType(telemetry.AuditSecretRetired)
	require.Len(t, events, 1)
	assert.Equal(t, telemetry.OutcomeSuccess, events[0].Outcome)
	assert.Equal(t, false, events[0].Metadata["marked"])
}

// A run whose context ended during the drops is recorded all the same, with
// the outcome failure: the event is written with a context of its own.
func TestRetireVersionRecordsARunItsContextCut(t *testing.T) {
	tel, rec := telemetrytest.New()
	tel.Audit = liveContextAudit{rec.Audit}
	var calls []string
	ctx, cancel := context.WithCancel(t.Context())
	h := &hasher{name: "h", calls: &calls, onDrop: cancel, dropErr: context.Canceled}
	inst, _ := bootResealingWith(t, tel, h)

	_, err := inst.RetireVersion(ctx, 1, engine.RetireOptions{Drop: true})
	assert.ErrorIs(t, err, context.Canceled)
	events := rec.Audit.OfType(telemetry.AuditSecretRetired)
	require.Len(t, events, 1)
	assert.Equal(t, telemetry.OutcomeFailure, events[0].Outcome)
}
