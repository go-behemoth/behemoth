# Accounts

This page explains the `accounts` table: how a row holds a password or a provider's tokens, what each store operation does with it, and how a database whose `users` table still has a `password_hash` moves to it. [`sealed_columns.md`](sealed_columns.md) explains the encryption of the tokens.

```go
type Account struct {
	Extension
	ID         string
	UserID     string
	ProviderID string // "credential" | "google" | ...
	AccountID  string // the provider's id for the user; for "credential", the user id

	PasswordHash string // "credential" only

	AccessToken           string
	RefreshToken          string
	IDToken               string
	AccessTokenExpiresAt  *time.Time
	RefreshTokenExpiresAt *time.Time
	Scope                 string

	CreatedAt time.Time
	UpdatedAt time.Time
}
```

- Uniqueness: the unique index `uq_accounts_provider_account` covers `(provider_id, account_id)`. Creating a second account with the same pair is a `DuplicateKey` error.
- The credential account: `models.ProviderCredential` is `"credential"`. Its `AccountID` is the user's own id, so the email/password plugin finds it with `Store.FindAccount(ctx, models.ProviderCredential, user.ID)`.
- A user without a credential account signed up through an OAuth provider only and has no password. Sign-in answers them exactly like a wrong password, runs the same dummy hash for timing, and fires the failed hook with code `no_credential_account`.
- JSON: `PasswordHash` and the three tokens are tagged `json:"-"`. Handlers return models as JSON, and these must never be in a response.

## Secret columns

`models.AccountSecretColumns` names the columns encrypted at rest: `access_token`, `refresh_token`, `id_token`. `password_hash` is not in the list: it is already a one-way hash.

The store is the only place that encrypts and decrypts them. The rule is:

| Where | Form of the token |
|---|---|
| An `Account` the caller passes to or gets from the store | plaintext |
| The row in the database | sealed |
| The row or model a data hook receives | sealed |

## What each store operation does

Each store operation behaves as follows:

- `CreateAccount` assigns the id and timestamps, seals each non-empty token, and inserts. The caller's `Account` holds the plaintext again when the call returns, whether it succeeded or failed.
- `FindAccountByID`, `FindAccount`, `ListAccountsForUser` open the tokens on a copy of the stored model and return the copy. The copy matters: the stored model may already have been handed to an after-hook, which must keep seeing the sealed form.
- `UpdateAccount` takes token columns in plaintext in the changes map. It seals them before the before-update hook runs. A value of `""` or `nil` clears the column to `NULL`. A non-string value is a validation error. The caller's map is not modified.
- `DeleteAccount` deletes by id.
- `DeleteAccountIf` deletes one account of a user if a function accepts the accounts that are left. The OAuth plugin's unlink uses it to keep the user's last way to sign in. In one transaction, it writes `updated_at` on every account of the user, deletes the account, lists the others, and calls the function. An error from the function rolls everything back.
- `CountCredentialAccountsWithHash` and `DeleteCredentialAccountsWithHash` select the credential accounts whose password hash contains a piece of text, with `OpContains`, which matches it literally. The email and password plugin counts and drops the hashes of a key version with them. An empty piece is a validation error, since it would match every hash. The delete fires no data hook, as `DeleteAccount` doesn't.

`DeleteAccountIf` locks the user's accounts, with the write to `updated_at`. Without a lock, two calls for one user can each count the account that the other one is deleting, because on PostgreSQL, MySQL, and MongoDB, two deletes of different rows don't wait on each other. A lock on the user's row can deadlock with `DeleteUser`, which deletes the accounts before it writes that row. A test ran each lock 60 times during a deletion of the user (2026-12-25). With the user's row, 55 runs deadlocked on PostgreSQL and 30 on MySQL. With the accounts, none did. The write selects the accounts by `user_id`, as `DeleteUser` does, because on MySQL a selection by primary key also deadlocked with the deletion.

On SQL Server, two calls can still deadlock. The database then undoes the transaction of one, which can take it a few seconds, and `DeleteAccountIf` runs that transaction again.

## The encryptor is required for tokens

`store.WithEncryptor(e)` supplies the encryptor. `Boot` passes `Crypto.AtRest`.

A store built without an encryptor returns a configuration error when asked to write or read a token. It never falls back to storing plaintext. Accounts with no tokens, such as credential accounts, work without one.

A stored value that is not a valid sealed string, or whose ciphertext is truncated or tampered with, is a security error from `open`. It is not a panic.

## Moving `password_hash` from `users` to `accounts`

`users.password_hash` no longer exists in the declared schema. The hash now lives in `accounts.password_hash` on the user's credential account.

On a database created before this change, every existing user's hash is still in `users.password_hash`, and no credential account exists for them. Two things follow:

- Until the hashes are copied, existing users cannot sign in with a password: sign-in looks for a credential account and finds none.
- The migration planner sees `password_hash` as a live column that is no longer declared and raises a plan issue offering to drop it. Choosing "Drop column" before the copy destroys every password.

The planner never drops the column on its own. A drop is a plan issue with two options ("Drop column", "Leave as-is"), and the drop operation must be confirmed.

### Order of operations

Move `password_hash` in this order:

1. Generate and apply the migration that creates `accounts`. Resolve the `password_hash` issue as **Leave as-is**.
2. Copy the hashes into credential accounts (below).
3. Check that the number of credential accounts equals the number of users that had a hash.
4. Deploy the code that reads the hash from accounts.
5. In a later migration, resolve the issue as **Drop column**.

Steps 2 and 4 must not be far apart. A user who signs up through the old code after the copy has a hash in `users` and no account. Either run the copy again just before step 5 (it is idempotent as written below) or stop sign-ups during the switch.

### The copy

The migration system has no data operation. `SchemaOperation` kinds are all schema changes, and a `CustomMigration` is made of the same kinds, so the copy cannot be expressed as a Behemoth migration today. It is run as SQL against the database.

The statement below was checked on SQLite only (it copies the hashes and a second run inserts nothing). Test it on a copy of the real database before running it in production:

```sql
INSERT INTO accounts (id, user_id, provider_id, account_id, password_hash, created_at, updated_at)
SELECT u.id, u.id, 'credential', u.id, u.password_hash, u.created_at, u.updated_at
FROM users u
WHERE u.password_hash IS NOT NULL
  AND u.password_hash <> ''
  AND NOT EXISTS (
    SELECT 1 FROM accounts a
    WHERE a.provider_id = 'credential' AND a.account_id = u.id
  );
```

- The account's `id` reuses the user's id. It only has to be a unique string of at most 36 characters, and this avoids a database-specific UUID function.
- `account_id` is the user id, which is what the plugin looks up.
- The names above are canonical. If the application maps physical table or column names through the resolver, use the physical ones.
- The hash string is copied unchanged. It is a self-describing Argon2id string, so it verifies the same from its new location.
