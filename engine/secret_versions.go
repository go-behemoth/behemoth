package engine

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry"
)

// checkSecretVersions checks the versions of the master secret that
// secret_versions records against those keys holds (ADR-0016). It writes
// nothing. Boot calls it unless PrepareConfig.SkipSecretVersions is set, and
// then calls recordSecretVersions.
//
// A version whose fingerprint differs from the recorded one has a different
// secret than the values made under it. Boot refuses to start with one, with
// a configuration error that names every such version.
//
// A recorded version that isn't retired and that keys doesn't hold is
// missing: values may still depend on it. Boot refuses to start with a
// missing version, with a configuration error that names every such
// version, unless allowed (BootConfig.AllowMissingSecretVersions) lists it.
// It returns the missing versions that allowed let through, in order, for
// Boot's warning.
//
// A missing table is a configuration error that says to apply the migration
// that creates it, or to turn the table off: recording nothing would leave
// the table nothing to check a later start against. resolver gives the
// table's name in the database, for the messages.
func checkSecretVersions(ctx context.Context, st *store.Store, keys crypto.KeyManager, resolver behemoth.SchemaResolver, allowed []int) ([]int, error) {
	table := resolver.Resolve(models.SecretVersionTable)
	rows, err := st.ListSecretVersions(ctx)
	if err != nil {
		if errs.IsUndefinedTable(err) {
			return nil, errs.NewConfigurationError("Boot", fmt.Sprintf(
				"the table %s doesn't exist: generate and apply the migration that creates it before this version of Behemoth starts, "+
					"or set PrepareConfig.SkipSecretVersions to run without it", table), err)
		}
		return nil, fmt.Errorf("reading the versions of the master secret: %w", err)
	}
	fingerprints, err := secretFingerprints(keys)
	if err != nil {
		return nil, err
	}
	if changed := changedVersions(rows, fingerprints); len(changed) > 0 {
		return nil, changedSecretError(table, changed)
	}
	refused, allowedMissing := missingVersions(rows, keys.Versions(), allowed)
	if len(refused) > 0 {
		return nil, errs.NewConfigurationError("Boot", fmt.Sprintf(
			"the secret source lacks versions of the master secret that the table %s records and that aren't retired: %s. "+
				"Values sealed, hashed, or signed under them may still depend on them. Put each back in the source, and retire it with "+
				"Instance.RetireVersion before you remove it. To start without one, such as one whose secret is lost, "+
				"list it in BootConfig.AllowMissingSecretVersions, then retire it", table, joinVersions(refused)), nil)
	}
	return allowedMissing, nil
}

// recordSecretVersions records each version of the master secret that keys
// holds in secret_versions, with its fingerprint, and removes the retired
// mark of the current version, if it has one. Boot calls it after
// checkSecretVersions, unless BootConfig.CheckOnly is set.
//
// When a process that started at the same time recorded a different secret
// for a version first, it returns the error checkSecretVersions gives for
// one. Versions that only this process holds may have rows by then.
func recordSecretVersions(ctx context.Context, st *store.Store, keys crypto.KeyManager, resolver behemoth.SchemaResolver, log telemetry.Logger) error {
	changed, err := recordHeldVersions(ctx, st, keys)
	if err != nil {
		return fmt.Errorf("recording the versions of the master secret: %w", err)
	}
	if len(changed) > 0 {
		return changedSecretError(resolver.Resolve(models.SecretVersionTable), changed)
	}
	return unretireCurrentVersion(ctx, st, keys.CurrentVersion(), log)
}

// recordHeldVersions records the versions keys holds, with their
// fingerprints, and returns those that secret_versions records with a
// different secret, in order.
func recordHeldVersions(ctx context.Context, st *store.Store, keys crypto.KeyManager) (changed []int, err error) {
	fingerprints, err := secretFingerprints(keys)
	if err != nil {
		return nil, err
	}
	rows, err := st.RecordSecretVersions(ctx, fingerprints)
	if err != nil {
		return nil, err
	}
	return changedVersions(rows, fingerprints), nil
}

// secretFingerprints returns the fingerprint of each version keys holds.
func secretFingerprints(keys crypto.KeyManager) (map[int]string, error) {
	fingerprints := map[int]string{}
	for _, version := range keys.Versions() {
		fingerprint, err := crypto.SecretFingerprint(keys, version)
		if err != nil {
			return nil, fmt.Errorf("the fingerprint of version %d of the master secret: %w", version, err)
		}
		fingerprints[version] = fingerprint
	}
	return fingerprints, nil
}

// changedVersions returns the versions in rows, the rows of
// secret_versions, whose recorded fingerprint isn't the one in
// fingerprints, in the order of rows. A retired version counts too: a
// version's number names one secret for good. A row without a fingerprint,
// or a version fingerprints lacks, has nothing to compare.
func changedVersions(rows []*models.SecretVersion, fingerprints map[int]string) []int {
	var changed []int
	for _, row := range rows {
		held, ok := fingerprints[row.Version]
		if ok && row.Fingerprint != "" && row.Fingerprint != held {
			changed = append(changed, row.Version)
		}
	}
	return changed
}

// changedSecretError is the configuration error for versions whose secret
// isn't the one recorded in table.
func changedSecretError(table string, versions []int) error {
	return errs.NewConfigurationError("Boot", fmt.Sprintf(
		"these versions of the master secret have a different secret than when the table %s recorded them: %s. "+
			"Values sealed, hashed, or signed with the recorded secret can't be opened or checked with this one. "+
			"Put the recorded secret back, and add a new secret as a new version. If you don't have the recorded secret, as with a copy of "+
			"another deployment's database, take its version out of the source, and list it in BootConfig.AllowMissingSecretVersions",
		table, joinVersions(versions)), nil)
}

// missingVersions returns the versions in rows, the rows of
// secret_versions, that aren't retired and that the key manager doesn't
// hold. held lists the versions it holds. The missing versions that allowed
// lists go in allowedMissing, and the others in refused, both in the order
// of the versions, as rows are.
func missingVersions(rows []*models.SecretVersion, held, allowed []int) (refused, allowedMissing []int) {
	for _, row := range rows {
		if row.RetiredAt != nil || slices.Contains(held, row.Version) {
			continue
		}
		if slices.Contains(allowed, row.Version) {
			allowedMissing = append(allowedMissing, row.Version)
		} else {
			refused = append(refused, row.Version)
		}
	}
	return refused, allowedMissing
}

// joinVersions writes versions as "1, 3", for a message.
func joinVersions(versions []int) string {
	parts := make([]string, len(versions))
	for i, v := range versions {
		parts[i] = strconv.Itoa(v)
	}
	return strings.Join(parts, ", ")
}

// checkAllowedMissingVersions returns a configuration error when allowed,
// BootConfig.AllowMissingSecretVersions, holds a version under 1, which no
// table records. Boot calls it whether the table is on or not, so that a
// mistake in the setting shows before the table is turned on.
func checkAllowedMissingVersions(allowed []int) error {
	for _, v := range allowed {
		if v < 1 {
			return errs.NewConfigurationError("Boot", fmt.Sprintf(
				"BootConfig.AllowMissingSecretVersions holds %d: versions of the master secret start at 1", v), nil)
		}
	}
	return nil
}

// logSecretVersionWarnings logs Boot's Warn lines about secret_versions, at
// every start. logBootSummary calls it, so that a line means Boot
// succeeded. It logs one line in each of these cases:
//
//   - skipped (PrepareConfig.SkipSecretVersions) is set: no version is
//     recorded, and nothing checks that a missing one was retired, or that
//     each one has the secret it had before
//   - allowed (BootConfig.AllowMissingSecretVersions) isn't empty and the
//     table is on: Boot starts without the versions it lists. The line
//     names them, and the missing ones at this start (allowedMissing, as
//     checkSecretVersions returned them).
func logSecretVersionWarnings(ctx context.Context, log telemetry.Logger, skipped bool, allowed, allowedMissing []int) {
	if skipped {
		log.Warn(ctx, "PrepareConfig.SkipSecretVersions is set; Boot records no version of the master secret, "+
			"and a start without a version that values still depend on, or with a different secret for it, goes unnoticed", nil)
		return
	}
	if len(allowed) > 0 {
		log.Warn(ctx, "BootConfig.AllowMissingSecretVersions is set; Boot starts without the versions of the master secret it lists, "+
			"although values may still depend on them. Retire each with Instance.RetireVersion, then remove it from the setting",
			behemoth.M{"versions": slices.Sorted(slices.Values(allowed)), "missing": allowedMissing})
	}
}

// recordOnRotation returns the function Boot gives keys.OnRotation, unless
// PrepareConfig.SkipSecretVersions is set. After each rotation it records
// every version keys holds, and removes the retired mark of the current
// version, as recordSecretVersions does at Boot. Since it records every
// held version, a version whose earlier write failed gets its row too.
//
// A version that another process recorded with a different secret gets an
// Error line. The rotation is in place by then, and this process keeps its
// secret until it restarts. A rotation that adds the version before it makes
// it current gets the line before any value depends on the version.
//
// ctx is the instance's, so Close cancels a write that hangs. A failed
// write can't fail the rotation, which is already in place: log gets an
// Error line, and the next write, at a rotation or at a start, records the
// versions held then.
func recordOnRotation(ctx context.Context, st *store.Store, keys crypto.KeyManager, log telemetry.Logger) func(added []int, current int) {
	return func(added []int, current int) {
		changed, err := recordHeldVersions(ctx, st, keys)
		if err != nil {
			log.Error(ctx, "recording the versions of the master secret after a rotation failed; the next start records the versions it holds",
				telemetry.ErrorFields(err, behemoth.M{"versions": keys.Versions(), "added": added, "current": current}))
		}
		if len(changed) > 0 {
			log.Error(ctx, "versions of the master secret have a different secret here than in the process that recorded them first, "+
				"so other replicas can't open or check what this process makes under them. "+
				"Put the recorded secret back in this process's source, then restart it",
				behemoth.M{"versions": changed, "current": current})
		}
		if err := unretireCurrentVersion(ctx, st, current, log); err != nil {
			log.Error(ctx, "a rotation made a version of the master secret current, and removing its retired mark failed",
				telemetry.ErrorFields(err, behemoth.M{"version": current}))
		}
	}
}

// unretireCurrentVersion removes the retired mark of current, the current
// version of the master secret, and logs a Warn line when there was one:
// new values depend on the version, so it has to stay in the source. A
// rollback to a retired version, or a source that serves it again, gets
// here.
func unretireCurrentVersion(ctx context.Context, st *store.Store, current int, log telemetry.Logger) error {
	cleared, err := st.ClearSecretVersionRetired(ctx, current)
	if err != nil {
		return fmt.Errorf("clearing the retired mark of the current version of the master secret: %w", err)
	}
	if cleared {
		log.Warn(ctx, "the current version of the master secret was retired; its mark is removed, since new values depend on it", behemoth.M{
			"version": current,
		})
	}
	return nil
}
