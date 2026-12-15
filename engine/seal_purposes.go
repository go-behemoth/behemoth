package engine

import (
	"fmt"
	"strings"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/store"
)

// storeSealPrefix starts the purposes of the store's own sealed values: the
// accounts table, whose OAuth tokens they are.
const storeSealPrefix = models.AccountTable

// sealPurposes returns the purposes of the values the plugins seal
// (core.SealedValuesPlugin), in the plugins' order (order). Boot gives them
// to the store it builds (store.WithSealPurposes), whose Seal then refuses
// any other purpose. It returns a configuration error for:
//
//   - a purpose that two owners list. The store is an owner too, with
//     store.OwnSealPurposes. The purpose is part of a value's binding, so
//     two owners that shared one could each open the other's values where
//     their owners match.
//   - a purpose that doesn't start with its owner's name and a dot, or has
//     nothing after the dot. The owner's name is the plugin's name, or
//     "accounts" for the store's own.
//
// A plugin that lists one purpose twice lists it once.
func sealPurposes(plugins []core.Plugin, order []string) ([]string, error) {
	const op = "Boot"
	owners := map[string]string{} // purpose -> its owner, as add names it
	// add records the purposes of owner, a name for the error messages,
	// which start with prefix and a dot. A plugin named like the store's
	// prefix is still another owner than the store.
	add := func(owner, prefix string, purposes []string) error {
		for _, purpose := range purposes {
			if rest, ok := strings.CutPrefix(purpose, prefix+"."); !ok || rest == "" {
				return errs.NewConfigurationError(op, fmt.Sprintf(
					"%s lists the seal purpose %q, which doesn't start with %q and a name", owner, purpose, prefix+"."), nil)
			}
			if other, taken := owners[purpose]; taken && other != owner {
				return errs.NewConfigurationError(op, fmt.Sprintf(
					"%s and %s both list the seal purpose %q", other, owner, purpose), nil)
			}
			owners[purpose] = owner
		}
		return nil
	}
	if err := add("the store", storeSealPrefix, store.OwnSealPurposes()); err != nil {
		return nil, err
	}
	var listed []string
	for _, name := range order {
		sealer, ok := lookup(plugins, name).(core.SealedValuesPlugin)
		if !ok {
			continue
		}
		purposes := sealer.SealPurposes()
		if err := add(fmt.Sprintf("plugin %q", name), name, purposes); err != nil {
			return nil, err
		}
		listed = append(listed, purposes...)
	}
	return listed, nil
}
