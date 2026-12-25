# 0016. Retire a version of the master secret

- **Status:** Proposed
- **Date:** 2026-12-14
- **Affects:** `store` (`ResealColumn`, a purpose check in `Seal`), `core` (two optional plugin interfaces), `engine` (`Instance.Reseal`, `VersionUsage` and `RetireVersion`, checks in `Boot`, `PrepareConfig.SkipSecretVersions`), `models` (a `secret_versions` table), `crypto` (`KeyManager.OnRotation`, `NeedsRehash`, and `KeyVersionMarker`), `storage/adapters` (escaped match operators, and `MissingTable`), `plugins/emailpassword` (a rehash at sign-in), `plugins/twofactor`, and `plugins/oauth`

## Context and problem

Behemoth derives its keys from the versions of the master secret (`crypto/key_manager.go`). New values use the current version. The older versions stay loaded, so that older values still verify or open. A rotation adds a version, then makes it current ([ADR-0015](0015-reading-secrets-from-files-or-the-environment.md)).

Stored values depend on a version in three ways:

- Sealed with `Store.Seal`, as `v<version>:` followed by the ciphertext. The store seals an account's three provider tokens, the `twofactor` plugin a TOTP secret in `secret` or `pending_secret`, and the `oauth` plugin a PKCE verifier in the state token of a started sign-in, which lives for `StateTTL`, 10 minutes by default. Behemoth holds the keys, so it can open such a value and seal it again under the current version. The binding isn't stored with the value: the code that opens it builds the binding again from the row it read (`accountBinding`, `secretBinding`).
- Hashed with a version's key, with the version in a `key_version` column: sessions, tokens, one-time codes, and recovery codes. A new hash needs the raw value, which only the user holds. A session moves to the current version when it is used (`auth/session.go`). Tokens and codes keep their version until they expire, and a recovery code until it is used or replaced.
- A password hash, which names its version in its parameters (`kv=<version>`) because the pepper comes from that version. `NeedsRehash` reports a hash under an older version, but sign-in doesn't call it, so a password keeps its version until the user sets a new one.

Tokens signed with a version's keys, such as session tokens, aren't stored. A process that no longer holds the version rejects them.

A version leaves when a process starts without it in its source, or through `RemoveVersion`. What depends on it then fails. TOTP codes, recovery codes, and the passwords under it stop verifying, and so do its sessions, tokens, and codes. Stored provider tokens no longer open. Sign-in returns the key manager's error for a password whose version is gone. Nothing checks for this at a start, and the API guide asks to keep every version (`docs/api/secrets.md`, *Keep every version*).

A routine retirement, such as one that a policy on key lifetimes asks for, can wait for values to move. A compromised version can't wait: whoever holds it can sign tokens that each replica accepts for as long as that replica holds the version.

The `Database` contract has what a sweep needs. `UpdateOne` checks its condition again in the write itself, and returns NotFound when the condition no longer holds (`storage.go`). `clause.OpStartsWith` selects sealed values by version on every adapter. The adapters don't escape the value of a match operator (`OpStartsWith`, `OpContains`, `OpEndsWith`). A SQL `LIKE` reads a `%` or `_` in it as a wildcard (and a `[` on SQL Server), and MongoDB reads the whole value as a regular expression. `v<version>:` holds none of these characters.

## Decision drivers

In priority order:

1. No count, log line, audit event, or error holds a secret, a plaintext, or a sealed value.
2. Retiring a version loses no value that Behemoth can move to the current version.
3. A sweep that races a flow or another replica can leave a value under the old version, and never leaves a wrong one.
4. A value that can't move is dropped only when the operator asks, after a count of what will go.
5. A start without a version that values still depend on fails, and names the version.
6. Each owner changes its own values: core its tables, and each plugin its own.
7. A start scans no table.

## Options considered

### How sealed values move to the current version

- *Keep every version.* Nothing moves, and the source gains a version at each rotation. A compromised version can't leave without losing what it sealed.
- *Move a value when a flow reads it.* A value nobody reads, such as the TOTP secret of a user who stays away, never moves. Each read path gains a write.
- *One sweep in the engine, over the columns that each table declares in the schema.* A `Seal` field on `schema.Column` would name the binding's purpose and the column that holds its owner. One implementation covers every plugin. The engine would write rows in plugin tables, which nothing does today. The purpose would be written twice, in the declaration and in the call that seals. A value in a JSON field, or bound to an owner in another row, can't be declared.
- *A sweep that each owner runs over its own values,* through an optional plugin interface. The store's helper does the batches and the guarded writes, and the plugin passes the function it builds its bindings with.

### Which stores check the purpose of a seal

- *None.* A plugin that seals without implementing `SealedValuesPlugin` is caught only by a reseal test, if its author writes one.
- *A store given the list of purposes.* `Boot` gives one to the store it builds. A store built by hand checks nothing.
- *Every store that has an encryptor.* Tests and applications that build a store list their purposes through an option. An application can still list a purpose that no plugin reseals.
- *A store per plugin, checked against that plugin's list.* The plugins share one `AuthContext` at runtime, so each would need its own.

### Where the work runs

- *In the background after each rotation.* Every replica would start the same sweep, at a time the application doesn't choose.
- *Methods on `engine.Instance`,* which the application calls from a job, as it calls `Store.Purge`.
- *A `behemoth secret` command.* The launcher can't build the key manager and the database until the service has its configuration file.

### What stops a version from leaving too early

- *Nothing, as today.*
- *Count at `Boot` the values under versions the source lacks.* Every start of every replica scans each table that holds a version. Finding a version that nobody listed takes a "none of these versions" match.
- *A list of retired versions in the configuration, and a check that the source holds every version below the highest one.* A missing version above the highest one held goes unnoticed, such as the new version of a rotation that was rolled back by reverting both of its changes. A version is retired once the operator writes it in the list, whether or not values still depend on it. A number that was never a version has to be listed too, and the list grows with each retirement and stays in every replica's configuration.
- *A table of versions.* Behemoth records each version a process holds, and retiring a version marks it. `Boot` refuses to start when a recorded version that isn't retired is missing.

### A version that starts with a different secret

A running key manager refuses an update that gives a version it holds another secret. A process that starts with that secret has nothing to compare it with. It refuses the credentials made under the recorded secret and can't open the values sealed under it. What it writes carries the same version, so once the recorded secret is back, those values are unusable instead.

- *Leave it to operations.* The API guide says never to do it. Editing a secret in place, or starting over a copy of another deployment's database, looks to the application like wrong passwords and expired sessions.
- *Store a fingerprint of each version, and log a warning when it differs.* The process goes on writing values under the wrong secret while the line waits to be read.
- *Store a fingerprint, and refuse to start when it differs.* The mistake stops the start that makes it. In a rolling deployment, the replicas that run keep serving.

### Whether the table can be turned off

- *Always on.* Every deployment gets the table and its migration, including one that never retires a version.
- *Optional, on by default.* Turning it off is a relaxed setting, which `Boot` warns about at each start.
- *Optional, off by default.* The deployments that retire versions are the ones the check protects, and each would have to turn it on.
- *Optional, with the list of retired versions checked in its place when it is off.* Two checks to document and test, and the list's mark is whatever the operator writes.

### Values that only their user can move

Once sign-in rehashes, a password moves when its user signs in. A user who stays away keeps a password hash and recovery codes under the old version for good.

- *Wait until none remain.* A version that one absent user depends on never retires.
- *Keep the retired version's pepper and its key for keyed hashes,* sealed under the current version. No user loses a credential. Part of the version stays, and when the version is compromised, those keys are too.
- *Drop them when the operator asks,* after a count. Those users set a new password through the reset flow, and generate new recovery codes.

### A compromised version

- *A procedure and tools of its own.* Most of its steps would exist twice.
- *The same calls as a routine retirement, with no wait.*

## Decision

Chosen - each owner moves or drops its own values, through two optional plugin interfaces and a helper in the store. Three methods on `engine.Instance` reseal, count, and retire. A table, `secret_versions`, records the versions, and `Boot` refuses to start without one that isn't retired. The table is on by default, and an application can turn it off. Sign-in rehashes a password made under any version but the current one. A compromised version goes through the same calls, with no wait.

```go
package core

// SealedValuesPlugin is a plugin that keeps values sealed with Store.Seal.
type SealedValuesPlugin interface {
	// SealPurposes lists the purposes of the values the plugin seals.
	SealPurposes() []string
	// Reseal moves the plugin's values sealed under version to the current
	// version. With opts.DryRun it only counts them.
	Reseal(ctx context.Context, version int, opts store.ResealOptions) (store.ResealReport, error)
}

// HashedValuesPlugin is a plugin that keeps hashes made with a version's
// key, such as recovery codes. A new hash needs the value, which only the
// user holds, so Behemoth can count and drop them but not move them.
type HashedValuesPlugin interface {
	// CountHashed counts the plugin's hashes made under version.
	CountHashed(ctx context.Context, version int) ([]store.VersionCount, error)
	// DropHashed removes them.
	DropHashed(ctx context.Context, version int) error
}
```

```go
package crypto

type KeyManager interface {
	// ... the methods it has, and:

	// OnRotation registers fn, which the manager calls after each rotation
	// it applies, with the versions the rotation added and the current
	// version.
	OnRotation(fn func(added []int, current int))
}

// KeyVersionMarker is a PasswordHasher whose hashes name their key version
// in a fixed piece of text, such as ",kv=1$" for Argon2idHasher.
type KeyVersionMarker interface {
	KeyVersionMark(version int) string
}
```

```go
package store

// ResealColumn moves the values of column sealed under version to the
// current version. binding builds each value's binding from its row.
func (s *Store) ResealColumn(ctx context.Context, model behemoth.Model, column string, version int,
	opts ResealOptions, binding func(row map[string]any) SealBinding) (ResealReport, error)
```

```go
package engine

func (i *Instance) Reseal(ctx context.Context, version int, opts store.ResealOptions) (store.ResealReport, error)
func (i *Instance) VersionUsage(ctx context.Context, version int) (VersionUsage, error)
func (i *Instance) RetireVersion(ctx context.Context, version int, opts RetireOptions) (VersionUsage, error)
```

Each owner handles its own values:

- The store reseals the accounts' provider tokens, and counts and drops the sessions, tokens, and one-time codes.
- `twofactor` reseals `secret` and `pending_secret`, and counts and drops the recovery codes that aren't used.
- `emailpassword` counts and drops the password hashes through two store methods, since the hashes are in the store's `accounts` table. The methods select the credential accounts with `OpContains` on the text that names the version in a hash. The hasher returns that text through `crypto.KeyVersionMarker`: `,kv=<version>$` for Argon2id. With a hasher that doesn't implement it, both calls return a configuration error, since a count of 0 would let the version retire with hashes still under it. The adapters escape the value first: MongoDB would read the `$` as the end of the string, find no hash, and let the version retire. Dropping a hash removes the credential account, since sign-in returns an error for a hash whose version is gone. Without the account, sign-in answers that user as it answers a wrong password, and the reset flow creates the account again with the new password.
- `oauth` lists the PKCE verifier's purpose, and moves nothing. The verifier lives in a state token, which the store counts and drops with the other tokens.

After a match, sign-in hashes the password again when `NeedsRehash` reports it, so the hashes of active users move on their own:

- `NeedsRehash` reports a hash made under any version but the current one. Checking for a lower version only, as it does today, would leave the hashes made under the higher version in place after a rollback.
- The write is guarded by the old hash, so a password set during the sign-in stays.
- Sessions stay as they are and no notice goes out, because the password hasn't changed.
- A rehash that fails, on a busy hasher or a failed write, is logged at Warn, and the sign-in goes on, since the password matched.

`ResealColumn`:

- Selects the rows whose column starts with `v<version>:` and whose primary key comes after a cursor, in batches of `opts.BatchSize` (500 by default). It stops after a short batch.
- Opens each value with the binding the plugin builds from the row, and seals it under the current version.
- Writes it with `UpdateOne`, guarded by the primary key and the old sealed value. NotFound means the row changed during the sweep, and the value is skipped.
- Records a value that doesn't open by its table, primary key, and column, and goes on.
- Counts the values left under the version once it ends.
- Writes past the store's data hooks, and leaves `updated_at` alone, since the value means the same thing.

`Instance.Reseal` refuses a version that is current, or that the key manager doesn't hold. It runs the store's reseal, then each plugin's, and logs one Info line and records one audit event, `crypto.secret.resealed`, with the counts. Running it again, or from two processes at once, is safe.

`Instance.VersionUsage` counts what still depends on the version, by owner:

- Sealed values, through each owner's `Reseal` with `DryRun`. Each owner gets an entry, even with nothing left. The store's entry comes first and has an empty owner name, since any name could also be a plugin's.
- Hashes, through each `CountHashed`, one entry per column with the plugin's name.
- Sessions, tokens, and one-time codes that can still be used, with the time the last one expires.

It counts any version from 1, the current one and one the key manager doesn't hold included, and reports whether the key manager holds it. A dry run opens no value, so the operator can see what depends on a version whose secret is lost. An owner's error returns no counts, since counts up to the error would read as a complete answer. It changes nothing, so it logs nothing and records no audit event.

`Instance.RetireVersion`:

- Refuses a version that is current, or that sealed values still depend on. A version the key manager doesn't hold retires once nothing sealed depends on it, so a version removed from the source too early can still be retired.
- Refuses while anything else depends on the version, unless `opts.Drop` is set. With it, the engine ends the sessions through the session manager, with the reason `key_version_retired`, so that its cache drops them too, and removes the tokens and codes. Then each plugin's `DropHashed` runs. The drops select by version, so they also take a row made after the count. The first error stops the run before the mark, and running it again finishes.
- Marks the version retired in `secret_versions`, recording a row for it first when it has none, and records an audit event, `crypto.secret.retired`, with the counts. A refusal or a failed count records nothing, since nothing changed.
- Returns the counts of `VersionUsage` taken before the drops, also with a refusal, so the caller sees what blocked the version or what was dropped.
- Leaves the key manager alone. The operator then removes the version from the source, and each replica drops it at its next start.

`secret_versions` has a row per version: `version`, `fingerprint`, `recorded_at`, and `retired_at`, which stays null until the version retires. The fingerprint is `hex(SHA-256(key))`, where the key is derived from the version's secret for the purpose `secret_fingerprint`, which nothing else uses. It is null in a row written by a process that didn't hold the version, as `RetireVersion` can write one, and the next start that holds the version fills it in. Versions are numbered from 1. The key manager refuses a version under 1, at the first load and in an update, since the store refuses one in `secret_versions` and in `ResealColumn`.

- `Boot` records each version the key manager holds. The key manager tells the engine about each rotation it applies through `KeyManager.OnRotation`, and the engine then records every version the key manager holds, the added ones among them, so that a version whose earlier write failed gets its row too. A failed write is logged at Error, and the rotation stays in place. A row that another replica wrote first stays as it is.
- `Boot` fails with a configuration error when the table is missing. The error says to apply the migration that creates it, or to set `SkipSecretVersions`. A start that went on without the table would record nothing, and a later start would have nothing to check against. Every SQL adapter reports a missing table as `undefined_table`. The GORM and bun adapters run over the application's connection, whatever its driver, so they recognize one through `adapters.MissingTable`: by the SQLSTATE, by SQL Server's error number, or by the engine's text. MongoDB creates a collection at its first write, so it has no missing table.
- `Boot` refuses to start when a recorded version that isn't retired is missing from the source. The error names every such version, and says to restore it and retire it before removing it, or to list it in `BootConfig.AllowMissingSecretVersions`. The check runs before `Boot` records anything, so a refused start writes nothing.
- `Boot` refuses to start when the fingerprint of a version it holds differs from the recorded one, whether or not the version is retired. The error names every such version, and says to put the recorded secret back and to give a new secret a new version. `AllowMissingSecretVersions` doesn't let such a version through. When its secret is lost, or belongs to another deployment, the version leaves the source, and then the list applies to it.
- `Boot` compares the fingerprints again after it records its versions. When two processes start for the first time with different secrets under one version, the one that records second is refused.
- After a rotation, a version that another process recorded with a different secret gets an Error line. The rotation is in place by then, and the process keeps the secret until it restarts. Since a rotation adds a version before it makes it current, the line comes before new values depend on the version.
- `BootConfig.AllowMissingSecretVersions` lists versions that `Boot` may start without, such as one whose secret is lost, so that an instance can start and `RetireVersion` can retire the version. Every other version stays checked. `Boot` logs a Warn line at every start while the list isn't empty, with the listed versions and those missing at that start, and refuses a version under 1. With `SkipSecretVersions` set, the list changes nothing.
- `BootConfig.CheckOnly` makes the check and records nothing, so that a command can try a secret before a deployment. A version recorded there would have to stay in the source, although no value was ever made under it.
- A retired version that becomes current again loses its mark, with a Warn line, because new values depend on it.

`PrepareConfig.SkipSecretVersions` turns the table off. It is false by default. With it set:

- `Prepare` declares no `secret_versions` table, so migrations create none.
- `Boot` records no version, registers no function with `OnRotation`, and checks nothing at start. Each start logs a Warn line, and `docs/internal/security/relaxed_settings.md` lists the setting.
- `RetireVersion` still counts, refuses, and drops, then records its audit event without a mark.
- Nothing checks in the table's place.

`Store.Seal` refuses a purpose that neither the store nor a plugin lists, so a plugin that forgets to list one fails at its first seal. The store gets the list through an option, and `Boot` always passes one: the store's own purposes and each plugin's `SealPurposes`. A store built without the option, such as one in a test, seals any purpose, as it does now.

When `Boot` collects the purposes, it refuses:

- A purpose that two owners list. The purpose is part of the binding, so two owners sharing one could each open the other's values where the owners match. The store is an owner apart from every plugin, so a plugin named `accounts` can't list one of the store's purposes.
- A purpose that doesn't start with its owner's name and a dot: the plugin's name, or `accounts` for the store's own (`accounts.<column>`). `twofactor.totp_secret` and `oauth.pkce_verifier` already follow this.

With the second rule, two owners can share a purpose only when a plugin is named `accounts`, or when one plugin's name and a dot start another's, such as `vault` and `vault.box`. The first rule catches those.

## Rationale

The store reseals what it seals, and each plugin reseals what it seals, so no component writes rows in another one's table (driver 6). A plugin builds each binding with the function it seals and opens with, so the purpose can't differ between a declaration and the code. A sweep over schema declarations would have written into plugin tables, and it couldn't describe a value in a JSON field or an owner in another row.

The helper keeps the batches and the guarded write in one place. If each plugin wrote its own, one write without the guard could put an old TOTP secret back over one the user had just set up again, and lock them out of the second step. With the guard, `UpdateOne` is a compare-and-swap on every adapter. A reseal keeps the plaintext and the binding, so a race can at worst leave a value under the old version, and the count at the end shows it (driver 3).

Methods on `Instance` let the application choose when the load lands, and which process carries it, as with `Store.Purge`. A background sweep would start on every replica. A command can come once the service's configuration file can build the key manager and the database.

The table costs a read and a few writes at each start (driver 7). Counting at `Boot` would scan every table that holds a version, at every start of every replica. A list in the configuration misses a version removed above the highest one held. The table catches it, because it records every version a process held (driver 5). Its mark also means something: only `RetireVersion` writes it, after it finds no sealed value left, where a list holds whatever the operator typed.

The fingerprint is in this table because the table already has a row per version, so no deployment needs a second migration for it. A warning would leave the process running, and values made with two secrets under one number can't be told apart afterwards, so `Boot` refuses the start. The check covers retired versions too, so that a number names one secret for good. An external JWT key is published under its version, and a number used again would give a second key the same `kid`.

An attacker who reads the database can test a guessed secret against the fingerprint. The hash of their own session token already allows that, and the 32-byte minimum is what protects a secret from guessing. The fingerprint comes from `GetByVersion`, so a `KeyManager` needs no new method.

`OnRotation` is a method of `KeyManager`, not an optional interface. A key manager that left an optional one out would leave `secret_versions` behind without a word, and the check at `Boot` would miss a version added while the process ran. Every key manager has versions that can change, so reporting the change belongs with `Versions` and `CurrentVersion`. `crypto.New` always builds the key manager that `Boot` uses, so the method costs an application's code nothing beyond a test fake's empty method.

`RetireVersion` runs on a booted instance, and the check is in `Boot`, so a version already removed from the source can't be retired without being put back. A version whose secret is lost can't be put back, and before `AllowMissingSecretVersions` the only start left was `SkipSecretVersions`, which drops the check for every version, or a hand edit of the table. The list names the versions it lets through, so the check stays on for the others, and its Warn line keeps the exception visible until the version retires. It is in `BootConfig` because it is about a start, and migration tooling never needs it.

The setting is in `PrepareConfig` because `Prepare` declares the tables, and migration tooling runs it without a `BootConfig`. A deployment that never retires a version can skip the table and its migration. The table is on by default because the deployments that retire versions are the ones it protects, and turning it off follows the other relaxed settings, with a Warn line at each start. The list of retired versions doesn't take its place when it is off: it would add a second check without the table's guarantee.

Waiting for absent users can last forever. Keeping a retired version's pepper keeps part of the version, and doesn't help when the version is compromised. Dropping costs those users a password reset and their unused recovery codes, and the count states the number before anything goes (driver 4).

Without the rehash, no password hash ever leaves the version it was made under, and every retirement would cost a reset to every user who set a password before the rotation.

The count of password hashes could instead read every credential account and parse its `kv`. Escaping keeps it one query on each adapter, and makes the match operators match their value literally for every caller. The hasher names the text to match, because the format of a hash is its own. Text written into the plugin would match no hash made by another hasher, and the count of 0 would let the version retire.

A compromised version needs the same steps as a routine retirement, without the wait, so it gets no calls of its own.

Every plugin runs under `Boot`, so checking the store that `Boot` builds covers each plugin, and an application that seals through `Instance.Auth.Store`. Checking every store would add setup to each test and application that builds one, and an application could still list a purpose that no plugin reseals. A store per plugin would also catch a plugin that seals another one's purpose, but it needs an `AuthContext` per plugin. The check on owners' names at `Boot` gives most of that.

## Consequences

- **Gains:**
  - A version can retire without losing a TOTP secret or a provider token.
  - A start without a version that values still depend on fails and names the version, before any user meets the loss.
  - A start with a different secret under a recorded version fails before it writes a value that the other replicas can't read.
  - Each owner moves its own values, and the guarded write lives in one helper.
  - A compromised version leaves through calls that routine retirements have already exercised.
  - Sign-in moves passwords to the current version, and to current hash parameters that are stronger than the stored ones.
- **Costs and risks:**
  - Core gets a new table, and every deployment that keeps it a migration. The migration has to be applied before the version that has the table starts, since `Boot` fails without it. A test or an application that creates its tables by hand has to create this one too, or set `SkipSecretVersions`.
  - The key manager refuses a version under 1, so a `crypto.StaticSecretSource` with version 0 or a negative one fails `crypto.New`.
  - Dropping costs absent users their password and their unused recovery codes. Until they reset the password, sign-in answers them as it answers a wrong one, so the application has to tell them.
  - Nothing counts signed tokens, since they aren't stored. The operator waits out their lifetime.
  - A session whose revoked copy the session cache doesn't take stops `RetireVersion` under the default `CacheFailureMode`, with its row revoked. The next run doesn't list the session, so the cached copy stays usable until its cache entry expires or the version leaves the source.
  - `VersionUsage` doesn't count the tokens of a kind kept in the key-value storage, which can't list its entries, and `RetireVersion` neither waits for them nor drops them. Each such token has a TTL, so the operator waits out the longest.
  - The count misses a plugin that keeps keyed hashes without implementing `HashedValuesPlugin`. The purpose check covers sealed values only.
  - A password hasher without `KeyVersionMarker` can't count its hashes, so `VersionUsage` and `RetireVersion` return its error. Every hasher Behemoth builds today is `Argon2idHasher`, which implements it.
  - Listing a purpose doesn't prove that the plugin reseals it. A test in each plugin covers that: it seals a value through the plugin's flow, runs `Reseal`, removes the old version, and uses the value through the plugin again.
  - An application that generates a random secret at each start fails its second start on the same database. A deployment that runs on a copy of another one's database fails to start while its secrets have the same numbers.
  - `Boot` trusts the first secret it records for a version. A secret that changed before that goes unnoticed.
  - A process refused after it recorded its versions, because another one started for the first time at the same moment, can leave rows for versions that only it held. Each has to retire like any other version.
  - When a rotation adds a version and the version leaves before any write to `secret_versions` succeeds, the check at `Boot` misses it.
  - `crypto.KeyManager` gains a method, `OnRotation`, so a `KeyManager` of an application's own, such as a test fake, has to implement it.
  - With `SkipSecretVersions`, a start without a version that values depend on, or with a different secret under its number, goes unnoticed, as before this record. Turning the table on later records only the versions held from then on.
  - A version whose secret is lost can't retire while sealed values depend on it: `Reseal` can't open them, and `RetireVersion` refuses. `Boot` then refuses every start until the version is restored or listed in `AllowMissingSecretVersions`. Listed, it still can't retire, so it stays in the list. Dropping such values needs a decision of its own, since dropping a TOTP secret takes away that user's second factor. A later record makes it.
  - While a replica still has the version as current, it can write values under it after the count. The guide says to retire a version only once the rotation has reached every replica.
  - Each sweep scans every table that holds sealed values. The sealed columns have no index.
  - A compromised version stays loaded until the reseal and the retirement end and every replica has restarted. Until then, whoever holds it can sign tokens that the replicas accept.
  - `Store.Seal` refuses a purpose nobody listed. That breaks a plugin that seals without implementing `SealedValuesPlugin`, and an application that seals through `Instance.Auth.Store` with a purpose of its own. Such an application needs a plugin of its own that lists the purpose and reseals the values.
  - `Boot` refuses a plugin whose purposes don't start with its name and a dot.
  - A store built without the list checks no purpose. A value that an application seals through a store of its own isn't counted, and is lost when its version retires.
  - The first sign-in of each user after a rotation, or after a rollback, hashes the password a second time, and writes the new hash.
  - An application that put `%`, `_`, or regular expression syntax in a match operator's value on purpose matches it literally once the adapters escape it.
- **Follow-up work:** in this order:
  1. The rehash at sign-in, in `emailpassword`, and `NeedsRehash` reporting any version but the current one.
  2. Escaping the value of `OpStartsWith`, `OpContains`, and `OpEndsWith` in every adapter: `LIKE` with `ESCAPE` on SQL, a quoted regular expression on MongoDB. Contract tests match values that hold `%`, `_`, `[`, and regular expression syntax. Step 4 counts password hashes with it.
  3. `Store.ResealColumn` and the store's reseal of provider tokens, with tests on every adapter: a refresh during the sweep, a run that resumes, two runs at once, and a value that doesn't open.
  4. The two plugin interfaces, `crypto.KeyVersionMarker`, the purpose check in `Store.Seal` and the two checks on the list at `Boot`, and the implementations in `twofactor`, `emailpassword`, and `oauth`.
  5. `secret_versions` and its store methods, `KeyManager.OnRotation`, the recording at `Boot` and on each rotation, `PrepareConfig.SkipSecretVersions`, `adapters.MissingTable` in the GORM and bun adapters, and the key manager's refusal of a version under 1.
  6. `Instance.Reseal`, `VersionUsage`, and `RetireVersion`, with their audit events. `RetireVersion` marks the version in the table of step 5.
  7. The checks in `Boot`, and the Warn line for `SkipSecretVersions`. It comes after `RetireVersion`, since its error asks the operator to retire a version before removing it.
  8. Docs: *Retire a version* in `docs/api/secrets.md`, routine and compromised, in place of *Keep every version*; a page for plugin authors on the two interfaces; `keys.md`; `models.md`, whose note says that no sweep exists; `docs/internal/plugins/emailpassword.md`; `docs/internal/security/relaxed_settings.md`; and the CHANGELOG.

## Invariants

- A reseal keeps a value's plaintext and binding, and changes only the key.
- Each write of a reseal is guarded by the old sealed value, so it never replaces a newer one.
- A version retires only when it isn't current and no sealed value depends on it.
- At every start with the table on, the source holds each recorded version that isn't retired.
- At every start with the table on, each version has the secret whose fingerprint was recorded first.
- The derivation of the fingerprint never changes.

## Revisit when

- Applications find the resets of absent users too costly. A retired version's pepper and its key for keyed hashes could then stay, sealed under the current version.
- An incident needs a version to stop verifying signatures before the reseal ends. A version that only decrypts would fit then.
- The service has its configuration file. Add `behemoth secret reseal` and `behemoth secret retire` then.
- A sweep takes too long on a large table. Index the sealed columns, or record the version in a column of its own.

## References

- `store/seal.go`: `Seal`, `Open`, `SealBinding`, and `SealedKeyVersion`
- `store/accounts.go`: `accountBinding`
- `plugins/twofactor/setup.go` (`secretBinding`) and `plugins/twofactor/tables.go`
- `plugins/oauth/begin.go`: the sealed PKCE verifier
- `storage.go`: the contract of `UpdateOne`
- `storage/adapters/clause_builder.go` and `storage/adapters/mongo/mongo.go`: the match operators
- `plugins/emailpassword/email-and-password.go`: the password check in sign-in
- `crypto/fingerprint.go`: `SecretFingerprint`
- `crypto/password_hasher.go`: `NeedsRehash`, and the `kv` parameter of a hash
- `auth/session.go`: a session moves to the current version when it is used
- [`../crypto/keys.md`](../crypto/keys.md)
- [`../models/models.md`](../models/models.md): the key version inside a sealed value
- [`../../api/secrets.md`](../../api/secrets.md): *Keep every version*
- [ADR-0015](0015-reading-secrets-from-files-or-the-environment.md): rotating in two changes
- [ADR-0011](0011-ordering-session-cache-writes-by-row-version.md) and [ADR-0014](0014-reporting-a-failed-session-cache-write.md): the session cache, which drops the sessions that end
- [ADR-0010](0010-bounding-concurrent-password-hashes.md): its *Revisit when* names the rehash at sign-in
- [`../security/relaxed_settings.md`](../security/relaxed_settings.md): the settings that relax a protection, and their Warn lines
- [`../guidelines/service_ready_components.md`](../guidelines/service_ready_components.md): a new table, and work that stays right with several replicas
