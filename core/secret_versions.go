package core

import (
	"context"

	"github.com/go-behemoth/behemoth/store"
)

// SealedValuesPlugin is a plugin that keeps values sealed with Store.Seal.
// A value sealed under a version of the master secret opens only while the
// key manager holds that version, so before a version leaves, each owner
// moves its values to the current version. The store moves its own (the
// accounts' OAuth tokens, Store.Reseal), and each plugin moves those it
// sealed. Boot builds the store so that Seal refuses a purpose that no
// plugin lists.
type SealedValuesPlugin interface {
	// SealPurposes lists the purposes of the values the plugin seals
	// (store.SealBinding.Purpose). Each starts with the plugin's name and a
	// dot, such as "twofactor.totp_secret", and no other plugin lists it.
	// Boot refuses to start otherwise.
	SealPurposes() []string
	// Reseal moves the plugin's values sealed under version to the current
	// version. A plugin calls Store.ResealColumn for each column that holds
	// them, and returns the sum of the reports. With opts.DryRun it only
	// counts the values. It is called after Init, and runs again safely,
	// also in two processes at once.
	Reseal(ctx context.Context, version int, opts store.ResealOptions) (store.ResealReport, error)
}

// HashedValuesPlugin is a plugin that keeps hashes made with the key of a
// version of the master secret, such as recovery codes or password hashes.
// A new hash needs the value, which only the user holds, so Behemoth can
// count them and drop them, but not move them to the current version. A
// user whose hash was dropped sets the value again, through a password
// reset for example.
type HashedValuesPlugin interface {
	// CountHashed counts the plugin's hashes made under version, one
	// VersionCount per column that holds them. It is called after Init.
	CountHashed(ctx context.Context, version int) ([]store.VersionCount, error)
	// DropHashed removes the plugin's hashes made under version, and what
	// can't be used without them. It is called after Init.
	DropHashed(ctx context.Context, version int) error
}
