package emailpassword

import (
	"context"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/store"
)

// A password hash is made with the pepper of a version of the master
// secret. Sign-in moves the hash of a user who signs in to the current
// version (rehash), and these methods count and drop the hashes of the
// users who haven't.
var _ core.HashedValuesPlugin = (*Plugin)(nil)

// CountHashed counts the credential accounts whose password hash was made
// under version. It finds them by the text that names the version in a
// hash (crypto.KeyVersionMarker), and returns an error when the password
// hasher doesn't provide it, since a count it can't make isn't zero.
func (p *Plugin) CountHashed(ctx context.Context, version int) ([]store.VersionCount, error) {
	const op = "emailpassword.CountHashed"
	mark, err := p.versionMark(op, version)
	if err != nil {
		return nil, err
	}
	n, err := p.authContext.Store.CountCredentialAccountsWithHash(ctx, mark)
	if err != nil {
		return nil, err
	}
	return []store.VersionCount{{Table: models.AccountTable, Column: models.AccountPasswordHash, Count: n}}, nil
}

// DropHashed deletes the credential accounts whose password hash was made
// under version. Their users can't sign in with a password, which sign-in
// answers as a wrong password, until a password reset creates the account
// again. Their sessions and other accounts stay. It returns an error when
// the password hasher doesn't name its versions, as CountHashed does.
func (p *Plugin) DropHashed(ctx context.Context, version int) error {
	const op = "emailpassword.DropHashed"
	mark, err := p.versionMark(op, version)
	if err != nil {
		return err
	}
	return p.authContext.Store.DeleteCredentialAccountsWithHash(ctx, mark)
}

// versionMark returns the text that every password hash made under version
// contains (crypto.KeyVersionMarker). It returns a configuration error
// before Init, and when the password hasher doesn't implement
// KeyVersionMarker.
func (p *Plugin) versionMark(op string, version int) (string, error) {
	if p.authContext == nil {
		return "", errs.NewConfigurationError(op, "the plugin is not initialized: call it on a booted instance", nil)
	}
	marker, ok := p.authContext.Crypto.Passwords.(crypto.KeyVersionMarker)
	if !ok {
		return "", errs.NewConfigurationError(op, "the password hasher doesn't name the key version of its hashes (crypto.KeyVersionMarker), so they can't be counted or dropped by version", nil)
	}
	return marker.KeyVersionMark(version), nil
}
