# Sealed columns and secret versions

This page explains how the store seals a secret column with a key derived from the master secret, how the `secret_versions` table records the versions that the application held, and how a version is retired: `Instance.Reseal`, `Instance.VersionUsage`, and `Instance.RetireVersion`. [ADR-0016](../decisions/0016-retiring-a-version-of-the-master-secret.md) has the design. [`../crypto/keys.md`](../crypto/keys.md) explains the keys.

## Seal and open

A sealed value is a string:

```
v<key version>:<base64 ciphertext>
```

- Every sealed value is bound to a `store.SealBinding`: a `Purpose` that names what the value is, and an `Owner` that names what it belongs to. Both are required.
- `Store.seal` calls `Encryptor.Encrypt` with the binding as the associated data. It returns the ciphertext and the version of the key it used, and `seal` writes both into that string. The base64 is `RawStdEncoding` (no padding).
- `Store.open` splits the string, parses the version, and calls `Encryptor.Decrypt(ciphertext, version, associated data)` with the binding the caller names. A value sealed with another binding fails like a changed one.
- The associated data is `behemoth.seal.v1`, then the purpose and the owner, each after its length as four big-endian bytes. The lengths keep two bindings from encoding to the same bytes.
- The ciphertext itself is the AES-256-GCM output of `crypto.AESGCMEncryptor`, with the nonce prepended. The key comes from the `KeyManager` under purpose `encrypt_at_rest`.
- `store.SealedKeyVersion(sealed)` reads the version without decrypting.
- `Store.Seal` and `Store.Open` are the exported pair, for a secret a plugin keeps outside `accounts`. The OAuth plugin seals the PKCE verifier of a started sign-in with them ([`../plugins/oauth.md`](../plugins/oauth.md)), and the two-factor plugin the TOTP secret ([`../plugins/twofactor.md`](../plugins/twofactor.md)).
- On a store built with `WithSealPurposes`, `Store.Seal` refuses a purpose that isn't listed, with a configuration error. The list is the purposes the option was given and the store's own (`OwnSealPurposes`). The store `Boot` builds has one. A store built without the option, such as one in a test, takes any purpose. See [Purposes and their owners](#purposes-and-their-owners).

An account's token is bound to the account and its column: the purpose is `accounts.<column>` and the owner is the account's id (`accountBinding`). It opens neither in another account's row nor in another column of its own row, so tokens can't be swapped between accounts, or an access token read as a refresh token. `CreateAccount` assigns the id before it seals.

The key version travels inside the value instead of in a `key_version` column. An account has three secrets written at different times: an access token refreshed after a key rotation sits next to a refresh token sealed under the previous key. One version column would be wrong for one of them; three columns, or re-encrypting every token on every write, would be the alternative. The cost is that key version cannot be indexed. A re-encryption sweep after a rotation selects with a starts-with match on `v<old>:` (`clause.OpStartsWith`).

`Store.ResealColumn` is that sweep. See [Reseal](#reseal) below.

A sealed value is bound to its purpose and its owner, not to its table and column. The two-factor plugin moves a sealed TOTP secret from `pending_secret` to `secret` when the user confirms it, which a binding to the column would break. For accounts the purpose names the column, because their tokens never move. A binding to the row's primary key would also do for accounts, but not for the OAuth verifier, which is sealed before its token row exists. Before the binding, the `Encryptor` took no associated data, and a value copied between rows still opened. No release sealed anything without a binding, so nothing needs a migration.

## Reseal

`Store.ResealColumn` (`store/reseal.go`) moves the values of one column that are sealed under a key version to the current version. Their plaintext and binding stay the same. `Store.Reseal` runs it over the three token columns of `accounts`, which are the store's own sealed values. A plugin calls `ResealColumn` on its own table, with the binding it opens its values with. [ADR-0016](../decisions/0016-retiring-a-version-of-the-master-secret.md) has the design.

A run goes like this:

- It reads the rows whose column starts with `v<version>:`, in batches of `ResealOptions.BatchSize` (500 by default) ordered by primary key. Each batch starts after the last key of the one before, and the run stops after a short batch.
- It opens each value with the binding the caller builds from the row, and seals it again. The write is an `UpdateOne` guarded by the primary key and the old sealed value. NotFound means another write replaced the value, such as an OAuth refresh. The value is counted in `Changed`, and the newer one stays.
- The write goes to the database directly, as `ReplacePasswordHash` does: no data hook fires, and `updated_at` stays, since the value means the same thing.
- A value that doesn't open (`invalid_sealed_value`, `invalid_payload`, or `short_cipher_length`) is listed in `Failed`, with its table, primary key, and column, and the run goes on. The next batch starts after it, so a batch of such values isn't read again.
- Any other error ends the run, and returns the report so far. Such errors include a key version the encryptor doesn't hold, which would fail every value alike, a binding without both fields, a database error, and a context that ended.
- It refuses the version the encryptor seals with. It learns that version from the first value it seals, before it writes that value.
- At the end it counts the values left under the version, those in `Failed` included, in `Left`. With `DryRun` it only counts.

Running it again, or in two processes at once, is safe. It reads only values that are still under the version, and each write needs the old value in the row. Of two runs that read the same value, one writes it and the other counts it in `Changed`.

`Instance.Reseal` runs the reseal for every owner ([below](#instancereseal)), `Instance.VersionUsage` counts what depends on a version ([below](#instanceversionusage)), and `Instance.RetireVersion` retires it once no sealed value depends on it ([below](#instanceretireversion)). An old key version must stay available to the `KeyManager` until it is retired. `Boot` doesn't check that yet (step 7 of ADR-0016).

A value that doesn't open stays under its version, and under ADR-0016 it keeps that version from retiring. See `docs/ongoing.md`.

Only the error codes of `crypto.AESGCMEncryptor` mark a value that doesn't open. With an application's own `Encryptor` that returns other errors, the run ends at such a value.

`resealContract` in `tests/store/reseal_contract_test.go` covers the reseal on all 13 backends of `TestStoreContract`:

- a full move in batches of 2, and a dry run
- values that don't open, in batches of 1
- a refresh during the sweep
- a run that its context stopped, then run again
- two runs at once
- the refusals, and a key version the encryptor doesn't hold

## Purposes and their owners

Each sealed value has an owner that can move it to the current version of the master secret. The store owns the accounts' tokens. A plugin owns the values it seals with `Store.Seal`, and implements `core.SealedValuesPlugin`: `SealPurposes` lists the purposes it seals, and `Reseal` moves its values with `ResealColumn`.

`Boot` collects the purposes (`sealPurposes` in `engine/seal_purposes.go`) before it builds the store. It refuses to start, with a configuration error, when:

- a purpose doesn't start with its owner's prefix and a dot, or has nothing after the dot. The prefix is the plugin's name, or `accounts` for the store's own purposes.
- two owners list one purpose. The purpose is part of the binding, so two owners that shared one could each open the other's values where their owners match. With the prefix rule, it takes a plugin named `accounts`, against the store, or two plugins such as `vault` and `vault.box`. A plugin named `accounts` is still another owner than the store.

The store `Boot` builds then refuses any other purpose in `Seal`, so a plugin that seals without listing its purpose fails at its first seal. `Open` checks no list. The purposes listed today are `twofactor.totp_secret` and `oauth.pkce_verifier`.

`TestBootChecksTheSealPurposes` and `TestTheBootedStoreSealsOnlyListedPurposes` (`tests/engine/seal_purposes_test.go`) cover `Boot`, and `TestStoreSealChecksTheListedPurposes` (`tests/store/seal_test.go`) the option.

## `Instance.Reseal`

`Instance.Reseal(ctx, version, opts)` (`engine/reseal.go`) moves the values sealed under a version for every owner: `Store.Reseal` first, then each plugin that implements `core.SealedValuesPlugin`, in the order the plugins booted. `Boot` keeps that order on the `Instance`. It returns the sum of the owners' reports.

- Before any owner runs, it refuses a version under 1, the current version, a version the key manager doesn't hold (its values can't be opened), and a negative batch size. Each refusal is a validation error whose message gives the reason. A version newer than the current one is accepted, as after a rollback.
- An owner's error stops the run, and the owners after it don't run. `Reseal` returns the report so far, and an error that names the owner, `the store` or `plugin "<name>"`, and wraps the owner's error. The run is safe to repeat, for the reasons given under [Reseal](#reseal), so the operator fixes the cause and runs it again.
- It logs one line from the `crypto` component, with `version`, `current`, `dryRun`, `resealed`, `changed`, `failed`, and `left`. The line is Info when the run ends, and Error, with `stoppedAt` and the error, when an owner's error stops it.
- When values didn't open, a Warn line names the first 100 as `table/primary key/column`, and `failed` counts them all. The operator needs the names to clear such a value by hand. The returned report names every one.
- Unless `opts.DryRun` is set, it records the audit event `crypto.secret.resealed`, with `version`, `current_version`, `resealed`, `changed`, `failed`, and `left`. A run that an owner's error stopped has the outcome failure, with `stopped_at` and `cause`, the owner's error text. The actor is the caller in the context (`identity.WithCaller`), or the system without one. A dry run moves nothing, so it records no event.
- The lines and the event are written with a context of their own that ends after 10 seconds, so a run that the caller's context cut short is recorded too.

The lines and the event hold only counts and the names of the values that didn't open.

Tests in `tests/engine/reseal_test.go`, with fake plugins:

| Test | What it checks |
| --- | --- |
| `TestResealRefusesBeforeItStarts` | the four refusals, with no owner run and nothing logged or recorded |
| `TestResealGoesThroughTheOwnersInBootOrder` | a plugin before the one that depends on it, a plugin that seals nothing passed by, the sum, a version newer than the current one, the lines, and the event with the caller as its actor |
| `TestResealStopsAtAnOwnersError` | the owners after it don't run, the report so far, the error that names the owner, the Error line, and the event with the outcome failure |
| `TestResealStopsAtTheStoresError` | no plugin runs when the store's reseal fails |
| `TestResealDryRunRecordsNoEvent` | `DryRun` reaches each owner, and no event is recorded |
| `TestResealNamesAtMost100FailedValues` | the Warn line names 100 of 150, and the report keeps all |
| `TestResealRecordsARunItsContextCut` | a run whose context ended is still recorded, with the outcome failure |

`TestInstanceResealMovesEveryOwnersValues` (`tests/plugins/key_versions_test.go`) moves real values: an account's provider tokens and a TOTP secret. It then checks that a second run moves nothing, and that an app without the old version opens them.

## `Instance.VersionUsage`

`Instance.VersionUsage(ctx, version)` (`engine/version_usage.go`) counts what still depends on a version, and returns an `engine.VersionUsage`:

| Field | What it holds |
| --- | --- |
| `Version`, `Current` | the version counted, and the current version when the count began |
| `Held` | whether the key manager held the version when the count began |
| `Sealed` | one `OwnerCount` per owner that seals values, even when it counts none: the store first, with an empty `Owner`, then each `core.SealedValuesPlugin` in boot order. Each count is the `Left` of a dry run of that owner's reseal |
| `Hashed` | one `HashedCount` per column that a `core.HashedValuesPlugin` returns from `CountHashed`, with the plugin's name, in boot order |
| `Rows` | `Store.CountKeyVersionRows`: the sessions, tokens, and one-time codes that can still be used, with the latest expiry |

- It counts any version from 1. The current version and a version the key manager doesn't hold are counted too, since a dry run opens no value. An operator can then see what depends on a version whose secret is gone. A version under 1 is a validation error with a readable message.
- The store counts first, its rows and then its own sealed values, then each plugin. An owner's error stops the count, and `VersionUsage` returns no counts and an error that names the owner, as `Instance.Reseal` does. Counts up to the error would read as a complete answer.
- Each count is a separate read, so a value written, moved, or dropped during the count may be counted or not.
- It changes nothing, and logs and records nothing. It calls each owner's reseal directly, so the Info line that a dry run of `Instance.Reseal` logs doesn't appear.

A token kind that a plugin keeps in the key-value storage isn't counted (M52 in `docs/ongoing.md`). A dry run doesn't open values, so `Sealed` counts a value that won't open with the others, and only `Instance.Reseal` names it.

Tests in `tests/engine/version_usage_test.go`, with fake plugins:

| Test | What it checks |
| --- | --- |
| `TestVersionUsageCountsEachOwnerInBootOrder` | the order, the store's entry with no values, a dry run of each reseal, two columns from one plugin, a plugin with neither kind left out, and nothing logged or recorded |
| `TestVersionUsageTakesAnyVersionFrom1` | the current version, a newer one, one the key manager doesn't hold (`Held` false), and the refusal of 0 before any owner runs |
| `TestVersionUsageStopsAtAPluginsError` | a hashing or a sealing plugin's error: the plugins after it don't run, no counts, and the error names the plugin |
| `TestVersionUsageStopsAtTheStoresError` | the row count's or the store's reseal's error: no plugin runs, and the error names the store |

`TestInstanceVersionUsageCountsEveryOwner` (`tests/plugins/key_versions_test.go`) counts real values: provider tokens, a TOTP secret, a password hash, recovery codes, and a session. After a reseal, only the sealed values have left the old version, and the current version counts them.

## `Instance.RetireVersion`

`Instance.RetireVersion(ctx, version, opts)` (`engine/retire.go`) retires a version: once it returns without an error, nothing stored depends on the version, and the operator can remove it from the secret source. It doesn't change the key manager: each replica stops holding the version when it next starts without it. It returns the counts of `VersionUsage`, taken before it drops anything.

It refuses, with a validation error whose message gives the reason and changing nothing:

- a version under 1, or the current version. Both are refused before the count.
- a version with values still sealed under it. The message names the owners and their counts, and says to run `Instance.Reseal`. A value that doesn't open keeps the version here (M50 in `docs/ongoing.md`).
- without `RetireOptions.Drop`, a version with sessions, tokens, one-time codes, or hashes left. The message counts them by table, and by table and column for the hashes, and says to wait or to set `Drop`.

A version the key manager doesn't hold retires like any other once nothing sealed depends on it. An operator who removed a version from the source before this step can still retire it.

With `Drop`, it drops in this order, and the first error stops it:

1. The sessions, ended one at a time through `SessionManager.Revoke` with the reason `key_version_retired` (`engine.RevokeReasonKeyVersionRetired`), so that the session cache drops them too. It reads their IDs 500 at a time with `ListSessionIDsWithKeyVersion`. A session deleted since the page was read is passed by.
2. The tokens and the one-time codes, through `DeleteTokensWithKeyVersion` and `DeleteVerificationCodesWithKeyVersion`.
3. Each plugin's hashes, through `DropHashed`, in boot order.

It selects the rows by version, so a row made under the version after the count goes too. A stopped run leaves the version unmarked, and what it dropped stays dropped. Running it again finishes the work.

Last, it records a row for the version in `secret_versions` when it has none, and marks it retired. A version retired already keeps its first mark. With `SkipSecretVersions`, it marks nothing.

Each run that gets past the refusals and the count logs one line from the `crypto` component, with `version`, `current`, `drop`, `marked`, `sessions`, `tokens`, `codes`, and `hashes`: Info when it ends, Error with `stoppedAt` when an error stops it. It records the audit event `crypto.secret.retired` with the same counts, as `current_version`, `drop`, `marked`, and so on, and with the outcome failure, `stopped_at`, and `cause` when an error stopped it. The actor and the recording context are the same as for `Instance.Reseal`. A refusal or a failed count records nothing, since nothing changed.

Under the default `SessionConfig.CacheFailureMode`, a revoke whose cache write fails stops the run, although the session's row is revoked. The next run doesn't list that session, so it doesn't write the cache again. The cached copy stays usable until its cache entry expires, or until the version leaves the source and its hash no longer verifies.

A replica that still seals under the version can write a value after the count. Retire a version only once every replica has the new current version (ADR-0016).

Tests in `tests/engine/retire_test.go`, with fake plugins:

| Test | What it checks |
| --- | --- |
| `TestRetireVersionRefuses` | the four refusals, their messages, the counts returned with a refusal, and nothing dropped, marked, logged, or recorded |
| `TestRetireVersionMarksAVersionWithNothingLeft` | the mark, the Info line, the event with the caller as its actor, a second run that keeps the first mark, and a version the key manager doesn't hold |
| `TestRetireVersionDropsWhatIsLeft` | the sessions ended with the reason, the tokens and codes gone, `DropHashed` in boot order, another version's rows kept, and the counts in the event |
| `TestRetireVersionStopsAtADropError` | the plugins after it don't run, no mark, the Error line and the failed event, and a second run that finishes |
| `TestRetireVersionStopsAtACountError` | nothing dropped or recorded |
| `TestRetireVersionEndsMoreThanAPageOfSessions` | 601 sessions, over two pages |
| `TestRetireVersionStopsWhenASessionDoesntEnd` | a failed revoke stops the run before the tokens |
| `TestRetireVersionStopsAtTheStoresDropError` | a failed delete stops the run before the plugins |
| `TestRetireVersionWithoutTheTableMarksNothing` | with `SkipSecretVersions`, the refusal and the drop, and an event with `marked` false |
| `TestRetireVersionRecordsARunItsContextCut` | a run whose context ended during the drops is still recorded |

`TestRetiringAVersionEndToEnd` (`tests/plugins/retire_test.go`) retires a version over the real plugins, each value made through its plugin's flow. Under version 1, a user sets a password and TOTP, a second signs up through an OAuth provider whose tokens are stored, and a third sets a password and asks for a reset link. After the rotation, the first user signs in, which moves the password. `RetireVersion` refuses before `Reseal` has run, and again without `Drop`. With `Drop`, it drops and marks. On an app without version 1, the TOTP code verifies, the provider token opens, the second user's session is ended with the reason, and the third user is answered like a wrong password until a new reset link restores the credential account. The test fails when any owner skips its part, such as the reseal of the TOTP secret, the drop of the passwords, or the rehash at sign-in.

## Secret versions

`store/secret_versions.go` has four operations on `secret_versions`. The table fires no data hooks, so the writes are plain.

| Operation | What it does |
| --- | --- |
| `RecordSecretVersions(ctx, versions)` | Writes a row, recorded at the store's time, for each version that has none. A row that exists stays as it is, retired or not. |
| `ListSecretVersions(ctx)` | Returns every row, in the order of the versions. |
| `MarkSecretVersionRetired(ctx, version)` | Sets `retired_at`, guarded on it being null, so a second call keeps the first mark. A version without a row is a NotFound error. |
| `ClearSecretVersionRetired(ctx, version)` | Sets `retired_at` back to null, guarded on it being set, and reports whether it was. A version that isn't retired, or has no row, changes nothing. |

Each one refuses a version under 1 with a validation error before it writes anything, as `ResealColumn` does. The key manager refuses such a version too, so none reaches the store from it.

`RecordSecretVersions` reads the rows, then creates the ones that are missing. Another process can create the same row in between, since several replicas record their versions at each start. The create then fails with a duplicate key, which the store ignores, and the other process's row stays. Called inside a transaction, that duplicate would abort the transaction on PostgreSQL, so `Boot` calls it outside one.

`secretVersionsContract` in `tests/store/secret_versions_contract_test.go` covers the operations on all 13 backends of `TestStoreContract`. A database wrapper (`firstWriter`) writes each row just before the store does, so the duplicate path runs every time. `secretVersionsTableContract` in the same file checks the table as a migration creates it.

### Recording at `Boot`

Unless `PreparedApp.SkipSecretVersions` is set, `Boot` calls `recordSecretVersions` (`engine/secret_versions.go`) with `Instance.Auth.Store`:

1. `RecordSecretVersions` with the versions the key manager holds (`KeyManager.Versions`).
2. `ClearSecretVersionRetired` with the current version. When it removes a mark, a Warn line from the `boot` component names the version: new values depend on it, so it has to stay in the source. This happens after a rollback to a retired version, or when a source serves one again.

It runs after every check of `Boot` that needs no database, before the `behemoth booted` line, so a configuration mistake writes no row. A `Boot` that fails after it leaves the rows, which name versions the process did hold.

A missing table fails `Boot` with a configuration error that names the table, as the database knows it, and says to apply the migration that creates it, or to set `PrepareConfig.SkipSecretVersions`. A `Boot` that went on without the table would record nothing, and a later start would have nothing to check against. The error keeps the database's error as its `Original`. It relies on the adapter reporting the missing table as `undefined_table`: every SQL adapter does, the GORM and bun ones through `adapters.MissingTable`. `missingTableContract` (`tests/store/secret_versions_contract_test.go`) checks it on all 13 backends. MongoDB creates a collection at its first write, so it has no missing table.

From this version on, an upgrade applies the migration that creates `secret_versions` before the new version starts. Replicas of the version before don't read the table.

Tests in `tests/engine/secret_versions_test.go`:

| Test | What it checks |
| --- | --- |
| `TestBootRecordsTheVersionsItHolds` | a restart keeps the rows and their marks, and adds the new versions |
| `TestBootUnretiresTheCurrentVersion` | a current version marked retired loses its mark, with a Warn line |
| `TestBootNeedsTheSecretVersionsTable` | the error for a missing table, and `SkipSecretVersions` over the same database |
| `TestFailedBootRecordsNoVersion` | a `Boot` that fails on a configuration mistake writes no row |

### Recording on each rotation

Unless `PreparedApp.SkipSecretVersions` is set, `Boot` gives `KeyManager.OnRotation` the function `recordOnRotation` returns (`engine/secret_versions.go`). It does so right after the recording at `Boot`, before the watch starts, so that no rotation goes unrecorded. After each rotation the key manager applies, the function:

1. Calls `RecordSecretVersions` with every version the key manager holds, so a version whose earlier write failed gets its row at the next rotation.
2. Removes the retired mark of the current version through `unretireCurrentVersion`, which the recording at `Boot` uses too. A rollback to a retired version gets its mark removed and a Warn line.

The function runs on the watch's goroutine, with the instance's context, so `Instance.Close` cancels a write to a database that doesn't answer. It has no timeout of its own. While it waits, the next rotation waits too. Signing and verifying don't, since the key manager has released its lock.

A failed write can't fail the rotation, which is already in place. It logs an Error line with the versions, the added ones, and the current one. A failed removal of the mark logs another. The next write records the versions held then, whether it comes at a rotation or at a start. The lines come from the `crypto` component, next to the key manager's `secret rotation applied`. Without a logger in `BootConfig.Telemetry` they are dropped, like the key manager's own.

Tests in the same file:

| Test | What it checks |
| --- | --- |
| `TestRotationRecordsTheVersions` | a version added while the process runs gets its row |
| `TestRotationUnretiresTheCurrentVersion` | a rollback to a retired version removes its mark with a Warn line, and another retired version keeps its mark |
| `TestRotationRecordsWhatAFailedWriteMissed` | with the table dropped, the rotation stays in place and two Error lines are logged; with the table back, the next rotation records every version held |
| `TestSkippedTableRecordsNoRotation` | with `SkipSecretVersions`, a rotation writes nothing |
| `TestCloseCutsARotationWriteShort` | `Close` returns while a write to the table hangs |

## Sessions, tokens, and codes under a version

`store/key_versions.go` counts and drops the sessions, tokens, and one-time codes hashed under a version of the master secret, for retiring the version ([ADR-0016](../decisions/0016-retiring-a-version-of-the-master-secret.md)). `Instance.VersionUsage` counts them, and `Instance.RetireVersion` drops them.

| Operation | What it does |
| --- | --- |
| `CountKeyVersionRows(ctx, version)` | Returns a `KeyVersionRows` for `sessions`, `tokens`, and `verification_codes`, in that order, even for a table where it counts nothing. Each has the number of rows that can still be used, how many of them have no expiry, and the latest expiry among the others, in UTC. |
| `ListSessionIDsWithKeyVersion(ctx, version, after, limit)` | Lists the IDs of the sessions it counts, at most `limit`, in the order of the IDs, from the first one after `after`. The caller pages with the last ID it got, until a page comes back empty. |
| `DeleteTokensWithKeyVersion(ctx, version)` | Deletes the tokens it counts. |
| `DeleteVerificationCodesWithKeyVersion(ctx, version)` | Deletes the codes it counts. |

A row counts when its manager would still accept it:

| Table | Counted | Left out |
| --- | --- | --- |
| `sessions` | active or pending, and not expired | revoked or expired |
| `tokens` | neither consumed nor revoked, and either not expired or without an expiry | consumed, revoked, or expired |
| `verification_codes` | not expired, with an attempt left | expired, or with no attempt left |

A row left out is refused whatever its version, so nothing depends on the version through it. Each operation refuses a version under 1 with a validation error, as `ResealColumn` does, and `ListSessionIDsWithKeyVersion` refuses a limit under 1 too. They compare the expiries with the store's clock in the database, as `CountActiveSessions` does.

- Sessions are listed, not deleted. A session deleted in the store could still be served from the session cache. `Instance.RetireVersion` ends each one through the session manager's `Revoke`, which drops it from the cache too. The cursor takes the caller past a session it couldn't end.
- The drops keep what they don't count, for `PurgeExpiredTokens` and `PurgeExpiredVerificationCodes`. A flow can still read a consumed token: an address change revert checks, before each write, that its link wasn't revoked ([Revert](../plugins/emailverification.md#revert)). The drops fire no data hooks, like the purges.
- The drops return no count, since `DeleteMany` returns none. While the version isn't current, no new row is hashed under it, and a session moves to the current version when it is used. So rows can leave the count but not join it, and a count taken just before a drop is the most the drop can remove.
- A token kind kept in the key-value storage isn't counted. Its tokens aren't in `tokens`, and the key-value storage can't list its entries. Each one has a TTL, since the token manager stores none there without.
- No index covers `key_version`, so each call reads through the table. The calls run when an operator retires a version, and no request waits on them.

`keyVersionRowsContract` in `tests/store/key_versions_contract_test.go` covers the four operations on all 13 backends of `TestStoreContract`. Each table gets rows under version 7 that count and rows that don't, and usable rows under versions 6 and 8, which no call for version 7 counts or drops. The part also pages through the sessions one at a time, and runs each drop twice.

## Limits

These limits apply:

- Hooks do not fire for accounts today. The store calls its hooks for every table, but `coreDataHookPoints` in `dispatch/datahooks.go` only maps `users` to hook points. The "hooks see the sealed form" rule takes effect when account points are declared.
- A hook that rewrites a token column on create is not reflected in the caller's model. `CreateAccount` restores the caller's original plaintext after the insert.
- A sealed value can be rolled back. The binding stops a value from moving between owners and purposes, not an older value of the same owner from being written back. Someone with write access to the table could restore an account's earlier token.
