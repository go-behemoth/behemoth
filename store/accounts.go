package store

import (
	"context"
	"fmt"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
)

// deleteAccountAttempts is how many times DeleteAccountIf runs a transaction
// that keeps losing deadlocks.
const deleteAccountAttempts = 4

// CreateAccount inserts a, assigning its ID and timestamps and sealing its
// OAuth tokens (models.AccountSecretColumns): data hooks and the database
// only ever see the sealed form, a keeps the plaintext. A second account
// with the same provider and account id is a DuplicateKey error.
func (s *Store) CreateAccount(ctx context.Context, a *models.Account) error {
	const op = "Store.CreateAccount"
	now := s.now()
	a.ID = s.newID()
	a.CreatedAt, a.UpdatedAt = now, now

	access, refresh, id := a.AccessToken, a.RefreshToken, a.IDToken
	defer func() { a.AccessToken, a.RefreshToken, a.IDToken = access, refresh, id }()
	for _, secret := range accountSecrets(a) {
		if *secret.value == "" {
			continue
		}
		sealed, err := s.seal(op, *secret.value, accountBinding(a.ID, secret.column))
		if err != nil {
			return err
		}
		*secret.value = sealed
	}
	return s.create(ctx, a, nil)
}

// accountSecret is a sealed column of an account and its field.
type accountSecret struct {
	column string
	value  *string
}

// accountSecrets returns the sealed columns of a (models.AccountSecretColumns)
// with their fields.
func accountSecrets(a *models.Account) []accountSecret {
	return []accountSecret{
		{models.AccountAccessToken, &a.AccessToken},
		{models.AccountRefreshToken, &a.RefreshToken},
		{models.AccountIDToken, &a.IDToken},
	}
}

// accountBinding binds a token to its account and its column, so that it
// opens neither in another account's row nor as another of its tokens.
func accountBinding(accountID, column string) SealBinding {
	return SealBinding{Purpose: models.AccountTable + "." + column, Owner: accountID}
}

func (s *Store) FindAccountByID(ctx context.Context, id string) (*models.Account, error) {
	return s.findAccount(ctx, eq(models.AccountID, id))
}

// FindAccount finds the account a provider knows as accountID.
func (s *Store) FindAccount(ctx context.Context, providerID, accountID string) (*models.Account, error) {
	return s.findAccount(ctx, clause.Expression{Conditions: []clause.Condition{
		{Field: models.AccountProviderID, Operator: clause.OpEqual, Value: providerID},
		{Field: models.AccountAccountID, Operator: clause.OpEqual, Value: accountID},
	}, Logic: clause.OpAnd})
}

// ListAccountsForUser lists userID's accounts, oldest first.
func (s *Store) ListAccountsForUser(ctx context.Context, userID string) ([]*models.Account, error) {
	found, err := s.db.FindMany(ctx, &models.Account{}, eq(models.AccountUserID, userID),
		&behemoth.QueryOptions{OrderBy: behemoth.Order{Field: models.AccountCreatedAt, Direction: behemoth.Asc}})
	if err != nil {
		return nil, err
	}
	out := make([]*models.Account, len(found))
	for i, f := range found {
		if out[i], err = s.openAccount(f, "Store.ListAccountsForUser"); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// UpdateAccount applies changes (canonical column names) to the account with
// id, stamps updated_at, and returns the stored account. A token column is
// given in plaintext and sealed before hooks see it; "" or nil clears it.
// The caller's map is never modified.
func (s *Store) UpdateAccount(ctx context.Context, id string, changes behemoth.M) (*models.Account, error) {
	const op = "Store.UpdateAccount"
	changes = copyRow(changes)
	for _, col := range models.AccountSecretColumns {
		v, ok := changes[col]
		if !ok {
			continue
		}
		plaintext, isString := v.(string)
		if v != nil && !isString {
			return nil, errs.NewValidationError(op, models.AccountTable, fmt.Errorf("%s must be a string, got %T", col, v))
		}
		if plaintext == "" {
			changes[col] = nil
			continue
		}
		sealed, err := s.seal(op, plaintext, accountBinding(id, col))
		if err != nil {
			return nil, err
		}
		changes[col] = sealed
	}
	updated, err := s.update(ctx, &models.Account{}, id, changes, models.AccountUpdatedAt, nil, nil)
	if err != nil {
		return nil, err
	}
	return s.openAccount(updated, op)
}

// ReplacePasswordHash sets the password hash of the account with id to hash,
// if the account still holds old. It is for a rehash, which stores the same
// password under a new hash, so it fires no data hooks and leaves updated_at
// as it is. old is checked in the write itself (UpdateOne re-checks its
// expression), so a password set after old was read stays: the account then
// holds another hash, and the result is a NotFound error, as for a missing
// account.
func (s *Store) ReplacePasswordHash(ctx context.Context, id, old, hash string) error {
	return s.db.UpdateOne(ctx, &models.Account{}, clause.Expression{Conditions: []clause.Condition{
		{Field: models.AccountID, Operator: clause.OpEqual, Value: id},
		{Field: models.AccountPasswordHash, Operator: clause.OpEqual, Value: old},
	}}, behemoth.M{models.AccountPasswordHash: hash})
}

// CountCredentialAccountsWithHash counts the credential accounts whose
// password hash contains hashPart, taken literally. The emailpassword plugin
// counts the hashes made under a key version with it, by the text that
// names the version in a hash. An empty hashPart is a validation error,
// since it would match every hash.
func (s *Store) CountCredentialAccountsWithHash(ctx context.Context, hashPart string) (int, error) {
	where, err := credentialHashesWith("Store.CountCredentialAccountsWithHash", hashPart)
	if err != nil {
		return 0, err
	}
	n, err := s.db.Count(ctx, &models.Account{}, where)
	return int(n), err
}

// DeleteCredentialAccountsWithHash deletes the credential accounts whose
// password hash contains hashPart, taken literally. The emailpassword
// plugin drops the hashes made under a key version with it. A user without
// a credential account signs in with a password again once a password
// reset creates the account anew. It fires no data hooks, as DeleteAccount
// doesn't. An empty hashPart is a validation error, since it would match
// every hash.
func (s *Store) DeleteCredentialAccountsWithHash(ctx context.Context, hashPart string) error {
	where, err := credentialHashesWith("Store.DeleteCredentialAccountsWithHash", hashPart)
	if err != nil {
		return err
	}
	return s.db.DeleteMany(ctx, &models.Account{}, where)
}

// credentialHashesWith selects the credential accounts whose password hash
// contains hashPart. It returns a validation error for an empty hashPart.
func credentialHashesWith(op, hashPart string) (clause.Expression, error) {
	if hashPart == "" {
		return clause.Expression{}, errs.NewValidationError(op, models.AccountTable, fmt.Errorf("an empty hash part matches every password hash"))
	}
	return clause.Expression{Logic: clause.OpAnd, Conditions: []clause.Condition{
		{Field: models.AccountProviderID, Operator: clause.OpEqual, Value: models.ProviderCredential},
		{Field: models.AccountPasswordHash, Operator: clause.OpContains, Value: hashPart},
	}}, nil
}

func (s *Store) DeleteAccount(ctx context.Context, id string) error {
	return s.db.DeleteOne(ctx, &models.Account{}, eq(models.AccountID, id))
}

// DeleteAccountIf deletes the account with id of the user userID if check
// accepts the accounts the user has left, oldest first. An error from check
// rolls the delete back and is returned as it is. A user without such an
// account gets a NotFound error. Like DeleteAccount, it fires no data hooks.
//
// Of two calls for one user at the same moment, the second waits for the first,
// and its check sees what the first left. To lock the accounts, the call writes
// updated_at on all of them, so the remaining ones get a new value. It selects
// them by user_id, as DeleteUser does. Other ways to select them, or a lock on
// the user's row, deadlock with DeleteUser on MySQL.
//
// The call runs in a transaction, which starts again when it loses a deadlock or
// MongoDB retries it. check then runs again, too. On a Store that is already
// bound to a transaction, the call runs once. If that transaction read something
// before, check can see an account on MySQL that another call has deleted.
func (s *Store) DeleteAccountIf(ctx context.Context, userID, id string, check func(remaining []*models.Account) error) error {
	remove := func(ctx context.Context, tx *Store) error {
		if err := tx.db.UpdateMany(ctx, &models.Account{}, eq(models.AccountUserID, userID),
			behemoth.M{models.AccountUpdatedAt: tx.now()}); err != nil {
			return err
		}
		if err := tx.db.DeleteOne(ctx, &models.Account{}, clause.Expression{Logic: clause.OpAnd, Conditions: []clause.Condition{
			{Field: models.AccountID, Operator: clause.OpEqual, Value: id},
			{Field: models.AccountUserID, Operator: clause.OpEqual, Value: userID},
		}}); err != nil {
			return err
		}
		remaining, err := tx.ListAccountsForUser(ctx, userID)
		if err != nil {
			return err
		}
		return check(remaining)
	}
	for attempt := 1; ; attempt++ {
		err := s.Transaction(ctx, remove)
		if !s.lostDeadlock(err) || attempt == deleteAccountAttempts {
			return err
		}
	}
}

func (s *Store) findAccount(ctx context.Context, where clause.Expression) (*models.Account, error) {
	found, err := s.db.FindOne(ctx, &models.Account{}, where)
	if err != nil {
		return nil, err
	}
	return s.openAccount(found, "Store.FindAccount")
}

// openAccount returns a copy of the stored account with its tokens opened.
// A copy, because the stored model may already have been handed to an
// after-hook, which must keep seeing the sealed form.
func (s *Store) openAccount(found behemoth.Model, op string) (*models.Account, error) {
	stored, ok := found.(*models.Account)
	if !ok {
		return nil, fmt.Errorf("store: unexpected %T in accounts", found)
	}
	a := *stored
	for _, secret := range accountSecrets(&a) {
		if *secret.value == "" {
			continue
		}
		plaintext, err := s.open(op, *secret.value, accountBinding(a.ID, secret.column))
		if err != nil {
			return nil, err
		}
		*secret.value = plaintext
	}
	return &a, nil
}
