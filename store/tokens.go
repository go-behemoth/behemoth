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

// CreateToken inserts tok, assigning its ID and creation time. Hashes, kind,
// subject and expiry are the token manager's to set.
func (s *Store) CreateToken(ctx context.Context, tok *models.Token) error {
	tok.ID = s.newID()
	tok.CreatedAt = s.now()
	return s.create(ctx, tok, nil)
}

func (s *Store) FindTokenByID(ctx context.Context, id string) (*models.Token, error) {
	return s.findToken(ctx, eq(models.TokenID, id))
}

func (s *Store) FindTokenByLookupHash(ctx context.Context, kind models.TokenKind, lookupHash string) (*models.Token, error) {
	return s.findToken(ctx, clause.Expression{Conditions: []clause.Condition{
		{Field: models.TokenLookupHash, Operator: clause.OpEqual, Value: lookupHash},
		{Field: models.TokenKindColumn, Operator: clause.OpEqual, Value: string(kind)},
	}, Logic: clause.OpAnd})
}

// ConsumeToken marks the token with id consumed — at most once, however many
// calls race for it — and returns the time it recorded. A call that loses the
// race gets a token error with errs.CodeTokenAlreadyConsumed; an unknown id
// gets NotFound.
//
// The update is guarded (consumed_at must still be NULL), and UpdateOne
// checks its expression against the row as written and returns NotFound when
// nothing matched (the behemoth.Database convention). So exactly one of
// several concurrent calls wins, at any isolation level, with or without an
// enclosing transaction.
func (s *Store) ConsumeToken(ctx context.Context, id string) (time.Time, error) {
	const op = "Store.ConsumeToken"
	at := s.now()
	err := s.db.UpdateOne(ctx, &models.Token{}, clause.Expression{Conditions: []clause.Condition{
		{Field: models.TokenID, Operator: clause.OpEqual, Value: id},
		{Field: models.TokenConsumedAt, Operator: clause.OpIsNull},
	}, Logic: clause.OpAnd}, behemoth.M{models.TokenConsumedAt: at})
	if errs.IsNotFound(err) {
		if _, findErr := s.FindTokenByID(ctx, id); findErr != nil {
			return time.Time{}, findErr // no such token
		}
		return time.Time{}, errs.NewTokenError(op, errs.CodeTokenAlreadyConsumed, nil)
	}
	if err != nil {
		return time.Time{}, err
	}
	return at, nil
}

// RevokeToken marks the token with id revoked. Revoking a revoked token is a
// no-op — the first revocation time is kept; an unknown id gets NotFound.
func (s *Store) RevokeToken(ctx context.Context, id string) error {
	err := s.db.UpdateOne(ctx, &models.Token{}, clause.Expression{Conditions: []clause.Condition{
		{Field: models.TokenID, Operator: clause.OpEqual, Value: id},
		{Field: models.TokenRevokedAt, Operator: clause.OpIsNull},
	}, Logic: clause.OpAnd}, behemoth.M{models.TokenRevokedAt: s.now()})
	if errs.IsNotFound(err) {
		_, findErr := s.FindTokenByID(ctx, id)
		return findErr // nil: it exists, so it was already revoked
	}
	return err
}

// RevokeTokensForSubject revokes every unrevoked token of kind issued to
// subject.
func (s *Store) RevokeTokensForSubject(ctx context.Context, kind models.TokenKind, subject string) error {
	return s.db.UpdateMany(ctx, &models.Token{}, clause.Expression{Conditions: []clause.Condition{
		{Field: models.TokenKindColumn, Operator: clause.OpEqual, Value: string(kind)},
		{Field: models.TokenSubject, Operator: clause.OpEqual, Value: subject},
		{Field: models.TokenRevokedAt, Operator: clause.OpIsNull},
	}, Logic: clause.OpAnd}, behemoth.M{models.TokenRevokedAt: s.now()})
}

// ListTokensForSubject lists the tokens of kind issued to subject that are
// neither revoked nor consumed, oldest first. Expired ones are included: the
// token manager decides what expired means.
func (s *Store) ListTokensForSubject(ctx context.Context, kind models.TokenKind, subject string) ([]*models.Token, error) {
	return s.listTokens(ctx, clause.Expression{Conditions: []clause.Condition{
		{Field: models.TokenKindColumn, Operator: clause.OpEqual, Value: string(kind)},
		{Field: models.TokenSubject, Operator: clause.OpEqual, Value: subject},
		{Field: models.TokenRevokedAt, Operator: clause.OpIsNull},
		{Field: models.TokenConsumedAt, Operator: clause.OpIsNull},
	}, Logic: clause.OpAnd})
}

// ListUnrevokedTokensForSubject lists the tokens of kind issued to subject
// that are not revoked, oldest first: ListTokensForSubject with the consumed
// ones included. A flow that revokes the tokens of operations still running
// lists them with it, since such a token was consumed when its operation
// began.
func (s *Store) ListUnrevokedTokensForSubject(ctx context.Context, kind models.TokenKind, subject string) ([]*models.Token, error) {
	return s.listTokens(ctx, clause.Expression{Conditions: []clause.Condition{
		{Field: models.TokenKindColumn, Operator: clause.OpEqual, Value: string(kind)},
		{Field: models.TokenSubject, Operator: clause.OpEqual, Value: subject},
		{Field: models.TokenRevokedAt, Operator: clause.OpIsNull},
	}, Logic: clause.OpAnd})
}

// PurgeExpiredTokens deletes the tokens that expired before the given time,
// consumed and revoked ones included, and the tokens with no expiry that
// were consumed or revoked before it. A token with no expiry that is still
// usable, such as an API key, is kept. Until the row is gone, the token gets
// errs.CodeTokenExpired, errs.CodeTokenAlreadyConsumed or
// errs.CodeTokenRevoked; after it, errs.CodeTokenNotFound. A time later than
// the store's (Now) is taken as Now. A kind kept in the key-value storage has
// no rows here: its entries expire there. Like the other purges it does one
// pass and is safe to run from several processes.
func (s *Store) PurgeExpiredTokens(ctx context.Context, before time.Time) error {
	before = s.notAfterNow(before)
	// Two deletes rather than one OR, so that each can use the index on
	// expires_at.
	if err := s.purge(ctx, &models.Token{}, clause.Expression{Conditions: []clause.Condition{
		{Field: models.TokenExpiresAt, Operator: clause.OpLessThan, Value: before},
	}}); err != nil {
		return err
	}
	return s.purge(ctx, &models.Token{}, clause.Expression{Logic: clause.OpAnd, Conditions: []clause.Condition{
		{Field: models.TokenExpiresAt, Operator: clause.OpIsNull},
	}, Children: []*clause.Expression{{Logic: clause.OpOr, Conditions: []clause.Condition{
		{Field: models.TokenConsumedAt, Operator: clause.OpLessThan, Value: before},
		{Field: models.TokenRevokedAt, Operator: clause.OpLessThan, Value: before},
	}}}})
}

// listTokens returns the tokens that match where, oldest first.
func (s *Store) listTokens(ctx context.Context, where clause.Expression) ([]*models.Token, error) {
	found, err := s.db.FindMany(ctx, &models.Token{}, where, &behemoth.QueryOptions{OrderBy: behemoth.Order{Field: models.TokenCreatedAt, Direction: behemoth.Asc}})
	if err != nil {
		return nil, err
	}
	out := make([]*models.Token, len(found))
	for i, f := range found {
		tok, ok := f.(*models.Token)
		if !ok {
			return nil, fmt.Errorf("store: unexpected %T in tokens", f)
		}
		out[i] = tok
	}
	return out, nil
}

func (s *Store) findToken(ctx context.Context, where clause.Expression) (*models.Token, error) {
	found, err := s.db.FindOne(ctx, &models.Token{}, where)
	if err != nil {
		return nil, err
	}
	tok, ok := found.(*models.Token)
	if !ok {
		return nil, fmt.Errorf("store: unexpected %T in tokens", found)
	}
	return tok, nil
}
