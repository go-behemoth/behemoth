package engine

import (
	"context"
	"fmt"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry"
)

// recordSecretVersions records each version of the master secret that keys
// holds in secret_versions (ADR-0016), then removes the retired mark of the
// current version, if it has one. Boot calls it unless
// PrepareConfig.SkipSecretVersions is set.
//
// A missing table is a configuration error that says to apply the migration
// that creates it, or to turn the table off: recording nothing would leave
// the table nothing to check a later start against. resolver gives the
// table's name in the database, for the message.
func recordSecretVersions(ctx context.Context, st *store.Store, keys crypto.KeyManager, resolver behemoth.SchemaResolver, log telemetry.Logger) error {
	if err := st.RecordSecretVersions(ctx, keys.Versions()); err != nil {
		if errs.IsUndefinedTable(err) {
			return errs.NewConfigurationError("Boot", fmt.Sprintf(
				"the table %s doesn't exist: generate and apply the migration that creates it before this version of Behemoth starts, "+
					"or set PrepareConfig.SkipSecretVersions to run without it", resolver.Resolve(models.SecretVersionTable)), err)
		}
		return fmt.Errorf("recording the versions of the master secret: %w", err)
	}
	return unretireCurrentVersion(ctx, st, keys.CurrentVersion(), log)
}

// recordOnRotation returns the function Boot gives keys.OnRotation, unless
// PrepareConfig.SkipSecretVersions is set. After each rotation it records
// every version keys holds, and removes the retired mark of the current
// version, as recordSecretVersions does at Boot. Since it records every
// held version, a version whose earlier write failed gets its row too.
//
// ctx is the instance's, so Close cancels a write that hangs. A failed
// write can't fail the rotation, which is already in place: log gets an
// Error line, and the next write, at a rotation or at a start, records the
// versions held then.
func recordOnRotation(ctx context.Context, st *store.Store, keys crypto.KeyManager, log telemetry.Logger) func(added []int, current int) {
	return func(added []int, current int) {
		versions := keys.Versions()
		if err := st.RecordSecretVersions(ctx, versions); err != nil {
			log.Error(ctx, "recording the versions of the master secret after a rotation failed; the next start records the versions it holds",
				telemetry.ErrorFields(err, behemoth.M{"versions": versions, "added": added, "current": current}))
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
