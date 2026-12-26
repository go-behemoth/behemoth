# Core models

This page explains the tables that Behemoth's core owns: which models exist and where they are defined, how a model, its column constants, and its table declaration stay in step, and what a client sees of a model. These pages cover the rest:

| Page | What it explains |
| --- | --- |
| [`accounts.md`](accounts.md) | Passwords and provider tokens, and the move of `users.password_hash` |
| [`sealed_columns.md`](sealed_columns.md) | The encryption of a column, the `secret_versions` table, and the retirement of a version |
| [`data_hook_transactions.md`](data_hook_transactions.md) | Data hooks inside the transaction of the write that fires them, and callbacks after the commit |
| [`contributed_columns.md`](contributed_columns.md) | Columns that a plugin or an application adds to a table |

The code lives in:

- `models/`: one file per model, plus `schema.go` (table declarations) and `extension.go` (contributed columns)
- `store/`: the typed operations on those models; `seal.go` holds the at-rest encryption
- `engine/init.go`: `CoreDeclareSchema` and `CoreDeclareSecretVersions`, which declare the tables, and `Boot`, which builds the store
- `crypto/contracts.go`: the crypto contracts the store uses (`Encryptor`)

The rate limiter that writes `rate_limits` is described in [`../ratelimit/rate_limiter.md`](../ratelimit/rate_limiter.md).

## What exists

| Table | Model | Definition | Declared by core | Store operations |
|---|---|---|---|---|
| `users` | `models.User` | `models/user.go` | yes | `store/users.go` |
| `accounts` | `models.Account` | `models/account.go` | yes | `store/accounts.go` |
| `sessions` | `models.Session` | `models/session.go` | yes | `store/sessions.go` |
| `tokens` | `models.Token` | `models/token.go` | yes | `store/tokens.go` |
| `rate_limits` | `models.RateLimit` | `models/rate_limit.go` | yes | `store/rate_limits.go` |
| `reserved_values` | `models.ReservedValue` | `models/reserved_value.go` | yes | `store/reserved_values.go` |
| `secret_versions` | `models.SecretVersion` | `models/secret_version.go` | unless `PrepareConfig.SkipSecretVersions` is set | `store/secret_versions.go` |

What each one is for:

- `users`: who signs in: id, unique email, profile fields, `email_verified`. It holds no credential.
- `accounts`: how a user signs in. One row per `(provider_id, account_id)`: the `"credential"` provider carries the password hash, an OAuth provider carries its tokens.
- `sessions`: one row per issued session, looked up by the hash of its token. `factors` holds what its sign-in proved, separated by spaces, and `Promote` appends the second factor ([ADR-0009](../decisions/0009-recording-the-factors-of-a-session.md)). `version` counts the row's updates: `Store.UpdateSessionAt`, the store's only update of a session, guards each one on the version it read and writes the next, so that the session cache keeps the newest copy of a session ([ADR-0011](../decisions/0011-ordering-session-cache-writes-by-row-version.md)). The session manager takes every session time from the store's clock (`Store.Now`), in UTC. The session limit compares `expires_at` in the database, and SQLite stores a time as text with its zone, so expiries stamped in local time would compare wrongly there. `Store.PurgeExpiredSessions` compares `expires_at` in the database too, through `idx_sessions_expires_at`.
- `tokens`: the verification table. It is generic by `Kind` (email verification, password reset, magic link, API key), so there is no separate `verifications` table. The token manager takes its times from `Store.Now`, for the reason given for `sessions`. A kind with no TTL is stored with a NULL `expires_at`: a zero time would match every "expired before" comparison, so the purge would remove a live API key, and MySQL refuses the zero date its driver sends for it. `Store.PurgeExpiredTokens` removes the rows that expired before its cutoff through `idx_tokens_expires_at`, and the rows with no expiry once they are consumed or revoked.
- `rate_limits`: fixed-window counters, used only when rate limiting has no key-value store to count in.
- `reserved_values`: a value of a unique `users` column kept for the user who gave it up, until an expiry. One row per `(column_name, column_value)`. The email change flow keeps the old address there while its revert link works ([`../plugins/emailverification.md`](../plugins/emailverification.md)). The store does not check it on every write: the plugin that reserves a column's values refuses them from its data handlers with `Store.CheckReservedValue`, which answers the column's taken conflict. The table is generic over the column so that the username plugin can reserve released usernames the same way (`docs/ongoing.md`, L8).
- `secret_versions`: one row per version of the master secret the application held, keyed by the version's number, which the database doesn't generate. `retired_at` is null until the version retires. Until then, values may still depend on the version, so it has to stay in the secret source ([ADR-0016](../decisions/0016-retiring-a-version-of-the-master-secret.md)). `Boot` records each version the key manager holds, and records them again after each rotation. `Instance.RetireVersion` marks a version retired ([`sealed_columns.md`](sealed_columns.md#instanceretireversion)). See [Secret versions](sealed_columns.md#secret-versions).

`sessions`, `accounts`, and `reserved_values` each declare a cascading foreign key to `users`, so deleting a user removes them.

## How a model is put together

Every model in `models/` follows the same four-part shape. `models/session.go` is the reference.

The four parts are:

1. Column constants: the table name and every column name are constants (`SessionTable`, `SessionUserID`, ...). They are canonical names: the `SchemaResolver` maps them to physical ones.
2. The struct, with `ToMap` and `FromMap`: `ToMap` is the row that gets written; `FromMap` reads a row back. Both use the constants.
3. The own-column set: `sessionColumns`, `accountColumns`, and so on list the columns the model itself has.
4. The table declaration: `models/schema.go` has one function per table (`SessionTableSchema()`), built from the same constants, with indexes and foreign keys.

`TestDeclaredTablesMatchModels` in `models/schema_test.go` compares the declaration, the own-column set, and the keys of `ToMap`. A new model is added to that test's table.

### Contributed columns

A plugin or the application may add a column to a core table (`Registry.ExtendColumn`). A model that embeds `models.Extension` carries those values in `Extra`: `FromMap` puts every column that is not in the own-column set there, and `ToMap` merges them back. Typed access goes through `schema.Field`.

`User`, `Account`, `Session`, and `Token` embed `Extension`. `RateLimit` does not: it is an internal counter, and a column contributed to it would be ignored.

A column declared `Unique`, core's or contributed, gets a conflict code: `<column>_taken`, or its `ConflictCode`. When a write through the store gives it a value another row holds, the store answers `409` with that code instead of the duplicate key error, whichever flow wrote the row. `users.email` is `email_taken`, the username plugin's column `username_taken`. [`../database/adapters/unique_keys.md`](../database/adapters/unique_keys.md) explains how the store learns which column was taken.

### What a client sees: public columns

A model has two serializations, and neither is what a route should send:

| Serialization | Shape | Used for |
| --- | --- | --- |
| `ToMap()` | flat, every column, contributed ones merged in | writing rows, hook payloads |
| `encoding/json` | the struct's fields, with every contributed column under `"extra"` (the tag on `Extension.Extra`) | the session cache, key-value tokens |

Both carry every column. A route answers with a third form, `AuthContext.Public.Of(model)`, which is `ToMap()` reduced to the columns the table declares public:

1. `schema.Column` has a `Public` flag. It is false unless the declarer sets it, for a table's own columns and for a contribution alike.
2. `models.UserTableSchema` marks the eight user columns. No other core table marks any.
3. `Boot` builds `schema.NewPublicView(app.Schemas.All())`: for each merged table, the public columns by name.
4. `Of(m)` calls `m.ToMap()`, keeps the public columns of `m.SchemaName()`, and passes each value through `schema.Normalize`.

`schema.Normalize(col, raw)` returns a value as the type its column declares. Contributed columns reach the model as the driver returned them (`schema.Field` exists for the same reason), so without it a public boolean would be `1` in a response from SQLite and `true` from PostgreSQL. A value it can't convert is passed through.

| Model | `Of` returns |
| --- | --- |
| a user | the eight core columns, plus the contributed columns marked `Public` |
| a session, an account, a token | an empty map: their tables declare nothing public |
| a model whose table was not declared | a configuration error |

The routes that return a user (`WriteSignIn`, sign-up, the two verify routes, the email change confirm) all go through it.

The flag works as follows:

- `Public` has the tag `json:"-"`. Schema snapshots and migration files are JSON of `schema.Table`, and the differ's `columnsEqual` compares named fields. The flag appears in neither, so marking a column plans nothing and does not change a stored snapshot.
- The model's own JSON is unchanged. `Extension.Extra` still serializes every contributed column. The session cache depends on that: a cached session has to come back with all its columns.

### Declaration

`CoreDeclareSchema` declares core's tables (`users`, `sessions`, `tokens`, `accounts`, `rate_limits`, `audit_log`, `verification_codes`, and `reserved_values`) under owner `"core"` during `Prepare`, before any plugin declares. `CoreDeclareSecretVersions` then declares `secret_versions` under the same owner, unless `PrepareConfig.SkipSecretVersions` is set. It is a function of its own so that the setting needs no parameter on `CoreDeclareSchema`, and `PreparedApp.SkipSecretVersions` carries the setting to `Boot`. `rate_limits` is declared whether or not a key-value store is configured, because `Prepare` runs without a live connection and cannot know. With a key-value store that counts natively, the table exists and stays empty.

Adding a table to `CoreDeclareSchema` or `CoreDeclareSecretVersions`, or removing one, changes the name of the first migration of an application without plugins. `TestLauncherRunsAnApplication` (`cmd/behemoth/main_test.go`) checks that name, `0001_create_accounts_and_8_more.json` for the nine tables above: the first table and the count of the others. Update its `migrationName` and the list above in the same change. `cli/cli_test.go`, `docs/api/cli.md`, `examples/cli/main.go`, and `examples/cli/README.md` carry the name for an application with one table of its own (`0001_create_accounts_and_9_more`), and `docs/api/cli.md` the operation count of `examples/cli`: update them too.

### NULL versus empty

`Account.ToMap` writes an empty string or a nil time as `NULL` (`nullIfEmpty`, `nullIfNil`). `User` and `Session` write empty strings as empty strings. For `Account` the distinction matters: a missing token must be `NULL`, not an encrypted empty string.

## Invariants

These invariants hold:

- The table declaration, the own-column set, and the keys that `ToMap` returns list the same columns. When they differ, a write leaves a column out, or names one that the table doesn't have.

## Design decisions

[ADR-0025](../decisions/0025-storing-models.md) holds these decisions:

- Data hooks run inside the write's transaction
- After-commit data hooks use an in-memory queue
- A client sees public columns, and a column is private unless declared public
- Core tables through the store is a convention, not an enforced rule
- Plugins write their own tables through the adapter

[ADR-0026](../decisions/0026-running-hooks.md) holds the decision *An undeclared hook point is a configuration error, not a panic*.
