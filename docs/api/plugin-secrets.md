# Keep secrets in a plugin

A plugin that stores a secret either seals it or hashes it with a key, and both depend on a version of the master secret. This page shows how to store each, and the two interfaces your plugin implements so that its values can move to the current version, or be dropped, when an operator retires a version. [Retire a version](secrets.md#retire-a-version) describes the operator's side.

## Choose between sealing and hashing

Seal a value that your plugin reads back, such as a TOTP secret or a webhook's signing secret. A reseal moves a sealed value to the current version without its user.

Hash a value that your plugin only checks against what a user presents, such as a recovery code or an API key. A keyed hash can't move: only the user holds the value, so a new hash needs them. When a version retires, its hashes are counted and dropped, and their users make new values.

## Seal a value

`Store.Seal` returns the sealed form of a value, and `Store.Open` reads it back. A `store.SealBinding` says what the value is and what it belongs to:

- `Purpose`: what the value is. It starts with your plugin's name and a dot, such as `webhooks.signing_secret`.
- `Owner`: what the value belongs to, such as the id of its row or of its user. Pick an owner that never changes.

`Open` reads a value only with the binding it was sealed with, so a value copied into another row doesn't open there. Build the binding in one function, and call it wherever you seal or open:

```go
const purposeSigningSecret = "webhooks.signing_secret"

// signingBinding binds an endpoint's signing secret to the endpoint.
func signingBinding(endpointID string) store.SealBinding {
	return store.SealBinding{Purpose: purposeSigningSecret, Owner: endpointID}
}

func (p *Plugin) sealSecret(endpointID, secret string) (string, error) {
	return p.ac.Store.Seal(secret, signingBinding(endpointID))
}

func (p *Plugin) openSecret(endpointID, sealed string) (string, error) {
	return p.ac.Store.Open(sealed, signingBinding(endpointID))
}
```

In these examples, `p.ac` is the `*core.AuthContext` that your plugin's `Init` receives.

## Implement `core.SealedValuesPlugin`

A plugin that seals values implements `core.SealedValuesPlugin`. Its two methods are:

- `SealPurposes`: the purposes your plugin seals.
- `Reseal`: moves your values sealed under a version to the current version. Call `Store.ResealColumn` for each column that holds them, with the binding function you seal with, and add up the reports.

```go
var _ core.SealedValuesPlugin = (*Plugin)(nil)

func (p *Plugin) SealPurposes() []string { return []string{purposeSigningSecret} }

func (p *Plugin) Reseal(ctx context.Context, version int, opts store.ResealOptions) (store.ResealReport, error) {
	return p.ac.Store.ResealColumn(ctx, &endpointRow{}, "secret", version, opts, func(row map[string]any) store.SealBinding {
		id, _ := row["id"].(string)
		return signingBinding(id)
	})
}
```

`endpointRow` is your plugin's model of the table that holds the column. `ResealColumn` passes the binding function each row by its canonical column names. For more than one column, call `ResealColumn` for each one, and sum the reports with `ResealReport.Add`.

`engine.Boot` checks the purposes:

- It refuses to start when a purpose doesn't start with your plugin's name and a dot, or when another plugin lists it too.
- The store it builds, `Instance.Auth.Store`, refuses to seal a purpose that no plugin lists, with a configuration error. A plugin that forgets to list one fails at its first seal.

`ResealColumn` takes care of the rest:

- It reads only the values still under the version, in batches, so a run that stopped, or two runs at once, are safe.
- It writes a value only while the row still holds the value it read, so a newer write is never replaced.
- It lists a value that doesn't open in the report's `Failed`, and goes on.
- With `opts.DryRun`, it only counts. `Instance.VersionUsage` counts your values this way.

`Instance.Reseal` calls your `Reseal` after `Init`, in the order the plugins booted.

## Hash a value with a key

`ac.Crypto.Secrets` hashes a value with the key of the current version, and returns the version. Store the version in a column next to the hash, and give it back to `Verify`:

```go
func (p *Plugin) hashKey(key string) (hash string, keyVersion int, err error) {
	return p.ac.Crypto.Secrets.Hash(key)
}

func (p *Plugin) checkKey(presented string, row *apiKeyRow) (bool, error) {
	return p.ac.Crypto.Secrets.Verify(presented, row.KeyHash, row.KeyVersion)
}
```

For a version the key manager doesn't hold, `Verify` returns false and an error with the code `errs.CodeUnknownKeyVersion`: the hash can't be checked. Answer the user as for a value that doesn't match, and keep the error as the cause.

To keep a value of a user from matching in another user's row, hash the user's id with it, as the two-factor plugin does with its recovery codes.

## Implement `core.HashedValuesPlugin`

A plugin that keeps keyed hashes implements `core.HashedValuesPlugin`. Its two methods are:

- `CountHashed`: counts the hashes made under a version, one `store.VersionCount` for each column that holds them. Count only the hashes that can still be used: the two-factor plugin leaves out the recovery codes already used.
- `DropHashed`: removes the hashes made under a version, and what can't be used without them.

```go
var _ core.HashedValuesPlugin = (*Plugin)(nil)

func (p *Plugin) CountHashed(ctx context.Context, version int) ([]store.VersionCount, error) {
	n, err := p.ac.DB.Count(ctx, &apiKeyRow{}, keysUnder(version))
	if err != nil {
		return nil, err
	}
	return []store.VersionCount{{Table: "api_keys", Column: "key_hash", Count: int(n)}}, nil
}

func (p *Plugin) DropHashed(ctx context.Context, version int) error {
	return p.ac.DB.DeleteMany(ctx, &apiKeyRow{}, keysUnder(version))
}

// keysUnder selects the API keys hashed under version.
func keysUnder(version int) clause.Expression {
	return clause.Expression{Conditions: []clause.Condition{
		{Field: "key_version", Operator: clause.OpEqual, Value: version},
	}}
}
```

`Instance.VersionUsage` calls `CountHashed`. `Instance.RetireVersion` with `RetireOptions.Drop` calls `DropHashed`, after `Init`, in the order the plugins booted. Say in your plugin's docs what its users do after a drop, such as create a new API key.

## Test that your values move

For each value your plugin seals, write a test that goes through your plugin's own flows:

1. Boot with version 1 current, and create the value through your plugin, such as by adding an endpoint.
2. Boot again with versions 1 and 2, version 2 current, over the same database. Call `Instance.Reseal` for version 1, then `Instance.RetireVersion` for version 1 with `RetireOptions.Drop`, which ends the sessions made under it.
3. Boot again with version 2 alone, and use the value through your plugin, such as by signing a webhook.

Listing a purpose doesn't prove that `Reseal` moves its values. A column that `Reseal` misses fails the last step.

## What isn't counted

- A value sealed through a store you build yourself with `store.New`. That store checks no purpose, and no plugin reseals its values, so they are lost when their version retires.
- A keyed hash kept by a plugin that doesn't implement `core.HashedValuesPlugin`. `RetireVersion` doesn't wait for it, and it stops matching once its version is gone.
- A value kept in the key-value storage, which can't list its entries.
