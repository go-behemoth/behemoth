# Keys, hashing, signing, and encryption at rest

Every symmetric key Behemoth uses comes from one master secret per version, through the key manager. This document covers the key manager, the services built on it (the secret hasher, the HMAC signers, and the encryptor), the randomizer, and how a rotation reaches them through a watched secret source. Password hashing takes its pepper from the same key manager; [`passwords.md`](passwords.md) covers the hasher and its bound on hashes in flight. The external JWT keys are derived from it as [ADR-0002](../decisions/0002-deriving-external-jwt-keys.md) describes. Key sets of other issuers are in [`key_sets.md`](key_sets.md).

## Where it sits

| Piece | File | Role |
| --- | --- | --- |
| `KeyManager`, `KeyPurpose`, `SecretSource`, `WatchableSecretSource` | `crypto/contracts.go` | the contracts |
| `DefaultKeyManager`, `NewDefaultKeyManager` | `crypto/key_manager.go` | holds the master secrets by version, and derives a key per purpose and version |
| `StaticSecretSource` | `crypto/secret_source.go` | a fixed set of secrets, without rotation |
| `PollingWatcher` | `crypto/polling_watcher.go` | makes any source watchable by loading it every interval |
| `Dir`, `Env`, `File`, `Variable`, `Decode` | `secretsource/` | read the secrets from mounted files and the environment, and `Decode` builds a `File` or a `Variable` from a key of a configuration file; see *Secret sources* |
| `secretcmd.Run` | `internal/secretcmd/` | runs `behemoth secret generate`, which prints a new master secret; see *Secret sources* |
| `Argon2idHasher` | `crypto/password_hasher.go` | password hashes, peppered with the `password_hash` key; see [`passwords.md`](passwords.md) |
| `NewSecretHasher` | `crypto/secret_hasher.go` | the hash of a token, a session token, a one-time code, or a recovery code |
| `HMACSigner` | `crypto/signer.go` | signs internal JWTs (`jwt_sign`). `Services.CookieSign` (`cookie_sign`) is built, and no flow uses it yet |
| `AESGCMEncryptor` | `crypto/encryptor.go` | seals OAuth tokens, the OAuth code verifier, and two-factor secrets, through `store.Seal`, each bound to what it is and what it belongs to |
| `DefaultRandomizer` | `crypto/randomizer.go` | random bytes and base64url strings from `crypto/rand` |
| `SecretFingerprint` | `crypto/fingerprint.go` | a fingerprint of the secret under a version; see *A changed secret at a start* |
| `New` | `crypto/config.go` | builds all of them over one key manager, as `Services` |

## Keys

A master secret is hex in the source, at least 32 bytes once decoded, the size of each key derived from it. `KeyManagerConfig.MinSecretBytes` can raise that floor for every version the source gives. Zero means 32, and any other value under 32, negative included, is a configuration error, returned before the source is loaded. An empty secret gets an error of its own, `version 1 is empty` for version 1, because it usually comes from a variable that was never set. Versions are numbered from 1, as the file and environment sources read them: a version under 1 is a configuration error, since the store refuses one (`ResealColumn`, `secret_versions`) and values sealed under it could never move. The key of a purpose for a version is:

```
HKDF-SHA256(secret of the version, no salt, info = the purpose string), 32 bytes
```

The purpose strings are `password_hash`, `token_hash`, `cookie_sign`, `encrypt_at_rest`, `jwt_sign`, `jwt_external`, and `secret_fingerprint`. Each purpose has its own key, so a signature made for a cookie does not verify as a JWT, and the key that hashes tokens can't open a sealed value. Derived keys are cached per version and purpose.

## What each service computes

| Service | Output | Stored with |
| --- | --- | --- |
| Secret hasher | `hex(HMAC-SHA256(key token_hash, secret))`: 64 lowercase hex characters | the key version, next to the hash |
| Signer | `HMAC-SHA256(key of its purpose, payload)`: 32 bytes | the key version, as the JWT's `kid` |
| Encryptor | `nonce (12 bytes) ‖ AES-256-GCM ciphertext ‖ tag (16 bytes)`, a random nonce from the randomizer. The tag also covers the associated data the caller gives, which is not stored. | the key version, in the sealed form `v<version>:<base64>` (`store/seal.go`). The store's associated data is the value's binding, which the caller names again to open it. |
| Randomizer | `n` bytes from `crypto/rand`; as a string, unpadded base64url | |

Every comparison of a hash or a signature uses `hmac.Equal`. The secret hasher compares the hex strings, and the signer the raw bytes.

`HMACSigner.PrepareSigning` returns the current key fixed, with its version. The JWT provider puts the version in the header and signs the header with that key, so a rotation between the two can't produce a token whose `kid` names a key that did not sign it.

## Rotation

A source that implements `WatchableSecretSource` reports new secrets to the key manager (`applyUpdate`), which then:

1. Validates the update like the first load. An invalid update is logged at Error and ignored; the manager keeps its secrets.
2. Refuses an update that gives a version it holds another secret, whatever else the update holds. It is logged at Error like an invalid update, and nothing of it is applied. See *A version's secret never changes*.
3. Ignores an update that changes nothing: the same current version, and no version it lacks. A polling watcher reports every load, so this is what keeps a poll from counting as a rotation.
4. Adds the new versions, sets the current version, logs `secret rotation applied` at Info, and records a `crypto.secret.rotated` audit event.
5. Releases its lock, then calls each function given to `OnRotation`, in the order given, with the versions the update added and the current version. `Boot` gives it one that records the versions and their fingerprints in `secret_versions` ([Recording on each rotation](../models/models.md#recording-on-each-rotation)).

An update never removes a version: what was signed or sealed under an old version stays readable. `RemoveVersion` removes one explicitly, and refuses the current one.

`Current` reads the current version once, under the lock, and derives the key of that version. Reading it twice would let a rotation in between return one version's key with the other's number.

### A changed secret at a start

A process that starts holds no secret yet, so step 2 has nothing to compare. `Boot` finds a changed secret through `secret_versions`, which records a fingerprint of each version's secret (ADR-0016):

```
hex(SHA-256(key of the purpose secret_fingerprint for the version)): 64 lowercase hex characters
```

`SecretFingerprint` computes it from `KeyManager.GetByVersion`, so any `KeyManager` has one. The key is used for nothing else, and neither it nor the secret can be computed from the fingerprint. `Boot` refuses to start when a version's fingerprint differs from the recorded one. [Recording at `Boot`](../models/models.md#recording-at-boot) describes the check.

### Loading and watching

`NewDefaultKeyManager` loads the source once and starts nothing. `DefaultKeyManager.Watch` runs the source's `Watch` with `applyUpdate`. Over a source that can't be watched, it returns at once, and `Watchable` reports false. When the source's watch stops with an error, it logs a warning and returns the error: rotation then needs a restart.

`Boot` runs the watch in a goroutine through `Services.Watch`, until `Instance.Close`, and only when `Services.Watchable` reports true. A goroutine for a source that can't be watched would end at once, but not always before `Close` looks. A `Close` right after `Boot`, with a context that has already ended, would then name a watch that had nothing to follow. The `behemoth booted` line says whether `Boot` started the watch, in its `secret_watch` field.

`Watch` is not on the `KeyManager` interface. The hasher, the signers, and the encryptor take a `KeyManager` and never start a watch, and every `KeyManager` of an application would have to implement it. `Services.Watch` reaches the key manager `New` built with a type check instead, and `Services.Watchable` uses the same check.

`OnRotation` is a method of `KeyManager`, next to `Versions` and `CurrentVersion`, and reports when they change. The engine records the versions it hears of in `secret_versions` ([ADR-0016](../decisions/0016-retiring-a-version-of-the-master-secret.md)). If it were an optional interface, a key manager could leave it out, and the table would miss the versions added while the process ran, with no error. A key manager whose versions never change implements it with an empty method. `crypto.New` always builds a `DefaultKeyManager`, and `Boot` takes no other, so the other implementations are test fakes.

The functions run on the goroutine of the watch, after the rotation is in place and the lock is released, so they can read the key manager. The rotation waits for them, and so does the next update, since the watch makes one call at a time. Each function gets its own copy of the added versions. A rotation that only moves the current version, such as a rollback, adds none. An update that changes nothing, or that is refused, calls no function.

A watch calls `onUpdate` one call at a time, and never after it returns. `applyUpdate` sets the current version to the one the update names, so two calls that overlap could apply an older state after a newer one. It also records an audit event, by default a row in `audit_log`, so a call after the watch returned could come after the application closed its database.

`PollingWatcher.Watch` loads its source every interval until its context is done, then returns nil. It starts no goroutine, so once it returns nothing loads anymore. A load that fails is logged at Warn, with its error and the interval, through its telemetry, and tried again at the next interval. A load that fails after the context is done ends the watch without a line. The end of the watch has most likely cut that load short, and a warning would come with every shutdown. An interval that is not positive is a configuration error, returned at once.

### A source without a telemetry of its own

`WatchableSecretSource.Watch` takes no telemetry, so a source logs through one that it was built with. A `Dir` from `secretsource.Decode` has none, because `Decode` gets a value from a file and nothing else. Such a source implements the optional `LoggingSecretSource`, whose `WithTelemetry` returns the source with the given telemetry, or as it is when it has one. `Dir` and `PollingWatcher` implement it. `SourceWithTelemetry` calls it, for the key manager and for `Boot`'s service keys.

`[Subtle]` A source that embeds a `Dir` or a `*PollingWatcher` and has a `Load` of its own gets the embedded `WithTelemetry` too, which returns the embedded source alone, without that `Load`. `SourceWithTelemetry` compares the types, and keeps the outer source.

## Secret sources

`crypto` reads no file and no environment variable. It has two sources: `StaticSecretSource`, a fixed map the application fills, and `PollingWatcher`, which makes another source watchable. Package `secretsource` holds the sources that read what a platform mounts or sets, as [ADR-0015](../decisions/0015-reading-secrets-from-files-or-the-environment.md) decides:

| Source | Reads | Watchable |
| --- | --- | --- |
| `Dir` | a directory with one file per version, named by its number, and `current`, which holds the current version's number | yes: its `Watch` loads it every `Interval`, 30 seconds by default, through a `PollingWatcher` |
| `Env` | two variables the caller names: the versions, as `1:<hex>,2:<hex>`, and the current version's number | no: the environment doesn't change while the process runs |
| `File` | one file, as version 1 | no |
| `Variable` | one variable, as version 1 | no |

Each source reads at each `Load`, and returns what it read. The key manager checks a master secret's encoding and length, so those rules stay in one place. The sources share these rules:

- A wrong setting, a missing file or variable, and an empty value are configuration errors. An error names the file or the variable, and the version or the entry's position. It never holds any part of a secret: `Dir` doesn't quote `current`, and `Env` doesn't quote an entry it can't read, since a secret may have been written there by mistake.
- One trailing `\n` or `\r\n` is removed from a file's content.
- `Dir` and `File` refuse a file whose mode lets other users read it, checked on the file a link leads to. Windows has no such mode, and the check is skipped there.
- A version is a positive integer in plain decimal, with no sign and no leading zero.

`Dir` reads `current` before the versions. Every change in a rotation adds a version, or moves `current` to a version the directory already holds, so an update that lands between the reads only adds versions. `Dir` skips the names that start with a dot, such as Kubernetes' `..data`, and refuses any other name that is neither a version nor `current`.

`Decode` is the function a composition root passes to `config.With` for a key that holds a `crypto.SecretSource`, such as an OAuth provider's `client_secret`. It takes a map with exactly one key: `{file: <path>}` gives a `File`, `{dir: <path>}` a `Dir`, and `{env: <variable>}` a `Variable`. Each consumer decides what to do with a directory's versions: the OAuth plugin and `database.Open` use the current one, and a `webhook.Poster` signs under all of them, so that its receiver can change secrets at another time (ADR-0017). The path has to be absolute, and the name made of ASCII letters, digits and underscores, not starting with a digit; *`Decode` and `Config` check the form of a path and a name* below says why. Nothing is read until the source's first `Load`, which the OAuth plugin makes at `Init`, so a missing file fails there. A string is refused, since it could be the secret itself written into the file. The errors show no value from the file, and no key but those three, because YAML reads `{<secret>}` as a map whose key is the secret.

`Config` is the section of a configuration file that names the master secret's source, a `Dir` or an `Env`. `File` and `Variable` are left out, since a master secret in one of them can't be rotated. `Validate` checks the section without I/O, by the rules of `Decode` for a path and a name, and its errors show neither. `Source` runs the same checks, so a section that names nothing can't become an `Env` without names. It takes the telemetry of the composition root: a `Dir` without one logs no failed read, and `Decode`, which has none to give, leaves it nil. That does no harm for a single secret, whose consumer loads it at each use and returns the error.

`behemoth secret generate` prints a new master secret: 32 bytes from `crypto/rand`, as 64 hex characters and a newline. That line is a file's content for `Dir` and `File`, which remove the newline, or the secret of an entry in `Env`. The secret has 32 bytes, the floor, so an application that raises `MinSecretBytes` needs a longer one, made another way. Package `internal/secretcmd` holds the command, and [`../migrations/cli.md`](../migrations/cli.md) describes how `cli` and the launcher run it. The standalone service runs it too, as `behemothd secret generate`. With `-webhook` it prints a secret that signs webhooks (ADR-0017), which is no master secret: the key manager refuses it, since it is not hex.

When the first load fails, the key manager's error ends with the source's error, which names what an operator has to fix.

[`docs/api/secrets.md`](../../api/secrets.md) is the guide for applications: choosing a source, mounting a directory on Kubernetes or Docker Compose, and rotating step by step. Its *Retire a version* section gives the steps of a routine retirement and of a compromised version's, the check at `Boot` with `BootConfig.AllowMissingSecretVersions`, and describes `Reseal`, `VersionUsage`, and `RetireVersion` (ADR-0016). [`docs/api/plugin-secrets.md`](../../api/plugin-secrets.md) is the page for plugin authors on `core.SealedValuesPlugin` and `core.HashedValuesPlugin`.

## Invariants

These formats are stored, in rows and in clients, so changing any of them breaks what was written before:

- **The derivation**: HKDF-SHA256, no salt, the purpose string as the info, 32 bytes. A change makes every stored hash, signature, and sealed value unverifiable or unreadable, and changes every external public key.
- **The purpose strings.** Each is part of the derivation.
- **The secret hash**: HMAC-SHA256 as lowercase hex. A change makes every token, session, one-time code, and recovery code fail to verify.
- **The signature**: HMAC-SHA256. A change makes every internal JWT fail to verify, and any value signed with the cookie signer.
- **The ciphertext layout**: the nonce first, then the GCM output over the plaintext and the associated data. A change makes every sealed value unreadable.
- **The store's associated data**: `behemoth.seal.v1`, then the binding's purpose and owner, each after its length as four big-endian bytes, and the purposes the callers bind with (`accounts.<column>`, `twofactor.totp_secret`, `oauth.pkce_verifier`). A change makes every sealed value unreadable. `docs/internal/models/models.md` describes the binding.
- **A version's secret never changes.** A key version names one secret; a new secret gets a new version. The key manager refuses an update that breaks this, so the keys it has derived always belong to the secrets it holds. `Boot` refuses a start that breaks it.
- **The fingerprint**: SHA-256 as lowercase hex, over the key of `secret_fingerprint`. A change makes every application refuse to start, since each recorded version then seems to have a different secret.

The tests pin each of them with known answers computed outside the code under test.

## Limits

- **A sealed value is bound to its owner, not to its age.** A value copied into another user's row does not open, but an older value of the same user, written back, does. A password hash is not sealed, and can still be copied between rows.
- **A changed secret goes unnoticed at a start in two cases:** with `PrepareConfig.SkipSecretVersions` set, and when the secret changed before `Boot` first recorded its fingerprint. The process then can't check or open what the replicas with the other secret made, and they can't check or open what it makes.
- **A refused update or a failed load is logged at every poll** until the source is fixed. A refused or invalid update is an Error line, and a polling watcher's failed load a Warn line.
- **A version removed while the source still lists it comes back** at the next update, which counts as a rotation.
- **`Decode` can't tell a name from a secret made of letters, digits and underscores** that starts with a letter, such as a GitHub client secret, in hex, whose first character is a letter. Written under `env`, such a secret passes, and the first load's error shows it as the name of a variable that is not set.

## Design decisions

### A version's secret never changes

**Context:** An update could give a version the key manager holds another secret. The manager replaced the secret and kept the keys it had derived from the old one, so it signed with old keys for some purposes and new ones for others until it restarted, and replicas that started later disagreed with it.

**Options considered:**

- *Apply it, and remove the version's derived keys from the cache.* Every replica that gets the update agrees. But a new secret for a version in use makes everything under it unusable: sealed two-factor secrets and OAuth tokens can't be decrypted, token, session, and code hashes stop verifying, and passwords hashed with the old pepper fail.
- *Refuse it.* A key version names one secret, as in key management systems (Vault's transit engine, Google Tink, AWS KMS), and as a JWK `kid` names one key. Behemoth publishes its external keys under the version, so a changed secret would also change a published key under the same `kid`.

**Decision:** Refuse it, and the whole update with it. A changed secret for a version in use is almost always a mistake: a secret edited in place, or a store that returns its latest value under a fixed version. Refusing keeps the process serving with the keys it has, and the Error line tells the operator. `Boot` follows the same rule for a process that starts ([ADR-0016](../decisions/0016-retiring-a-version-of-the-master-secret.md)).

**Revisit if:** a deployment needs to replace a compromised secret without a new version. Then the data under it is lost anyway, and a forced apply that clears the cache would fit.

### A master secret has at least 32 bytes

**Context:** `KeyManagerConfig.MinSecretBytes` set the floor of a secret's length, 32 by default. A lower value was accepted, and a negative one turned the check off. A configuration could then run on a secret weaker than the 256-bit keys derived from it, and nothing at start said so.

**Options considered:**

- *Keep the floor configurable both ways.* A test could run on a published vector's short key. Every derived key would be as weak as the secret.
- *Let `MinSecretBytes` only raise the floor,* for every version.
- *Check the floor on the current version only,* so that an older, shorter version still verifies what it signed during a migration. A forged signature under that version would verify until the version was removed.

**Decision:** Let `MinSecretBytes` only raise the floor, for every version. An application that lowered it has to remove its shorter versions before it upgrades, and what was hashed, signed, or sealed under them stops verifying or opening. Only an application that set `MinSecretBytes` under 32 can hold such a version, since the default was always 32. The RFC 5869 test builds its key manager without the constructor's checks (`crypto/export_test.go`).

**Revisit if:** an application needs to keep a shorter version while it moves off it.

### `Decode` and `Config` check the form of a path and a name

**Context:** `Decode` refused a secret written straight under `client_secret`, and its errors showed no value. A secret written one level down, as `{env: <secret>}` or `{file: <secret>}`, passed, since any string could be a name or a path. The source's first load then failed, at the OAuth plugin's `Init`, and its error named the variable or the file, which was the secret. `Boot` returned that error, and an application logs it.

**Options considered:**

- *Refuse an `env` value that isn't a portable name of a variable* (`[A-Za-z_][A-Za-z0-9_]*`), with an error that doesn't show it. A secret with a `-`, a `.` or a `/`, such as Google's `GOCSPX-…`, is caught, and so is one that starts with a digit. A secret of letters, digits and underscores that starts with a letter is not. Kubernetes accepts names with `-` and `.`, which this refuses.
- *Refuse a `file` value that isn't an absolute path.* A secret rarely starts with `/`, so nearly every pasted secret is caught. Mounted secrets have absolute paths. A relative path also depends on the process's working directory, though a development setup may use one.
- *Leave the checks out,* and say in the API guide that the value under `env` or `file` is where the secret is, and that a failed load's error names it.

**Decision:** Both checks, in `Decode` and in `Config`. A path on Windows may also start with a slash or a backslash, on the current drive, so that a path such as `/run/secrets/google` is accepted on every platform. The API guide states both rules and the secrets that still pass as a name.

**Revisit if:** a deployment needs a variable whose name has a `-` or a `.`, or a relative path.

### A secret hashed under a version the key manager doesn't hold is refused

**Context:** For a version the key manager doesn't hold, `SecretHasher.Verify` returns the key manager's security error, `unknown_key_version`. The session, token, and code managers, and two-factor's recovery codes, returned it as it was, so a route answered `500`, and a session's cookie stayed: the client sent it with every request. Such rows outlive their version. Under ADR-0016, a retirement leaves the version's revoked and expired sessions, its used and expired tokens, its expired codes, and the sessions it ends itself, until `Store.Purge` removes them.

**Options considered:**

- *`Verify` returns false with no error,* as for a hash that doesn't match. Every caller refuses the secret, and nothing records why.
- *Each caller refuses the secret with a code of its own,* as the internal JWT verifier does with `unknown_signing_key`. Operators see the code in logs and metrics, and so do clients. It adds codes to the HTTP contract, `sessionIsGone` has to know the session one, and a one-time code would no longer answer `code_invalid` to every refusal.
- *Each caller refuses the secret as one that doesn't match, with the key manager's error as the cause.* The client gets the answer it gets for a wrong secret. A cause in `Original` reaches no log line or metric by itself, since `DomainError.Error()` is the outer message and `telemetry.ErrorFields` reads the outer code, so each caller writes the reason where an operator reads it.

**Decision:** The third. A session is refused as not found, which `Authenticate` turns into `session_invalid`, and `behemoth.session.validated` counts it with the reason `unknown_key_version`. A token is refused with `token_not_found` and a code with `code_invalid`, and the message of each names the version. A recovery code under such a version is passed over. When no code matches, the key manager's error is the cause of the `verifyFailed` event, whose `causeCode` is then `unknown_key_version`.

A password hash or a sealed value under such a version still fails with the key manager's error, which a route answers with `500`. Under ADR-0016, a retirement refuses while one is left under the version, unless it drops the hashes, so only a lost secret leaves one behind. For a password, a refusal would also tell the user that a right password was wrong, and count toward the lockout.

**Revisit if:** a client needs to treat a credential under a retired version differently from a wrong one. A code of its own, the second option, would then fit.

## Tests

| Test | File | Covers |
| --- | --- | --- |
| `TestEncryptorKnownAnswer` | `crypto/encryptor_test.go` | the `encrypt_at_rest` key of a known secret, and the ciphertext of a known nonce, plaintext, and associated data |
| `TestEncryptorBindsTheAssociatedData` | same | a ciphertext opens only with its associated data: another, a changed byte, a cut or extended one, or none are refused |
| `TestEncryptorRoundTrip` | same | plaintexts of any length come back, the length is 12 + n + 16, each ciphertext has its own nonce |
| `TestEncryptorRefusesAChangedCiphertext` | same | any byte changed, every cut, a byte added, nothing: `invalid_payload` or `short_cipher_length` |
| `TestEncryptorKeyVersions` | same | the old version opens what it sealed after a rotation, no other version does, an unknown version is refused |
| `TestEncryptorFailures` | same | a failing key manager or randomizer, a key AES can't use |
| `TestSecretHasherKnownAnswer` | `crypto/secret_hasher_test.go` | the hash of a known secret, the same hash twice |
| `TestSecretHasherVerify` | same | only the right secret and the exact hash verify |
| `TestSecretHasherKeyVersions` | same | an old hash verifies with its version after a rotation, with no other |
| `TestSecretHasherKeyFailure` | same | a failing key manager |
| `TestTokensAndCodesUnderAMissingKeyVersion` | `tests/store/missing_key_version_test.go` | a live and a used token, and a one-time code, made under a version the key manager no longer holds: `token_not_found` and `code_invalid`, with the key manager's error as the cause and the version in the message |
| `TestSignerKnownAnswer` | `crypto/signer_test.go` | the signature of a known payload by the cookie and the JWT signers |
| `TestSignerVerify` | same | another payload, any byte of the signature changed, a cut or longer signature, the other purpose's signature |
| `TestSignerKeyVersions` | same | an old signature verifies with its version after a rotation, with no other |
| `TestPrepareSigningFixesTheKey` | same | a prepared key keeps its key and version through a rotation |
| `TestSignerKeyFailure` | same | a failing key manager |
| `TestRandomizerLengths` | `crypto/randomizer_test.go` | the byte count, and the base64url length and alphabet |
| `TestRandomizerRefusesALengthThatIsNotPositive` | same | zero and a negative length are errors, not a panic |
| `TestRandomizerOutputVaries` | same | no repeated value, about half the bits set |
| `TestRandomizerReadFailure` | same | a failed or short read of `crypto/rand` |
| `TestPollingWatcherReportsEachLoad` | `crypto/polling_watcher_test.go` | each load is reported, a change within an interval |
| `TestPollingWatcherSkipsAFailedLoad` | same | a failed load is not reported, the next good one is |
| `TestPollingWatcherLogsEachFailedLoad` | same | each failed load is a Warn line with its error, the interval, and the `crypto` component; a load that works logs nothing |
| `TestPollingWatcherReturnsWhenItsContextIsDone` | same | `Watch` blocks while its context is live, and returns nil once it is done |
| `TestPollingWatcherEndsALoadInProgress` | same | a load that hangs ends with the context, `Watch` still returns nil, and the load is neither reported nor logged |
| `TestPollingWatcherRefusesAnIntervalThatIsNotPositive` | same | a configuration error, returned at once, and nothing polls |
| `TestKeyManagerRotatesThroughAPollingWatcher` | same | a rotation is picked up and audited once, polls that find nothing new are not |
| `TestKeyManagerLogsTheFailedLoadsOfItsSource` | `crypto/source_telemetry_test.go` | a `PollingWatcher` without a telemetry logs through the key manager's, and one with its own keeps it |
| `TestSourceWithTelemetryKeepsAnEmbeddingSource` | same | a source that embeds one with `WithTelemetry` is still the one that is loaded |
| `TestKeyManagerWatchRunsTheSourcesWatch` | `crypto/watch_test.go` | the constructor starts no watch; `Watch` blocks while the source's watch runs, and returns nil after it once the context is done |
| `TestKeyManagerWatchReturnsAtOnceOverAPlainSource` | same | over a source that can't be watched, `Watch` returns nil at once |
| `TestKeyManagerWatchReturnsTheSourcesError` | same | the error of a source's watch that stops is returned, with one Warn line |
| `TestKeyManagerWatchReportsARotation` | same | a rotation and a rollback the source's watch reports reach `OnRotation`'s function before the watch takes the next update |
| `TestServicesWatchRunsTheKeyManagersWatch` | same | `New` starts no watch; `Services.Watch` runs the key manager's watch until the context is done |
| `TestServicesWatchReturnsAtOnceWithAnotherKeyManager` | same | with a key manager `New` did not build, `Services.Watch` returns nil at once |
| `TestServicesWatchableOnlyOverAWatchableSource` | same | `Services.Watchable` is true only for the key manager `New` built, over a source that can be watched |
| `TestCloseRightAfterBootNamesNothing` | `tests/engine/instance_test.go` | over a static secret, `Boot` starts no watch, and a `Close` right after it names none, over 100 runs |
| `TestBootSummarySaysTheSecretIsWatched` | same | over a source that can be watched, `Boot` starts the watch and its summary line says so |
| `TestDefaultKeyManager_CurrentDuringRotation` | `crypto/key_manager_test.go` | the key and the version `Current` returns agree while rotations run; with `-race`, no unlocked read |
| `TestDefaultKeyManager_UpdateThatChangesNothing` | same | an update that changes nothing is neither logged nor audited |
| `TestDefaultKeyManager_OnRotation` | same | the functions run in order after a rotation, with the added versions and the current one, and can read the key manager; a rollback adds none; an update that changes nothing or is refused calls none; each function gets its own copy |
| `TestDefaultKeyManager_RefusesANewSecretForAHeldVersion` | same | an update that changes a held version's secret is refused whole, with an Error line that does not carry the secret, also when it adds a version or moves the current one |
| `TestNewDefaultKeyManager_SecretFloor` | same | a secret under the floor is refused, at 32 by default and at a raised floor; an empty secret is refused as empty; a floor under 32, negative included, is a configuration error, and the source is not loaded |
| `TestDefaultKeyManager_RefusesAVersionUnder1` | same | version 0 or a negative version is a configuration error at the first load; an update that holds one is logged at Error and changes nothing |
| `TestNewDefaultKeyManager_ReportsTheSourcesError` | same | a first load that fails is a configuration error that ends with the source's error, and wraps it |
| `TestDefaultKeyManager_RefusesAShortSecretInAnUpdate` | same | an update with a version under the floor, the default one or a raised one, or with an empty version, is refused whole, with an Error line that gives the reason |
| `TestSealKnownAnswer`, `TestSealIsBoundToItsOwnerAndPurpose` | `tests/store/seal_test.go` | the sealed form of a known value and binding, which pins the encoding; another owner or purpose is refused; a binding without both fields is an error |
| `TestDirReadsEachVersionAndTheCurrentOne` | `secretsource/dir_test.go` | each version under its number and the current one; one trailing newline removed, and only one; dot names skipped; a file its group can read is read |
| `TestDirRefuses` | same | a wrong setting, a missing directory or `current`, a secret in `current`, a current version without a file, no version, a name that is not a version, a directory, an empty file, and a file others can read: configuration errors that name the file and hold no part of a secret |
| `TestDirReadsCurrentFirst` | same | an update that lands after the first read of a load adds versions, and the load keeps the current version it read |
| `TestDirReadsAKubernetesMount` | same | a mount laid out as the kubelet does it is read through its links, and the mode checked is the one of the file a link leads to |
| `TestDirRotatesWithoutARestart` | same | the rotation test of ADR-0015: over such a mount, a staged version and then a new current one are picked up; the key manager signs with the new secret and still verifies what the old one signed |
| `TestDirWatchLogsAFailedLoad` | same | a failed load of `Watch` is a Warn line through the `Dir`'s telemetry, with the file in the error; the first load that works is reported |
| `TestDirWithTelemetry` | same | a `Dir` from `Decode` takes the telemetry it is given, and one with its own keeps it |
| `TestDirWatchUsesTheDefaultInterval` | same | a zero `Interval` means 30 seconds, not an error |
| `TestEnvReadsTheVersionsAndTheCurrentOne`, `TestEnvReadsTheEnvironmentByDefault` | `secretsource/env_test.go` | the entries, with spaces around them, and the current version; `os.LookupEnv` without `Lookup` |
| `TestEnvRefuses` | same | missing names, unset or empty variables, an empty entry, an entry without a version, version zero or with a leading zero, an empty secret, a version twice, a secret in the current variable, and a current version not held: configuration errors that name the variable and hold no part of a secret |
| `TestVariableReadsOneSecret`, `TestVariableRefuses` | same | the value as version 1, from `Lookup` or the environment; no name, unset, and empty are refused |
| `TestFileReadsOneSecret`, `TestFileRefuses` | `secretsource/file_test.go` | the content as version 1, without one trailing newline; no path, a missing file, an empty file, a directory, and a file others can read are refused |
| `TestConfigNamesTheSource` | `secretsource/config_test.go` | a section with `dir`, with and without `interval`, gives a `Dir` with the telemetry given, which a key manager can watch; one with `env` gives an `Env` |
| `TestConfigRefuses` | same | no source, both, a relative path, a negative interval, an interval with `env`, one name missing, a name in another form, and one variable for both: configuration errors that hold no part of a secret, from `Validate` and from `Source` |
| `TestConfigReadsNothing` | same | a directory that doesn't exist fails the first load, not `Source` |
| `TestBootReadsTheMasterSecretFromAFile` | `tests/engine/config_file_test.go` | `Boot` over a section that names a directory; a staged version, then a new current one, reach the running instance, and a read that fails is logged |
| `TestDecodeBuildsTheSource` | `secretsource/decode_test.go` | `{file: <path>}` gives a `File`, `{dir: <path>}` a `Dir`, and `{env: <variable>}` a `Variable`, in each kind of map that YAML, TOML and JSON libraries return; an absolute path of the platform the test runs on, and a name in lower case, are accepted |
| `TestDecodeRefuses` | same | a string, a number, a boolean, a list, null, an empty map, more than one key, any other key, a value under `file`, `dir` or `env` that is not a string or is empty, a relative path, and a secret under `file`, `dir` or `env`; each message is exact, so it shows no value from the file, and a map with another key gives the same error whatever order the map lists its keys in |
| `TestDecodeChecksTheName` | same | a name with the first and the last character of each range it allows is accepted; one with a character just outside a range, a space, a NUL, or a letter outside ASCII, first or last, is refused, and so is one that starts with `0` or `9` |
| `TestDecodeNamesTheKey` | same | through `config.Decode`, the error names the key that holds the refused value, such as `providers[1].client_secret` |
| `TestBuildPluginsReadsTheClientSecrets` | `tests/engine/client_secret_test.go` | Google built from a file with its client secret in a file, and GitHub with its secret in a variable; each token request carries what its source holds at that moment, so a new secret in the file needs no restart |
| `TestAClientSecretInADirectory` | same | Google's client secret in a directory: each token request carries the current version, and a staged one waits until `current` names it |
| `TestPostersSignUnderEachVersionOfADirectory` | `messaging/post_test.go` | both posters over a directory: while it holds two versions, a receiver with either accepts each message |
| `TestOpenReadsTheCurrentVersionOfADirectory` | `storage/database/open_test.go` | a DSN in a directory is the current version's, not the highest's |
| `TestBootRefusesAMissingClientSecret` | `tests/engine/client_secret_test.go` | `BuildPlugins` reads no secret, and a missing file stops `Boot` with a configuration error that names the field and the file |
| `TestGenerateEncodesItsRandomBytes` | `internal/secretcmd/secretcmd_test.go` | `behemoth secret generate` prints the first 32 bytes of its random source as 64 lowercase hex characters and a newline |
| `TestGenerateEncodesAWebhookSecret` | same | with `-webhook`, the same 32 bytes as `whsec_` and standard base64 |
| `TestGenerateFeedsAWebhook` | same | a webhook secret from the command, read from a file, signs a message that `webhook.Verify` accepts |
| `TestGenerateReportsAFailure` | same | a random source that fails or gives fewer than 32 bytes, and a refused write, exit with 1; the error holds no part of the secret, and a failed read prints nothing |
| `TestGenerateFeedsTheSources` | same | two secrets from the command load into the key manager through `Dir` and `File`, newline included, and through `Env` |
| `TestHMACSHA256_RFC4231` | `crypto/vectors_test.go` | the signer's and the secret hasher's HMAC-SHA256 under RFC 4231's keys, test cases 1 to 4, 6, and 7 |
| `TestKeyManagerDerivesWithHKDF_RFC5869` | same | the key manager's HKDF-SHA256 with RFC 5869's test case 3, the one without a salt. Its input key is 22 bytes, so the test builds the key manager without `NewDefaultKeyManager`'s checks |
| `TestDerivedKeySetSigns_RFC8032` | same | the derived key set's Ed25519 public keys and signatures for RFC 8032's tests 1 to 3 and RFC 8037's appendix A.4 |
| `TestWycheproofAESGCM` | `tests/crypto/wycheproof_test.go` | the encryptor's sealed form and opening for Wycheproof's AES-256-GCM vectors with a 12-byte nonce and a 16-byte tag; an invalid one is refused with `invalid_payload` |

The known answers of the tests not named after an RFC or Wycheproof were computed with Python's standard library (`hmac`, `hashlib`, and an HKDF checked against RFC 5869 test case 3) and its `cryptography` package for AES-GCM. The others run published vectors through the services. Some published vectors have nothing to check here: RFC 5869's cases 1 and 2 have a salt, which the key manager does not use, RFC 4231's case 5 truncates the output, and Behemoth uses no HMAC-SHA512. The Wycheproof files are in `tests/crypto/testdata/wycheproof`, outside the module applications download.
