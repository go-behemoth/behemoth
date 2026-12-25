package store

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
)

// The operations on secret_versions, the record of each version of the
// master secret the application held (ADR-0016). Boot records the versions
// its key manager holds, at the start and after each rotation, and
// engine.Instance.RetireVersion marks a version retired. The
// table has a row per version and fires no data hooks, so the writes are
// plain.
//
// Each operation returns the adapter's error when the table is missing, as
// it is when PrepareConfig.SkipSecretVersions is set or the migration that
// creates it hasn't run.

// secretVersionAttempts bounds the tries of RecordSecretVersions, whose
// writes can lose a deadlock on MySQL to another process that records the
// same version.
const secretVersionAttempts = 8

// RecordSecretVersions records the versions fingerprints lists, each with
// the fingerprint of its secret (crypto.SecretFingerprint), and returns
// every row as ListSecretVersions does. A version without a row gets one,
// with the time of the call. A row without a fingerprint gets it. Any other
// row stays as it is, retired or not, including one that another process
// wrote first. An empty fingerprint records a version whose secret the
// caller doesn't hold.
//
// The rows are read after the writes. Compare their fingerprints with those
// given: when two processes record different secrets under one version, the
// first fingerprint stays, and only the second process can tell.
//
// A version under 1 is a validation error, and then nothing is written.
//
// Call it outside a transaction: another process can write a version
// between the read and the write, and on PostgreSQL the duplicate key that
// follows aborts the transaction it happens in. Outside one, a write that
// loses a deadlock runs again.
func (s *Store) RecordSecretVersions(ctx context.Context, fingerprints map[int]string) ([]*models.SecretVersion, error) {
	const op = "Store.RecordSecretVersions"
	versions := slices.Sorted(maps.Keys(fingerprints))
	for _, version := range versions {
		if err := checkSecretVersion(op, version); err != nil {
			return nil, err
		}
	}
	for attempt := 1; ; attempt++ {
		rows, err := s.recordSecretVersions(ctx, versions, fingerprints)
		if !s.lostDeadlock(err) || attempt == secretVersionAttempts {
			return rows, err
		}
	}
}

// recordSecretVersions is one try of RecordSecretVersions. versions are the
// keys of fingerprints, in order. A second try reads the rows again, so it
// writes only what the first one didn't.
func (s *Store) recordSecretVersions(ctx context.Context, versions []int, fingerprints map[int]string) ([]*models.SecretVersion, error) {
	rows, err := s.ListSecretVersions(ctx)
	if err != nil {
		return nil, err
	}
	recorded := make(map[int]*models.SecretVersion, len(rows))
	for _, row := range rows {
		recorded[row.Version] = row
	}
	now := s.now()
	wrote := false
	for _, version := range versions {
		row, fingerprint := recorded[version], fingerprints[version]
		switch {
		case row == nil:
			err := s.db.Create(ctx, &models.SecretVersion{Version: version, Fingerprint: fingerprint, RecordedAt: now})
			if err != nil && !errs.IsDuplicateKey(err) { // a duplicate: another process recorded it first
				return nil, err
			}
		case row.Fingerprint == "" && fingerprint != "":
			err := s.db.UpdateOne(ctx, &models.SecretVersion{}, secretVersionRow(version, models.SecretVersionFingerprint, clause.OpIsNull),
				behemoth.M{models.SecretVersionFingerprint: fingerprint})
			if err != nil && !errs.IsNotFound(err) { // not found: another process added it first
				return nil, err
			}
		default:
			continue
		}
		wrote = true
	}
	if !wrote {
		return rows, nil
	}
	return s.ListSecretVersions(ctx)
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
	unretired := secretVersionRow(version, models.SecretVersionRetiredAt, clause.OpIsNull)
	err := s.db.UpdateOne(ctx, &models.SecretVersion{}, unretired, behemoth.M{models.SecretVersionRetiredAt: s.now()})
	if !errs.IsNotFound(err) {
		return err
	}
	// No row matched: the version is retired already, or has no row.
	if _, err := s.db.FindOne(ctx, &models.SecretVersion{}, secretVersionRow(version, "", "")); err != nil {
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
	retired := secretVersionRow(version, models.SecretVersionRetiredAt, clause.OpNotNull)
	err := s.db.UpdateOne(ctx, &models.SecretVersion{}, retired, behemoth.M{models.SecretVersionRetiredAt: nil})
	if errs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// secretVersionRow selects the row of version, and with column only when
// that column is null or set, as is says (clause.OpIsNull or
// clause.OpNotNull). An empty column selects the row either way.
func secretVersionRow(version int, column string, is clause.Operator) clause.Expression {
	conditions := []clause.Condition{{Field: models.SecretVersionVersion, Operator: clause.OpEqual, Value: version}}
	if column != "" {
		conditions = append(conditions, clause.Condition{Field: column, Operator: is})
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
