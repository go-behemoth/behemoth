package store

import (
	"context"
	"fmt"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
)

// KeyVersionRows counts the rows of one table that hold a hash made under a
// version of the master secret and can still be used. CountKeyVersionRows
// returns one for each of the sessions, the tokens, and the one-time codes.
type KeyVersionRows struct {
	// Table is the canonical name of the rows' table.
	Table string
	// Count is the number of rows.
	Count int
	// NoExpiry counts the rows, among Count, that have no expiry. Such a
	// row stays usable until it is consumed, revoked, or dropped. Only a
	// token can have none.
	NoExpiry int
	// LastExpiresAt is the latest expiry among the rows that have one, in
	// UTC, or the zero time when none has.
	LastExpiresAt time.Time
}

// CountKeyVersionRows counts the sessions, tokens, and one-time codes whose
// hash was made under version and that can still be used, in that order,
// with a KeyVersionRows for each table even when it counts none. A row that can't
// be used any more stays out, since its manager refuses it whatever its
// version:
//
//   - a session that is revoked or expired. A pending one counts.
//   - a token that is consumed, revoked, or expired. One without an expiry
//     counts.
//   - a code that expired or has no attempt left.
//
// The expiries are compared with the store's clock (Now) in the database,
// as in CountActiveSessions. A session moves to the current version when it
// is used, and a token or code keeps its version until it expires. A token
// kind kept in the key-value storage has no rows here, and isn't counted. A
// version under 1 is a validation error.
func (s *Store) CountKeyVersionRows(ctx context.Context, version int) ([]KeyVersionRows, error) {
	if err := checkSecretVersion("Store.CountKeyVersionRows", version); err != nil {
		return nil, err
	}
	now := s.now()
	sessions, err := s.countUsable(ctx, &models.Session{}, models.SessionTable, models.SessionExpiresAt, usableSessions(version, now))
	if err != nil {
		return nil, err
	}
	tokens, err := s.countUsable(ctx, &models.Token{}, models.TokenTable, models.TokenExpiresAt, usableTokens(version, now, true))
	if err != nil {
		return nil, err
	}
	noExpiry, err := s.db.Count(ctx, &models.Token{}, usableTokens(version, now, false))
	if err != nil {
		return nil, err
	}
	tokens.NoExpiry = int(noExpiry)
	tokens.Count += tokens.NoExpiry
	codes, err := s.countUsable(ctx, &models.VerificationCode{}, models.VerificationCodeTable, models.VerificationCodeExpiresAt, usableCodes(version, now))
	if err != nil {
		return nil, err
	}
	return []KeyVersionRows{sessions, tokens, codes}, nil
}

// ListSessionIDsWithKeyVersion lists the IDs of the sessions that
// CountKeyVersionRows counts under version, at most limit of them, in the
// order of their IDs. It starts after the ID given in after, or with the
// first ID when after is empty. The caller pages with the last ID of a page,
// until a page comes back empty. The store deletes no session: they end through the session
// manager, so that its cache drops them too. A version or a limit under 1 is
// a validation error.
func (s *Store) ListSessionIDsWithKeyVersion(ctx context.Context, version int, after string, limit int) ([]string, error) {
	const op = "Store.ListSessionIDsWithKeyVersion"
	if err := checkSecretVersion(op, version); err != nil {
		return nil, err
	}
	if limit < 1 {
		return nil, errs.NewValidationError(op, "limit", fmt.Errorf("limit %d is under 1", limit))
	}
	where := usableSessions(version, s.now())
	if after != "" {
		where.Conditions = append(where.Conditions, clause.Condition{Field: models.SessionID, Operator: clause.OpGreaterThan, Value: after})
	}
	found, err := s.findSessions(ctx, where, &behemoth.QueryOptions{Limit: limit,
		OrderBy: behemoth.Order{Field: models.SessionID, Direction: behemoth.Asc}})
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(found))
	for i, sess := range found {
		ids[i] = sess.ID
	}
	return ids, nil
}

// DeleteTokensWithKeyVersion deletes the tokens that CountKeyVersionRows
// counts under version. A token that is consumed, revoked, or expired stays
// for PurgeExpiredTokens, since a flow can still read a consumed one: an
// address change revert checks, before each write, that its link wasn't
// revoked. Like the purge, the delete fires no data hooks. A version under 1
// is a validation error.
func (s *Store) DeleteTokensWithKeyVersion(ctx context.Context, version int) error {
	if err := checkSecretVersion("Store.DeleteTokensWithKeyVersion", version); err != nil {
		return err
	}
	now := s.now()
	if err := s.db.DeleteMany(ctx, &models.Token{}, usableTokens(version, now, true)); err != nil {
		return err
	}
	return s.db.DeleteMany(ctx, &models.Token{}, usableTokens(version, now, false))
}

// DeleteVerificationCodesWithKeyVersion deletes the one-time codes that
// CountKeyVersionRows counts under version. A code that expired or has no
// attempt left stays for PurgeExpiredVerificationCodes. A version under 1 is
// a validation error.
func (s *Store) DeleteVerificationCodesWithKeyVersion(ctx context.Context, version int) error {
	if err := checkSecretVersion("Store.DeleteVerificationCodesWithKeyVersion", version); err != nil {
		return err
	}
	return s.db.DeleteMany(ctx, &models.VerificationCode{}, usableCodes(version, s.now()))
}

// countUsable counts the rows of model that match where, and finds the
// latest of their expiries by the column expires.
func (s *Store) countUsable(ctx context.Context, model behemoth.Model, table, expires string, where clause.Expression) (KeyVersionRows, error) {
	rows := KeyVersionRows{Table: table}
	n, err := s.db.Count(ctx, model, where)
	if err != nil || n == 0 {
		return rows, err
	}
	rows.Count = int(n)
	last, err := s.db.FindMany(ctx, model, where, &behemoth.QueryOptions{Limit: 1,
		OrderBy: behemoth.Order{Field: expires, Direction: behemoth.Desc}})
	if err != nil || len(last) == 0 {
		return rows, err // none found: the rows went after the count
	}
	rows.LastExpiresAt = expiryOf(last[0]).UTC()
	return rows, nil
}

// expiryOf returns the expiry of a session, token, or code.
func expiryOf(m behemoth.Model) time.Time {
	switch row := m.(type) {
	case *models.Session:
		return row.ExpiresAt
	case *models.Token:
		return row.ExpiresAt
	case *models.VerificationCode:
		return row.ExpiresAt
	}
	return time.Time{}
}

// usableSessions selects the sessions under version that the session
// manager still accepts at now: not revoked, and not expired. A pending
// session is one of them.
func usableSessions(version int, now time.Time) clause.Expression {
	return clause.Expression{Logic: clause.OpAnd, Conditions: []clause.Condition{
		{Field: models.SessionKeyVersion, Operator: clause.OpEqual, Value: version},
		{Field: models.SessionStateColumn, Operator: clause.OpNotEqual, Value: string(models.SessionRevoked)},
		{Field: models.SessionExpiresAt, Operator: clause.OpGreaterEq, Value: now},
	}}
}

// usableTokens selects the tokens under version that are neither consumed
// nor revoked: with expiring, those that haven't expired at now, and
// without it, those that have no expiry. The token manager accepts both.
// Two expressions rather than one OR, since CountKeyVersionRows counts the
// tokens without an expiry apart.
func usableTokens(version int, now time.Time, expiring bool) clause.Expression {
	expiry := clause.Condition{Field: models.TokenExpiresAt, Operator: clause.OpIsNull}
	if expiring {
		expiry = clause.Condition{Field: models.TokenExpiresAt, Operator: clause.OpGreaterEq, Value: now}
	}
	return clause.Expression{Logic: clause.OpAnd, Conditions: []clause.Condition{
		{Field: models.TokenKeyVersion, Operator: clause.OpEqual, Value: version},
		{Field: models.TokenConsumedAt, Operator: clause.OpIsNull},
		{Field: models.TokenRevokedAt, Operator: clause.OpIsNull},
		expiry,
	}}
}

// usableCodes selects the codes under version that the code manager still
// accepts at now: not expired, with an attempt left.
func usableCodes(version int, now time.Time) clause.Expression {
	return clause.Expression{Logic: clause.OpAnd, Conditions: []clause.Condition{
		{Field: models.VerificationCodeKeyVersion, Operator: clause.OpEqual, Value: version},
		{Field: models.VerificationCodeExpiresAt, Operator: clause.OpGreaterThan, Value: now},
		{Field: models.VerificationCodeAttemptsLeft, Operator: clause.OpGreaterThan, Value: 0},
	}}
}
