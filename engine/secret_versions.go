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
