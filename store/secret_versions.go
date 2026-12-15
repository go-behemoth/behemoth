package store

import (
	"context"
	"fmt"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
)

// The operations on secret_versions, the record of each version of the
// master secret the application held (ADR-0016). Boot records the versions
// its key manager holds, at the start and after each rotation.
// RetireVersion, which will mark a version retired, isn't built yet. The
// table has a row per version and fires no data hooks, so the writes are
// plain.
//
// Each operation returns the adapter's error when the table is missing, as
// it is when PrepareConfig.SkipSecretVersions is set or the migration that
// creates it hasn't run.

// RecordSecretVersions records each of versions that has no row yet, with
// the time of the call. A version that has a row keeps it as it is, retired
// or not, including a row that another process wrote first. A version under 1
// is a validation error, and then nothing is written.
//
// Call it outside a transaction: another process can write a version
// between the read and the write, and on PostgreSQL the duplicate key that
// follows aborts the transaction it happens in.
func (s *Store) RecordSecretVersions(ctx context.Context, versions []int) error {
	const op = "Store.RecordSecretVersions"
	for _, version := range versions {
		if err := checkSecretVersion(op, version); err != nil {
			return err
		}
	}
	rows, err := s.ListSecretVersions(ctx)
	if err != nil {
		return err
	}
	held := make(map[int]bool, len(rows)+len(versions))
	for _, row := range rows {
		held[row.Version] = true
	}
	now := s.now()
	for _, version := range versions {
		if held[version] {
			continue
		}
		held[version] = true
		err := s.db.Create(ctx, &models.SecretVersion{Version: version, RecordedAt: now})
		if err != nil && !errs.IsDuplicateKey(err) { // a duplicate: another process recorded it first
			return err
		}
	}
	return nil
}

// ListSecretVersions returns every row of secret_versions, in the order of
// the versions.
func (s *Store) ListSecretVersions(ctx context.Context) ([]*models.SecretVersion, error) {
	found, err := s.db.FindMany(ctx, &models.SecretVersion{}, clause.Expression{},
		&behemoth.QueryOptions{OrderBy: behemoth.Order{Field: models.SecretVersionVersion, Direction: behemoth.Asc}})
	if err != nil {
		return nil, err
	}
	out := make([]*models.SecretVersion, len(found))
	for i, f := range found {
		row, ok := f.(*models.SecretVersion)
		if !ok {
			return nil, fmt.Errorf("store: unexpected %T in %s", f, models.SecretVersionTable)
		}
		out[i] = row
	}
	return out, nil
}

// MarkSecretVersionRetired marks version retired, at the time of the call.
// A version already retired keeps the time it was first marked, so a second
// call changes nothing. A version without a row is a NotFound error, and a
// version under 1 a validation error.
func (s *Store) MarkSecretVersionRetired(ctx context.Context, version int) error {
	const op = "Store.MarkSecretVersionRetired"
	if err := checkSecretVersion(op, version); err != nil {
		return err
	}
	unretired := secretVersionRow(version, clause.OpIsNull)
	err := s.db.UpdateOne(ctx, &models.SecretVersion{}, unretired, behemoth.M{models.SecretVersionRetiredAt: s.now()})
	if !errs.IsNotFound(err) {
		return err
	}
	// No row matched: the version is retired already, or has no row.
	if _, err := s.db.FindOne(ctx, &models.SecretVersion{}, secretVersionRow(version, "")); err != nil {
		if errs.IsNotFound(err) {
			return errs.NewNotFound(op, "secret_version", err)
		}
		return err
	}
	return nil
}

// ClearSecretVersionRetired removes the retired mark of version, and
// reports whether there was one to remove. A version that isn't retired, or
// has no row, changes nothing. A version under 1 is a validation error.
//
// A retired version that becomes current again loses its mark this way:
// new values depend on it.
func (s *Store) ClearSecretVersionRetired(ctx context.Context, version int) (bool, error) {
	const op = "Store.ClearSecretVersionRetired"
	if err := checkSecretVersion(op, version); err != nil {
		return false, err
	}
	retired := secretVersionRow(version, clause.OpNotNull)
	err := s.db.UpdateOne(ctx, &models.SecretVersion{}, retired, behemoth.M{models.SecretVersionRetiredAt: nil})
	if errs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// secretVersionRow selects the row of version, and with retiredAt
// (clause.OpIsNull or clause.OpNotNull) only when its retired_at is null or
// set. An empty retiredAt selects the row either way.
func secretVersionRow(version int, retiredAt clause.Operator) clause.Expression {
	conditions := []clause.Condition{{Field: models.SecretVersionVersion, Operator: clause.OpEqual, Value: version}}
	if retiredAt != "" {
		conditions = append(conditions, clause.Condition{Field: models.SecretVersionRetiredAt, Operator: retiredAt})
	}
	return clause.Expression{Logic: clause.OpAnd, Conditions: conditions}
}

// checkSecretVersion returns a validation error for a version under 1. The
// key manager numbers versions from 1.
func checkSecretVersion(op string, version int) error {
	if version < 1 {
		return errs.NewValidationError(op, "version", fmt.Errorf("version %d is under 1: versions of the master secret start at 1", version))
	}
	return nil
}
