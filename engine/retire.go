package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/telemetry"
)

// RetireOptions are the options of Instance.RetireVersion.
type RetireOptions struct {
	// Drop removes what depends on the version and can't move to the
	// current one: the sessions, tokens, and one-time codes made under it
	// that can still be used, and each plugin's hashes made under it
	// (core.HashedValuesPlugin), such as password hashes and recovery
	// codes. Without it, RetireVersion refuses while any of them is left.
	Drop bool
}

// RevokeReasonKeyVersionRetired is the reason Instance.RetireVersion gives
// the session manager for each session it ends.
const RevokeReasonKeyVersionRetired = "key_version_retired"

// retireSessionPage is the number of session IDs RetireVersion reads at a
// time.
const retireSessionPage = 500

// RetireVersion retires version of the master secret: once it returns
// without an error, nothing stored depends on the version any more, and
// the operator can remove it from the secret source. It doesn't change the
// key manager: each replica stops holding the version when it next starts
// without it. It returns the counts it found (Instance.VersionUsage) before
// it dropped anything.
//
// It returns a validation error, and changes nothing, when:
//
//   - version is under 1, or is the current version
//   - values are still sealed under version. Instance.Reseal moves them
//     first. A value that doesn't open keeps the version from retiring.
//   - without opts.Drop, sessions, tokens, one-time codes, or hashes made
//     under version are left. The message counts them.
//
// A version the key manager doesn't hold, such as one already removed from
// the source, retires once no sealed value depends on it.
//
// With opts.Drop, it drops what is left, and what was made under version
// after the count, in this order:
//
//  1. the sessions, ended one by one through the session manager with the
//     reason RevokeReasonKeyVersionRetired, so that its cache drops them too
//  2. the tokens and the one-time codes, deleted by the store
//  3. each plugin's hashes, through DropHashed, in the order the plugins
//     booted
//
// The first error stops it, and the version isn't marked. What was dropped
// stays dropped, and running RetireVersion again is safe. Under the default
// SessionConfig.CacheFailureMode, a session whose revoked copy the session
// cache didn't take stops it too, although the session's row is revoked. A
// later run doesn't write that copy again, so the cached session stays
// usable until its cache entry expires or the version leaves the source.
//
// Last, it marks the version retired in secret_versions, recording a row
// for it first when it has none. A version already retired keeps the time
// of its first mark. With PrepareConfig.SkipSecretVersions set, it marks
// nothing.
//
// Each run that gets past the refusals and the count logs one line from
// the crypto component with the counts: Info when it ends, Error when an
// error stops it. It also records the audit event
// telemetry.AuditSecretRetired, with the outcome failure when an error
// stopped it. The event's actor is the caller in ctx (identity.WithCaller),
// or the system without one. The line and the event are written with a
// context of their own, so a run that ctx cut short is recorded too.
//
// A replica that still seals under version, because the rotation hasn't
// reached it, can write a value after the count. Retire a version only once
// every replica has the new current version. See ADR-0016.
func (i *Instance) RetireVersion(ctx context.Context, version int, opts RetireOptions) (VersionUsage, error) {
	const op = "Instance.RetireVersion"
	current := i.Auth.Crypto.Keys.CurrentVersion()
	switch {
	case version < 1:
		return VersionUsage{}, errs.NewInvalidInputError(op, "version", fmt.Sprintf("version %d is under 1: versions of the master secret start at 1", version), nil)
	case version == current:
		return VersionUsage{}, errs.NewInvalidInputError(op, "version", fmt.Sprintf("version %d is the current version of the master secret: rotate to another version first", version), nil)
	}
	usage, err := i.VersionUsage(ctx, version)
	if err != nil {
		return usage, fmt.Errorf("%s: %w", op, err)
	}
	if sealed := usage.sealedCount(); sealed > 0 {
		return usage, errs.NewInvalidInputError(op, "version", fmt.Sprintf(
			"%d values are still sealed under version %d of the master secret (%s): run Instance.Reseal to move them first",
			sealed, version, usage.describeSealed()), nil)
	}
	if left := usage.describeDroppable(); left != "" && !opts.Drop {
		return usage, errs.NewInvalidInputError(op, "version", fmt.Sprintf(
			"version %d of the master secret still has %s: wait for them to expire, or set RetireOptions.Drop to drop them",
			version, left), nil)
	}

	stoppedAt, err := i.retire(ctx, version, opts.Drop)
	if err != nil {
		err = fmt.Errorf("%s: %s stopped the retirement: %w", op, stoppedAt, err)
	}
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), secretRecordTimeout)
	defer cancel()
	i.recordRetirement(recordCtx, usage, opts.Drop, stoppedAt, err)
	return usage, err
}

// retire drops what depends on version when drop is set, then marks the
// version retired, as RetireVersion describes. When a step returns an
// error, it stops, and returns the name of the step's owner, as the error
// names it, with the error.
func (i *Instance) retire(ctx context.Context, version int, drop bool) (string, error) {
	if drop {
		if err := i.endSessions(ctx, version); err != nil {
			return "the session manager", err
		}
		if err := i.Auth.Store.DeleteTokensWithKeyVersion(ctx, version); err != nil {
			return "the store", err
		}
		if err := i.Auth.Store.DeleteVerificationCodesWithKeyVersion(ctx, version); err != nil {
			return "the store", err
		}
		for _, p := range i.plugins {
			if hasher, ok := p.(core.HashedValuesPlugin); ok {
				if err := hasher.DropHashed(ctx, version); err != nil {
					return fmt.Sprintf("plugin %q", p.Meta().Name), err
				}
			}
		}
	}
	if i.skipSecretVersions {
		return "", nil
	}
	// Boot and each rotation recorded the versions this instance holds, with
	// their fingerprints. A version without a row is one it doesn't hold, or
	// one whose write failed, which gets its fingerprint at the next start.
	if _, err := i.Auth.Store.RecordSecretVersions(ctx, map[int]string{version: ""}); err != nil {
		return "the store", err
	}
	if err := i.Auth.Store.MarkSecretVersionRetired(ctx, version); err != nil {
		return "the store", err
	}
	return "", nil
}

// endSessions ends, through the session manager, each session made under
// version that can still be used, a page of IDs at a time.
func (i *Instance) endSessions(ctx context.Context, version int) error {
	after := ""
	for {
		ids, err := i.Auth.Store.ListSessionIDsWithKeyVersion(ctx, version, after, retireSessionPage)
		if err != nil || len(ids) == 0 {
			return err
		}
		for _, id := range ids {
			if err := i.Auth.SessionManager.Revoke(ctx, id, RevokeReasonKeyVersionRetired); err != nil && !errs.IsNotFound(err) {
				return err // NotFound: the session was deleted since the page was read
			}
		}
		after = ids[len(ids)-1]
	}
}

// recordRetirement logs a retirement's counts and records its audit event,
// as RetireVersion describes.
func (i *Instance) recordRetirement(ctx context.Context, usage VersionUsage, drop bool, stoppedAt string, err error) {
	tel := i.Auth.Telemetry.Named("crypto")
	sessions, tokens, codes := usage.rowCount(models.SessionTable), usage.rowCount(models.TokenTable), usage.rowCount(models.VerificationCodeTable)
	hashes := usage.hashedCount()
	fields := behemoth.M{
		"version": usage.Version, "current": usage.Current, "drop": drop, "marked": err == nil && !i.skipSecretVersions,
		"sessions": sessions, "tokens": tokens, "codes": codes, "hashes": hashes,
	}
	if err != nil {
		fields["stoppedAt"] = stoppedAt
		tel.Logger.Error(ctx, "the retirement of a version of the master secret stopped on an error; running it again is safe",
			telemetry.ErrorFields(err, fields))
	} else {
		tel.Logger.Info(ctx, "a version of the master secret was retired; it can be removed from the secret source", fields)
	}
	event := telemetry.AuditEvent{
		Type: telemetry.AuditSecretRetired,
		Metadata: behemoth.M{
			"version": usage.Version, "current_version": usage.Current, "drop": drop, "marked": fields["marked"],
			"sessions": sessions, "tokens": tokens, "codes": codes, "hashes": hashes,
		},
	}
	if err != nil {
		event.Outcome = telemetry.OutcomeFailure
		event.Metadata["stopped_at"] = stoppedAt
		event.Metadata["cause"] = errors.Unwrap(err).Error()
	}
	_ = tel.RecordAudit(ctx, event) // a failed record is reported by RecordAudit
}

// sealedCount returns the number of values sealed under the version, over
// every owner.
func (u VersionUsage) sealedCount() int {
	n := 0
	for _, c := range u.Sealed {
		n += c.Count
	}
	return n
}

// hashedCount returns the number of hashes made under the version, over
// every plugin and column.
func (u VersionUsage) hashedCount() int {
	n := 0
	for _, c := range u.Hashed {
		n += c.Count
	}
	return n
}

// rowCount returns the count of Rows for table, or 0 without one.
func (u VersionUsage) rowCount(table string) int {
	for _, r := range u.Rows {
		if r.Table == table {
			return r.Count
		}
	}
	return 0
}

// describeSealed names the owners that have values sealed under the
// version, with their counts, such as `the store: 2, plugin "twofactor": 1`.
func (u VersionUsage) describeSealed() string {
	var parts []string
	for _, c := range u.Sealed {
		if c.Count == 0 {
			continue
		}
		owner := "the store"
		if c.Owner != "" {
			owner = fmt.Sprintf("plugin %q", c.Owner)
		}
		parts = append(parts, fmt.Sprintf("%s: %d", owner, c.Count))
	}
	return strings.Join(parts, ", ")
}

// describeDroppable counts what RetireOptions.Drop would drop, such as
// "3 rows of sessions, 1 hash in accounts.password_hash", or returns ""
// when nothing is left.
func (u VersionUsage) describeDroppable() string {
	var parts []string
	for _, r := range u.Rows {
		if r.Count > 0 {
			parts = append(parts, fmt.Sprintf("%d %s of %s", r.Count, plural(r.Count, "row"), r.Table))
		}
	}
	for _, h := range u.Hashed {
		if h.Count > 0 {
			parts = append(parts, fmt.Sprintf("%d %s in %s.%s", h.Count, plural(h.Count, "hash"), h.Table, h.Column))
		}
	}
	return strings.Join(parts, ", ")
}

// plural returns word, or its plural when n isn't 1.
func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	if strings.HasSuffix(word, "sh") {
		return word + "es"
	}
	return word + "s"
}
