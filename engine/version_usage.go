package engine

import (
	"context"
	"fmt"
	"slices"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/store"
)

// VersionUsage counts what depends on a version of the master secret.
// Instance.VersionUsage returns it. Under ADR-0016, a version retires only
// when Sealed counts nothing, since a sealed value can't be opened without
// its version. Hashed and Rows count what retiring drops instead.
type VersionUsage struct {
	// Version is the version counted.
	Version int
	// Current is the current version of the master secret when the count
	// began.
	Current int
	// Held reports whether the key manager held Version when the count
	// began. The values sealed under a version it doesn't hold can't be
	// resealed.
	Held bool
	// Sealed counts the values sealed under Version, one OwnerCount for
	// each owner that seals values, even when it counts none: first the
	// store, then each plugin that implements core.SealedValuesPlugin, in
	// the order the plugins booted.
	Sealed []OwnerCount
	// Hashed counts the hashes made under Version, as each plugin that
	// implements core.HashedValuesPlugin returns them from CountHashed, in
	// the order the plugins booted.
	Hashed []HashedCount
	// Rows counts the sessions, tokens, and one-time codes made under
	// Version that can still be used (Store.CountKeyVersionRows), in that
	// order.
	Rows []store.KeyVersionRows
}

// OwnerCount counts the values of one owner.
type OwnerCount struct {
	// Owner is the name of the plugin that keeps the values, or empty for
	// the store's own.
	Owner string
	// Count is the number of values.
	Count int
}

// HashedCount counts the hashes of one column, made under a version of the
// master secret.
type HashedCount struct {
	// Owner is the name of the plugin that keeps the hashes.
	Owner string
	store.VersionCount
}

// VersionUsage counts what depends on version of the master secret:
//
//   - the values sealed under it, each owner's through a dry run of its
//     reseal
//   - the hashes made under it, through each plugin's CountHashed
//   - the sessions, tokens, and one-time codes made under it that can still
//     be used, with the time the last one expires
//
// A token kind that a plugin keeps in the key-value storage isn't counted.
//
// It counts any version from 1, including the current one and one the key
// manager doesn't hold, such as a version whose secret was removed, since a
// dry run opens no value. A version under 1 is a validation error.
//
// Each count is a separate read, so a value sealed, moved, or dropped while
// VersionUsage runs may be counted or not. An owner's error stops the
// count, and VersionUsage returns it with the owner's name and no counts.
// It changes nothing, and logs and records nothing.
//
// See ADR-0016 for the rest of retiring a version.
func (i *Instance) VersionUsage(ctx context.Context, version int) (VersionUsage, error) {
	const op = "Instance.VersionUsage"
	if version < 1 {
		return VersionUsage{}, errs.NewInvalidInputError(op, "version", fmt.Sprintf("version %d is under 1: versions of the master secret start at 1", version), nil)
	}
	keys := i.Auth.Crypto.Keys
	usage := VersionUsage{Version: version, Current: keys.CurrentVersion(), Held: slices.Contains(keys.Versions(), version)}
	if owner, err := i.countUsage(ctx, &usage); err != nil {
		return VersionUsage{}, fmt.Errorf("%s: %s couldn't count: %w", op, owner, err)
	}
	return usage, nil
}

// countUsage fills the counts of usage, as VersionUsage describes. When an
// owner returns an error, it stops, and returns the owner's name, as the
// error names it, with the error.
func (i *Instance) countUsage(ctx context.Context, usage *VersionUsage) (string, error) {
	dryRun := store.ResealOptions{DryRun: true}
	rows, err := i.Auth.Store.CountKeyVersionRows(ctx, usage.Version)
	if err != nil {
		return "the store", err
	}
	usage.Rows = rows
	own, err := i.Auth.Store.Reseal(ctx, usage.Version, dryRun)
	if err != nil {
		return "the store", err
	}
	usage.Sealed = append(usage.Sealed, OwnerCount{Count: own.Left})
	for _, p := range i.plugins {
		name := p.Meta().Name
		if sealer, ok := p.(core.SealedValuesPlugin); ok {
			report, err := sealer.Reseal(ctx, usage.Version, dryRun)
			if err != nil {
				return fmt.Sprintf("plugin %q", name), err
			}
			usage.Sealed = append(usage.Sealed, OwnerCount{Owner: name, Count: report.Left})
		}
		if hasher, ok := p.(core.HashedValuesPlugin); ok {
			counts, err := hasher.CountHashed(ctx, usage.Version)
			if err != nil {
				return fmt.Sprintf("plugin %q", name), err
			}
			for _, c := range counts {
				usage.Hashed = append(usage.Hashed, HashedCount{Owner: name, VersionCount: c})
			}
		}
	}
	return "", nil
}
