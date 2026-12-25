package store

import (
	"context"
	"strings"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/models"
)

// NormalizeEmail is the one form emails are stored and looked up in.
func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// CreateUser inserts u, assigning its ID and timestamps and normalizing its
// email. BeforeCreate hooks see the normalized email and may rewrite the
// row; an email they set is normalized again before the insert. u holds the
// stored user afterwards.
func (s *Store) CreateUser(ctx context.Context, u *models.User) error {
	now := s.now()
	u.ID = s.newID()
	u.Email = NormalizeEmail(u.Email)
	u.CreatedAt, u.UpdatedAt = now, now
	return s.create(ctx, u, normalizeUserRow)
}

// normalizeUserRow puts a user row's email, if it has one, in the stored
// form. It runs on the row a create or an update is about to write, after
// the before hooks, so no path stores an email FindUserByEmail can't find.
func normalizeUserRow(row behemoth.M) {
	if email, ok := row[models.UserEmail].(string); ok {
		row[models.UserEmail] = NormalizeEmail(email)
	}
}

func (s *Store) FindUserByID(ctx context.Context, id string) (*models.User, error) {
	return s.findUser(ctx, eq(models.UserID, id))
}

func (s *Store) FindUserByEmail(ctx context.Context, email string) (*models.User, error) {
	return s.findUser(ctx, eq(models.UserEmail, NormalizeEmail(email)))
}

// FindUserBy returns the user whose column holds value, compared as it is:
// the caller passes value in its stored form. column is a canonical column
// name, one of the table's own or one a plugin contributed. It is for a
// plugin that identifies users by a column of its own, as the username
// plugin does; the column should be unique, since one of several matching
// rows is returned otherwise. A NotFound error means no user matches.
func (s *Store) FindUserBy(ctx context.Context, column string, value any) (*models.User, error) {
	return s.findUser(ctx, eq(column, value))
}

// UpdateUser applies updates (canonical column names, e.g. models.UserEmail)
// to the user with id — after BeforeUpdate hooks, which may rewrite them —
// stamps updated_at, and returns the stored user. The caller's map is never
// modified.
func (s *Store) UpdateUser(ctx context.Context, id string, updates behemoth.M) (*models.User, error) {
	updated, err := s.update(ctx, &models.User{}, id, updates, models.UserUpdatedAt, normalizeUserRow, nil)
	if err != nil {
		return nil, err
	}
	return updated.(*models.User), nil
}

// UpdateUserIfEmail is UpdateUser for a user whose email is still email when
// the change is written. email is compared as it is stored: pass the Email
// of the user that was read. The email is checked in the write itself
// (UpdateOne re-checks its expression), so a flow that read the user and
// decided from its address writes only if no other write changed the
// address since. A user with another email gets a NotFound error, as a
// missing one does.
func (s *Store) UpdateUserIfEmail(ctx context.Context, id, email string, updates behemoth.M) (*models.User, error) {
	updated, err := s.update(ctx, &models.User{}, id, updates, models.UserUpdatedAt, normalizeUserRow, &clause.Expression{
		Conditions: []clause.Condition{{Field: models.UserEmail, Operator: clause.OpEqual, Value: email}},
	})
	if err != nil {
		return nil, err
	}
	return updated.(*models.User), nil
}

// DeleteUser deletes the user with id and everything that lets someone act
// as that user: the user's sessions, accounts, database-backed tokens and
// one-time codes, and the values reserved for the user. It returns a
// NotFound error when there is no such user.
//
// The deletes share one transaction, the caller's when s is bound to one,
// and run children first, so they work whether or not the database enforces
// the foreign keys to users:
//
//  1. BeforeDelete (data.user.beforeDelete), which may refuse the delete
//  2. the user's accounts
//  3. the tokens and the one-time codes whose subject is the user's id, and
//     the user's reserved values
//  4. the user's sessions, revoked ones included, once no other transaction
//     can add one or move one to a new token (lockSessionsOf)
//  5. the user
//  6. AfterDelete (data.user.afterDelete), whose error rolls all of it back
//
// The store does not rely on ON DELETE CASCADE: a cascade removes session
// rows without telling anyone, so their cache entries would keep the tokens
// valid and no hook would fire. AfterDelete is given the deleted sessions for
// that reason; under Boot it clears their cache entries and, once the
// transaction has committed, fires auth.session.afterRevoke for each one that
// was live, then data.user.deleted.
//
// Not covered: a token in a key-value storage can't be found by its subject
// and expires on its own, and a token issued to something other than the
// user's id (an email address) is the issuing plugin's to delete, from a
// handler on data.user.beforeDelete. Sessions in which the user is the
// impersonator are left alone.
//
// Under Boot with a session cache, DeleteUser returns an unavailable error of
// code errs.CodeServerBusy when it can't remove the user's sessions from the
// cache. It has deleted nothing then: call it again. With
// SessionConfig.CacheFailureMode at core.FailOpen it deletes the user anyway.
func (s *Store) DeleteUser(ctx context.Context, id string) error {
	return s.Transaction(ctx, func(ctx context.Context, tx *Store) error {
		ctx = tx.hooks.Begin(ctx, models.UserTable)
		user, err := tx.findUser(ctx, eq(models.UserID, id))
		if err != nil {
			return err
		}
		if err := tx.hooks.BeforeDelete(ctx, tx, models.UserTable, user); err != nil {
			return err // the hook's error is the abort; returned as-is
		}

		for _, owned := range []struct {
			model  behemoth.Model
			column string
		}{
			{&models.Account{}, models.AccountUserID},
			{&models.Token{}, models.TokenSubject},
			{&models.VerificationCode{}, models.VerificationCodeSubject},
			{&models.ReservedValue{}, models.ReservedValueUserID},
		} {
			if err := tx.db.DeleteMany(ctx, owned.model, eq(owned.column, id)); err != nil {
				return err
			}
		}
		sessions, err := tx.lockSessionsOf(ctx, id)
		if err != nil {
			return err
		}
		if err := tx.db.DeleteMany(ctx, &models.Session{}, eq(models.SessionUserID, id)); err != nil {
			return err
		}
		if err := tx.db.DeleteOne(ctx, &models.User{}, eq(models.UserID, id)); err != nil {
			return err
		}
		// The hook's error rolls the delete back; returned as-is.
		return tx.hooks.AfterDelete(ctx, tx, models.UserTable, user, sessions)
	})
}

// lockSessionsOf returns every session of the user with id, and keeps the
// list complete until the transaction s is bound to ends: no other
// transaction can give the user a session, or move one to a new token. It is
// for DeleteUser only, which deletes the rows in the same transaction: the
// values it writes to them must never be committed, and the sessions it
// returns carry the reason it wrote.
//
// behemoth.Database has no call that locks a row without changing it, so
// this changes the rows:
//
//   - The user's row gets another email. The insert of a new session waits
//     for this write, because of its foreign key, and then fails: the user is
//     gone. It has to be the email. On PostgreSQL such an insert waits only
//     for a write that changes a column of a unique index.
//   - Each session's row gets a reason for its revocation. A write that moves
//     the session to a new token waits for this one, and then finds no row.
//     On MySQL the write also brings the sessions committed since the
//     transaction's first read into the list.
//
// MongoDB has no foreign keys, so there a new session is still possible. On
// SQL Server an insert that waits holds locks of its own, which the
// statements after this one can meet: the database then ends the insert or
// the delete as the victim of a deadlock.
func (s *Store) lockSessionsOf(ctx context.Context, id string) ([]*models.Session, error) {
	if err := s.db.UpdateOne(ctx, &models.User{}, eq(models.UserID, id),
		behemoth.M{models.UserEmail: id + "@deleted.invalid"}); err != nil {
		return nil, err
	}
	if err := s.db.UpdateMany(ctx, &models.Session{}, eq(models.SessionUserID, id),
		behemoth.M{models.SessionRevokedReason: "user_deleted"}); err != nil {
		return nil, err
	}
	return s.ListSessionsForUser(ctx, id)
}

func (s *Store) findUser(ctx context.Context, where clause.Expression) (*models.User, error) {
	found, err := s.db.FindOne(ctx, &models.User{}, where)
	if err != nil {
		return nil, err
	}
	return found.(*models.User), nil
}

func eq(field string, value any) clause.Expression {
	return clause.Expression{Conditions: []clause.Condition{{Field: field, Operator: clause.OpEqual, Value: value}}}
}
