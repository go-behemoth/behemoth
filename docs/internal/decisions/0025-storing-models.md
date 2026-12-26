# 0025. Write core tables through the store, inside one transaction with their hooks

- **Status:** Proposed
- **Date:** 2026-12-26. Each decision was made earlier, when its component was built.
- **Affects:** `models`, `schema`, `store`, `dispatch`, `httpapi`, the storage adapters

## Context and problem

Core owns the tables that hold users, accounts, sessions, and tokens. Plugins add columns to them, react to writes, and own tables of their own. An application chooses one of seven database adapters, and a write has to mean the same on each.

This record holds the decisions about what a model is, which path a write takes, what runs inside its transaction, and what each adapter has to guarantee. [`models.md`](../models/models.md) and [`6. Data Hooks.md`](../hooks/6.%20Data%20Hooks.md) describe the result.

## Decision drivers

In priority order:

1. A row and the rows that plugins add to it commit or roll back together.
2. No secret and no private column leaves by accident.
3. A write behaves the same on every database.
4. Plugins can do their work without a change in core.

## Decisions

### One model per core table, with extensions

**Context:** An application could replace the user model with its own. That served two uses: keeping an existing `User` struct and table, and handling a column whose type the driver can't map.

**Options considered:**

- *Custom models.* An application keeps its own type. A custom model knows its own fields and not the columns that plugins contribute, such as `two_factor_enabled`, so it needs an extension mechanism as well. Core and plugins read user fields through a `UserModel` interface with an accessor per field, and assert types on every store call.
- *One canonical model per table, with extensions.* Plugins get a concrete type. An application's extra columns become contributions with typed field keys, and a column with an unusual type gets a codec of its own. An application that wants its own type wraps the model or converts at its boundary.

**Decision:** Chosen - one canonical model per core table, with extensions (`models.Extension`), typed field keys (`schema.Field[T]`), and a codec per column. `behemoth.User`, `AuthContext.User`, `models.UserFactory`, and the user-model fields of the old configuration structs are removed. Code that needs the ID of any model, such as the audit subjects, reads `Model.PrimaryKeyField()`.

**Revisit if:** applications can't adopt an existing users table because its primary key is not a string. `models.User.ID` is one, and core tables refer to users by it.

### Data hooks run inside the write's transaction

**Context:** `data.user.afterCreate` ran at the point of the insert. Inside sign-up's transaction it could act on a user that the account insert then rolled back, it could not reach the transaction to write related rows, and its error was logged and ignored. The after hook was neither a reliable "the row is committed" signal nor a usable part of the write.

**Options considered:**

- *After hooks fire after commit.* Gives a reliable "committed" signal. A handler can no longer fail the write or add rows atomically, and the store has to queue hooks until the outermost transaction commits.
- *After hooks stay as they were, with a documented warning.* No code change. Handlers still can't write in the transaction or abort, so the only safe handler is one that does nothing durable.
- *Before and after hooks both run inside the transaction, and an after-hook error rolls back.* A handler can add related rows atomically and veto the write. Handlers must avoid work a rollback can't undo, and the dispatcher needs an after-dispatch that returns errors.

**Decision:** Chosen - before and after hooks both run inside the transaction, and an after-hook error rolls back. It matches what a data hook is for, plugins adding their own rows and columns to a write, and it gives after hooks a contract that is the same inside and outside a caller's transaction. Irreversible side effects belong in the after points of a flow, which fire after commit. Those hooks keep the log-and-continue behaviour.

**Revisit if:** this contract proves too strict for common handlers. Work that must not fail the write has its own points now (`data.user.created`, see the next decision).

### After-commit data hooks use an in-memory queue

**Context:** The after hook inside the transaction can't mean "this row is committed", and the after points of the flows cover one flow each. With OAuth, users are created by more than one flow, and a plugin that reacts to every new user would have to know all of them. Data points also could not be audited.

**Options considered:**

- *Fire after the single write.* Simple, but wrong inside a caller's transaction: sign-up's user would be reported before the account insert that can still roll it back.
- *An in-memory queue on the outermost transaction, run after commit.* Correct for nested writes and cheap. A process that stops between the commit and the callbacks loses them. This is what better-auth's `queueAfterTransactionHook`, Rails' `after_commit` and Django's `transaction.on_commit` do.
- *A transactional outbox in core.* The event is a row written in the same transaction, and a worker delivers it at least once. Nothing is lost on a crash. Core would own a table, a worker, retries, and cleanup, and every handler would have to be idempotent.

**Decision:** Chosen - the in-memory queue, documented as best effort. It covers the common uses (emails, stats, cache updates). An application that needs guaranteed delivery writes its own outbox row from `data.user.afterCreate` through `HookContext.Tx`, which is atomic with the user row, and runs its own worker. The API docs describe that recipe.

**Revisit if:** core features need guaranteed delivery themselves (for example an audit log that must not miss a write). An outbox in core would then be justified.

**Since then:** the `webhooks` plugin was built with an outbox of its own (2026-12-24). It writes its rows from `data.user.afterCreate`, `afterUpdate`, and `afterDelete`, as in the recipe above, so core still has none. [Its page](../plugins/webhooks_events.md#the-outbox-belongs-to-the-plugin) has the reasons.

### A client sees public columns, and a column is private unless declared public

**Context:** The routes encoded `models.User` directly, and its `Extension` serialized every contributed column under `"extra"`. A plugin that added a column no client should see (a risk note, a billing id) had it returned by sign-up, sign-in, and the verify routes.

**Options considered:**

- *Filter in `Extension`'s JSON.* No route changes. The session cache and key-value tokens use the same encoding, so a cached session would lose its private columns, and a model can't see the schema while it is being marshalled.
- *Return core columns only; plugins add fields to responses themselves.* Nothing to leak. Every plugin with a public column would need a way into every response that carries a user.
- *A flag on the column and a view built at the response.* The plugin decides where it already declares the column. Routes have to answer with the view and not with the model.
- *Public unless marked private.* Less to write. A forgotten flag leaks.

**Decision:** Chosen - the flag on the column, with private as the default, and a `PublicView` on the `AuthContext`. The view is flat, like `ToMap`, so a response names a column the way a request does and the `extra` nesting is gone from responses.

**Revisit if:** a column has to be visible to some viewers and not others (an admin listing). `PublicView` is an interface so that a per-request decision can wrap the schema's; nothing does yet.

### Core tables through the store is a convention, not an enforced rule

**Context:** `Store.DB()` and `AuthContext.DB` give plugins the raw adapter. A write to `users`, `accounts`, `sessions`, or `tokens` through it skips everything the store and the managers add. The most serious case is an OAuth token stored in plaintext, which nothing reports at write time.

**Options considered:**

- *A wrapper `Database` that rejects writes to core-owned tables.* The schema registry knows each table's owner, so the wrapper is cheap to build and turns a silent mistake into an error. It also blocks legitimate direct writes (a backfill, an import, a maintenance job that must not fire hooks), and it fixes the set of protected steps in code. Sealing may become optional per configuration later, and a plugin can already avoid the sensitive tables by using the managers.
- *Keep it a convention and document exactly what a direct write skips.* No code, and the plugin author decides per write. A plugin that ignores the documentation can still store a token in plaintext.

**Decision:** Chosen - the convention. Plugin authors are expected to use the store for core tables and the managers for sessions and tokens, and `docs/api/core-tables.md` lists per table what a direct write skips so that the choice is an informed one. `Store.DB` and `AuthContext.DB` carry the same warning in their doc comments.

**Revisit if:** direct writes to core tables become a recurring source of bugs or of plaintext secrets in third-party plugins. The wrapper could then be offered as an opt-in (`BootConfig`), or limited to the columns that are sealed.

### Plugins write their own tables through the adapter

**Context:** A data hook runs inside the write's transaction, but `Store` only had typed operations for core tables. A plugin that owns a table could not write it inside the transaction, so the convention of the previous decision could not be followed for the tables plugins care most about. Plugins such as a dashboard or an audit log also need to read every table.

**Options considered:**

- *Generic `Create`/`Update`/`Find` on `Store` for any declared model.* Keeps one door to the database. It re-implements the adapter interface one level up, and the generic methods would have to decide per table whether hooks, sealing, and normalization apply.
- *Expose the adapter: `Store.DB()`.* One accessor, no new API to maintain, and plugins get the full `behemoth.Database` they already have as `AuthContext.DB`. The store is no longer the only path to core tables, so their invariants rest on a convention.

**Decision:** Chosen - expose the adapter. `AuthContext.DB` was already public, so the store was never an enforced boundary; what was missing was the transaction-bound adapter. The store stays the owner of core tables' rules, and the convention (core tables through the store, own tables through the adapter) is documented in the package doc, on `Store.DB` and in the API docs.

**Revisit if:** plugins writing core tables through the adapter becomes a recurring source of bugs. A wrapper adapter that rejects writes to core tables would then enforce the convention.

### The store deletes a user's rows itself and does not rely on the cascade

**Context:** `Store.DeleteUser` deleted the user row and left sessions and accounts to `ON DELETE CASCADE`. On MongoDB, and on SQLite without `_foreign_keys=on`, nothing cascades, so the rows stayed and the user's tokens kept working. Where the cascade did run, it removed session rows without telling anyone: no hook fired, no audit event recorded the sessions' end, and their cache entries kept the tokens valid until they expired.

**Options considered:**

- *Make the databases cascade.* Turn foreign keys on in the SQLite adapter and emulate the cascade in the MongoDB adapter. The rows go everywhere. The cache and the hooks are still skipped, and the MongoDB adapter would have to know the declared foreign keys.
- *Revoke through the session manager, then delete.* `RevokeAllForUser` fires the hooks and clears the cache. The manager writes through its own store, which is not the transaction's, so the revokes are not atomic with the delete, and on SQLite they would wait on the transaction's own lock. Run before the transaction instead, a refused delete has already signed the user out.
- *Delete the rows in the store's transaction and tell the session manager which sessions ended.* One transaction, the same on every database. It needs delete methods on `store.Hooks` and two methods on `SessionManager`.

**Decision:** Chosen - delete the rows in the store's transaction and tell the session manager which sessions ended. The cascade stays declared and is no longer needed.

**Revisit if:** another table gains rows that end something outside the store when their user is deleted. `AfterDelete` would then carry more than sessions.

### The MongoDB adapter requires a replica set

**Context:** The store runs every write to a table that fires data hooks in a transaction (`Store.hooked`). A standalone MongoDB server has no transactions, so `CreateUser` and `UpdateUser` failed there, on the first sign-up and with the driver's own error message.

**Options considered:**

- *Require a replica set or sharded cluster.* Data hooks keep one contract on every database: an after-hook error rolls the write back, and a hook's writes through `HookContext.Tx` are atomic with the row. Standalone MongoDB is not supported. A single-node replica set covers local development.
- *Let an adapter report that it has no transactions and have the store run hooked writes without one.* Standalone MongoDB works. An after-hook error can no longer undo the write, a hook's own writes stay behind when the main write fails, and sign-up can leave a user without a credential account. What a data hook may rely on would then depend on how the application's database is deployed.

**Decision:** Chosen - require it, and check it at boot. `behemoth.TransactionChecker` is an optional interface of a `Database`. `Boot` calls `CheckTransactions` before anything is written and fails when it returns an error. `MongoAdapter` implements it with the `hello` command: a replica set member reports `setName`, a `mongos` reports `msg: "isdbgrid"`, and anything else is a standalone server and a configuration error that says how to fix it. The SQL adapters don't implement the interface. The check runs only in `Boot`; code that uses the adapter without `Boot` still gets the driver's error from `Transaction`.

**Revisit if:** standalone MongoDB has to be supported in production. The second option would then be an explicit opt-in on the adapter, not automatic.

### Nested transactions keep each library's behaviour

**Context:** Hook handlers get the transaction-bound adapter (`HookContext.Tx.DB()`) and may call `Transaction` on it. The plain SQL adapters and MongoDB join the open transaction. GORM and bun set a savepoint and roll back to it when the inner function fails. The results are the same when the inner error is passed on. They differ when the caller swallows it:

```go
err := hctx.Tx.DB().Transaction(hctx.Ctx, func(ctx context.Context, db behemoth.Database) (any, error) {
	if err := db.Create(ctx, &Profile{UserID: id}); err != nil { // succeeds
		return nil, err
	}
	return nil, errors.New("second step failed")
})
if err != nil {
	// swallowed: the handler returns nil and the outer write commits
}
```

| Adapter | The profile row after the outer commit |
| --- | --- |
| Postgres, MySQL, SQLite, SQL Server, MongoDB | stored: it was written in the outer transaction and nothing undid it |
| GORM, bun | not stored: the savepoint rollback removed it |

On Postgres through the plain adapter there is a third outcome when the inner failure was a failed statement: the whole transaction is aborted and the outer commit fails.

**Options considered:**

- *1. Keep the difference and document "pass the inner error on".* No code. Code that follows the rule behaves the same on every adapter, and `Store.Transaction` always joins, so everything that goes through the store is already uniform. A plugin that swallows the error leaves different data depending on the application's adapter.
- *2. Make GORM and bun join.* On an adapter that is already bound to a transaction, `Transaction` calls `fn(ctx, adapter)` and starts nothing, as the SQL adapters do. All adapters then behave the same, and the change is small:
  - bun: the adapter holds a `bun.IDB`. When it is a `bun.Tx`, call `fn(ctx, ba)` instead of `RunInTx`.
  - GORM: `*gorm.DB` does not say whether it is inside a transaction through its type. `Transaction` would mark the adapter it hands to `fn` (a field on `GormAdapter`), and an adapter built from a `*gorm.DB` the application put in a transaction itself would be recognised by its connection pool (`db.Statement.ConnPool` implementing `gorm.TxCommitter`).

  The cost is that partial rollback is no longer available through these two adapters. Behemoth does not use it. An application that relies on GORM's or bun's savepoints inside a Behemoth callback would lose them.
- *3. Add savepoints to the plain SQL adapters.* Every SQL adapter would support partial rollback, and rolling back to a savepoint also clears Postgres's aborted state, so a handler could survive a failed statement. Each dialect needs its own syntax (`SAVEPOINT` / `ROLLBACK TO SAVEPOINT`, `SAVE TRANSACTION` on SQL Server) and unique savepoint names for deeper nesting. MongoDB has no savepoints, so the adapters would still not be uniform.

**Decision:** Chosen - option 1, keep the difference and document the rule. The rule is what correct code does anyway, and nothing in Behemoth swallows an inner transaction error. The API docs state the rule where handlers are told about `Tx.DB()`, and the GORM and bun `Transaction` methods carry a comment about the difference.

**Revisit if:** a plugin bug is traced to the difference, or uniform behaviour across adapters becomes a stated guarantee. Option 2 is then the recommended fix: it is the smaller change and gives one behaviour on every adapter, MongoDB included. Option 3 is worth its cost only if handlers need to recover from a failed statement on Postgres.

### A duplicate key names its columns, and the schema gives the code

**Context:** A flow checks a value before it writes, and a concurrent write can take the value in between. The database then refuses the write, and the error has to tell the flow which value was taken. The email/password sign-up can't know the unique columns other plugins add to `users`.

**Options considered:**

- *Map every duplicate key of the sign-up to `email_taken`.* Wrong as soon as a plugin adds another unique column, such as the username.
- *Have each flow map the columns it knows.* The sign-up would still answer a taken username with the store's code.
- *Name the columns in the error, and let the schema say what a duplicate value of a column means.* The adapter knows its engine, and the column's declaration knows its code. The store, which every write goes through, joins the two.

**Decision:** Chosen - name the columns in the error, and let the schema say what a duplicate value of a column means. The code is derived as `<column>_taken`, which the three existing codes already followed (`email_taken`, `username_taken`, `phone_number_taken`), with `ConflictCode` to set another.

**Revisit if:** a unique column needs a message of its own in the store's answer, not only a code.

### The MongoDB adapter creates the indexes

**Context:** Nothing created MongoDB's indexes, and their absence was silent: two sign-ups at the same moment stored two users with one email.

**Options considered:**

- *Document the indexes for the user to create by hand.* No code. A static list can't include the indexes plugins contribute or names changed through the resolver, and a user who misses one gets no signal.
- *An idempotent function on the adapter that creates them from the declared schema.* About 400 lines with its check and comments. It reads the same declarations the SQL drivers do, so contributed indexes are covered. It is a second path next to the migration engine: it never removes an index and keeps no record.
- *A migration driver and introspector for MongoDB.* Consistent with the SQL databases, with a ledger and the ability to drop and change indexes. It is several times larger, most of its operations (columns, foreign keys) have nothing to do on MongoDB, and it does not by itself make a missing index loud: an application that never runs its migrations still stores duplicates.

**Decision:** Chosen - the function on the adapter, `EnsureIndexes`, together with the check of the next decision. It closes the correctness gap with the least code, and the driver can be built on it later (see [`mongo_migration_driver.md`](../database/adapters/mongo_migration_driver.md)).

**Revisit if:** schemas on MongoDB start to change in ways that need an index dropped or replaced often enough that doing it by hand is a burden.

### `Boot` fails when MongoDB lacks a declared unique index

**Context:** Creating the indexes is a step the application has to call. Forgetting it brings the silent failure back.

**Options considered:**

- *Do nothing more.* The docs say to call `EnsureIndexes`. A deployment that skips it stores duplicate users.
- *Create the indexes in `Boot`.* Nothing to forget. `Boot` would run schema changes, which it does on no other database, and an index build on a large collection would become a side effect of starting a server, on every instance at once.
- *Check in `Boot` and warn.* Visible in the logs of an application that reads them. Duplicates are still stored.
- *Check in `Boot` and fail on a missing unique index, warn on a missing plain one.* A missing table on SQL fails the first query; this gives MongoDB the same property at startup. A plain index only affects speed, so it does not stop the application.

**Decision:** Chosen - fail on a missing unique index, and warn on a missing plain one. There is no option to turn the check off: the state it refuses is the one in which Behemoth stores wrong data.

**Revisit if:** an application has a legitimate reason to start without a declared unique index. An explicit `BootConfig` field would then be the place, not a silent default.

## Consequences

Gains:

- A plugin's data hook can refuse a write, or add rows that are atomic with it.
- A forgotten flag hides a column instead of leaking it.
- Deleting a user ends the same rows and sessions on every database.
- MongoDB refuses to start where it would store duplicate users.

Costs and risks:

- MongoDB needs a replica set, a single node in development included.
- A plugin that writes a core table through the adapter can skip hooks and sealing, and nothing stops it.
- A process that stops between a commit and its callbacks loses them.
- A nested transaction whose error is swallowed leaves different rows on GORM and bun than on the other adapters.

## Invariants

- Core tables are written through the store, and sessions and tokens through their managers. A direct write skips the hooks, the normalization, and the sealing, so a provider token can end up in plaintext.
- A handler inside a transaction passes the error of a nested transaction on. A swallowed error leaves data that depends on the adapter.
- A route answers with the public view of a model, never with the model. The model serializes its private columns too.
- A handler of an in-transaction point does nothing that a rollback can't undo.

## References

- [ADR-0011](0011-ordering-session-cache-writes-by-row-version.md) and [ADR-0023](0023-refusing-a-deletion-that-cant-clear-the-session-cache.md): the session cache
- [ADR-0021](0021-calling-hook-handlers-over-http.md): the outbox of the `webhooks` plugin
- [`transactions.md`](../database/adapters/transactions.md), [`unique_keys.md`](../database/adapters/unique_keys.md), and [`mongo_indexes.md`](../database/adapters/mongo_indexes.md)
