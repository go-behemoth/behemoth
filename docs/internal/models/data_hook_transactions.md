# Data hooks and transactions

Behemoth has two tiers of hooks. Tier 1 data hooks (`data.user.beforeCreate`, `data.user.afterCreate`, ...) are fired by the store around a write to one table. Tier 2 flow hooks (`auth.signUp.before`, `auth.signUp.after`, ...) are fired by a plugin around a whole operation. This page covers Tier 1. [`6. Data Hooks.md`](../hooks/6.%20Data%20Hooks.md) explains how the store and the dispatcher are connected.

A data hook is part of the write. It runs inside the write's database transaction, in the before phase and in the after phase. Compare the two after hooks on sign-up:

| | `data.user.afterCreate` (Tier 1) | `auth.signUp.after` (Tier 2) |
| --- | --- | --- |
| Runs | after the insert, before commit | after the transaction has committed |
| The user | may still be rolled back | is durable |
| A handler error | fails the write and rolls it back | is logged; sign-up still succeeds |
| A later handler | does not run after a failure | runs anyway |
| Meant for | rows in other tables that belong with the user | welcome emails, webhooks, other systems |

## How a hooked write runs

`Store.create` and `Store.update` wrap three steps in one transaction (`Store.hooked` in `store/create.go`):

1. The before hook runs. It may rewrite the row or return an error.
2. The row is written.
3. The after hook runs. It may return an error.

An error at any step rolls the transaction back and is returned to the caller as-is. A panic in a handler is turned into an internal error and treated the same way.

If the store is already bound to a transaction (`Store.Transaction`), the write joins it instead of opening one. There is no nesting. Email/password sign-up is the example:

```go
err = ac.Store.Transaction(hctx.Ctx, func(ctx context.Context, tx *store.Store) error {
	if err := tx.CreateUser(ctx, user); err != nil {
		return err
	}
	return tx.CreateAccount(ctx, &models.Account{
		UserID: user.ID, ProviderID: models.ProviderCredential,
		AccountID: user.ID, PasswordHash: passwordHash,
	})
})
```

1. `data.user.beforeCreate` runs.
2. The user row is inserted.
3. `data.user.afterCreate` runs. The transaction is open.
4. The account row is inserted.
5. The transaction commits, or rolls back if any step failed.

If step 4 fails, the after-create hook in step 3 has already run for a user that is then rolled back. Whatever the hook wrote through the transaction is rolled back with it.

Only tables that fire hooks get a transaction. `store.Hooks.Fires(table)` answers that, and `dataHooks` answers it from `coreDataHookPoints`, which maps only `users` today. Writes to `sessions`, `tokens`, `accounts`, and `rate_limits` go straight to the database as before.

## The hook's store: `HookContext.Tx`

The store passes itself to every `store.Hooks` method, and `dataHooks` publishes it as `HookContext.Tx`. Inside a hooked write it is the store bound to the transaction.

```go
registry.OnAfter(hooks.HookUserAfterCreate, func(hctx *core.HookContext, result any) error {
	user := result.(*models.User)
	// Commits or rolls back with the user.
	return hctx.Tx.CreateAccount(hctx.Ctx, &models.Account{UserID: user.ID /* ... */})
}, nil)
```

`Tx` has two surfaces, and a handler picks by who owns the table:

- Core tables (users, accounts, sessions, tokens) go through the store's methods on `Tx`. They are the only place the tables' invariants are applied.
- Any other table (a plugin's or the application's) goes through `Tx.DB()`, the `behemoth.Database` the store itself writes through. On a transaction-bound store it is the adapter bound to that transaction.

```go
registry.OnAfter(hooks.HookUserAfterCreate, func(hctx *core.HookContext, result any) error {
	user := result.(*models.User)
	return hctx.Tx.DB().Create(hctx.Ctx, &Profile{UserID: user.ID})
}, nil)
```

`Store.DB()` returns `s.db` and nothing more. `Store.Transaction` builds the bound store with `tx.db = db`, the adapter the driver handed to the transaction callback, so `DB()` follows the store into and out of transactions without extra state.

What the adapter skips when it is used on a core table:

| Store step | Where it lives | Effect of skipping it |
| --- | --- | --- |
| Data hooks | `Store.create`, `Store.update` | no `data.user.*` handler runs; other plugins' rewrites and vetoes are bypassed |
| Token sealing | `CreateAccount`, `UpdateAccount` (`seal.go`) | OAuth tokens land in plaintext; `openAccount` then fails to open them |
| Ids and timestamps | `CreateUser`, `CreateAccount`, ... | empty primary key, zero timestamps |
| Email normalization | `CreateUser`, `UpdateUser` (`normalizeUserRow`, applied after the before hooks) | the row is not found by `FindUserByEmail` |
| Column check | `checkColumns` | unknown keys are no longer a validation error at the store |
| Session cache | `DefaultSessionManager` | a revoked session stays valid from the KV cache until its TTL |
| Secret hashing | `DefaultSessionManager.Create`, `DefaultTokenManager.Issue` | a session or token row without matching lookup and keyed hashes can't be validated |
| Session and token hook points | the two managers | `auth.session.*` and `token.*` handlers don't run |
| Session limits and config | `DefaultSessionManager` | `MaxConcurrent`, expiry and `CaptureIPAndAgent` are not applied |
| Single-use consume | `Store.ConsumeToken` | two concurrent requests can both use a single-use token |
| Token backend | `DefaultTokenManager.persist` | a kind stored in the key-value storage is missed by a direct read of `tokens` |

Nothing enforces the convention. The adapter accepts any declared model. The per-table list for plugin authors is in [`../../api/core-tables.md`](../../api/core-tables.md); keep it in step with this table when a store or manager step is added.

`hctx.Auth.Store` and `hctx.Auth.DB` are the root store and adapter and use a different connection. From inside a data hook:

- A write through them is not part of the transaction and stays if the transaction rolls back. A handler may want exactly that, for a record that should survive a rejected write.
- A read through them does not see the row being written. A foreign key from a row they write to the new user fails for the same reason.
- On SQLite they can wait on the write lock the transaction holds.

`HookContext.Tx` is nil on Tier 2 hooks. They do not run inside a store transaction.

How each adapter binds a transaction, and what `Transaction` does when called on a bound adapter, is described in [`../database/adapters/transactions.md`](../database/adapters/transactions.md). Three points from there matter to a handler:

- The context carries the transaction on MongoDB. A call on `Tx.DB()` with a context other than `hctx.Ctx` runs outside the transaction.
- The bound adapter ends with the hook. On the SQL adapters it wraps a `*sql.Tx` and returns `sql.ErrTxDone` afterwards.
- A failed statement aborts a Postgres transaction. A handler that swallows an adapter error leaves the transaction unusable, and the commit fails.

## The dispatcher: `RunAfter` and `RunAfterTx`

Both run the same frozen after-chain. They differ in what a handler error means.

| | `RunAfter` (Tier 2) | `RunAfterTx` (Tier 1) |
| --- | --- | --- |
| Handler returns an error | logged, chain continues | chain stops, error returned |
| Handler panics | logged as an error, chain continues | chain stops, internal error returned |
| Return value | nil, unless the point can't be dispatched | the first error |
| Audit event (`HookPointDef.Audit`) | recorded once the operation is over, best effort | written through the write's transaction; a failed write is returned |

All four dispatcher methods start with `DefaultDispatcher.checkPhase`. A point that was never declared, or is declared with another phase, returns a configuration error and runs no handler. For `RunAfter` and `Fail` this is the only error they return.

`Boot` runs the same check once for the points in `coreDataHookPoints` (`CheckDataHookPoints`), so a table mapped to an undeclared point fails `Boot` instead of the first write.

`dataHooks.AfterCreate` and `AfterUpdate` call `RunAfterTx` and return its error to the store. Before hooks need no second entry point: `RunBefore` already stops at the first error.

## After commit: the commit queue

`data.user.created` and `data.user.updated` fire once the write's transaction has committed. The store does not know hook points; it has a queue of callbacks per transaction and two more `store.Hooks` methods.

The commit queue works in these steps:

1. `Store.Transaction` creates a `commitQueue` and puts it on the bound store (`tx.commit`). A `Transaction` call on a bound store returns that same store, so a joined transaction shares the queue of the outermost one.
2. `dataHooks.AfterCreate` and `AfterUpdate` queue the dispatch of the committed point with `tx.AfterCommit` once the in-transaction after chain has succeeded (`dataHooks.onCommit`). The store has no call of its own for this, and a table that fires no hooks queues nothing.
3. When the adapter's `Transaction` returns nil, `Store.Transaction` runs the queue in order, with the context it was called with, and then returns. When it returns an error, the queue is dropped.
4. The queued callback dispatches the point with `RunAfter`: handler errors are logged, an audit event is recorded if the point declares one, and `HookContext.Tx` is nil. `HookContext.Values` are the write's, the same map its before and after handlers saw.

Sign-up shows why the queue belongs to the outermost transaction:

| Step | Queue |
| --- | --- |
| `Store.Transaction` opens | empty |
| `tx.CreateUser`: before hook, insert, after hook | `created(user)` |
| `tx.CreateAccount` fails | dropped with the rollback; nothing fires |
| `tx.CreateAccount` succeeds, commit | runs: `data.user.created` fires |

Details that matter:

- A queue per attempt: MongoDB may run the transaction callback more than once. Each attempt gets a fresh queue, and only the queue of the attempt that committed is run, so a retried write is reported once.
- The context: callbacks get the context of the `Store.Transaction` call. The callback's own context carries the MongoDB session, which has ended by then.
- `Store.AfterCommit(ctx, fn)` is public. A handler or a flow can queue its own callback. On a store that is not bound to a transaction it runs `fn` at once.
- Callbacks run synchronously, before `Transaction` returns, in the calling goroutine.
- A callback's panic is recovered. `Store.runCommitted` wraps each callback. A panic is logged at Error under the `store` component (when the store has a `Telemetry`), the callbacks queued behind it still run, and `Transaction` returns nil because the write is committed. The same wrapper runs a callback called at once on an unbound store. Handler panics on the `created` and `updated` points never get this far: the dispatcher recovers them first.
- Adapter-level transactions are not seen. Only `Store.Transaction` owns a queue. A transaction opened directly on the adapter around store calls does not delay the notifications of those calls.

## What a rollback does not undo

A rollback does not undo these writes:

- Key-value writes: a hook that writes to `KeyValueStorage` (Redis, a KV-backed token) leaves that write behind. Only database writes through `HookContext.Tx` are covered.
- Writes through `Auth.Store` or `Auth.DB`, as described above.
- Adapter calls made with a context other than `hctx.Ctx` on MongoDB.
- Outside side effects: an email or a webhook call sent from a data hook can't be recalled. These belong in Tier 2.
- Rate-limit counters: `RunBefore` checks a point's rate limit before the handlers run, through a store that is never bound to a transaction. An attempt that is later rolled back still counts. This is intended: the limit is on attempts.
- The caller's model: `Store.create` reads the before hook's rewrite back into the model and the caller's `CreateUser` has already set its id and timestamps. After a failed create the model keeps those values for a row that does not exist.
- `HookContext.Values` and any other in-memory state a handler changed.

## Limits

These limits apply:

- After-commit delivery is best effort. The queue is in memory. A process that stops between the commit and the callbacks never runs them. There is no outbox in core; [ADR-0025](../decisions/0025-storing-models.md) has the reasons.
- The in-transaction after points are audited inside the transaction. `data.user.afterCreate` and `data.user.afterUpdate` are declared with an `AuditSpec`. `RunAfterTx` writes the event through `HookContext.Tx`, so it commits or rolls back with the row, and a failed audit insert fails the write. The after-commit points carry no spec, so a write is recorded once. See `../telemetry/audit.md`.
- A hook can run more than once on MongoDB. The Mongo adapter uses `session.WithTransaction`, which runs its callback again on a transient error. A hooked write and its hooks are inside that callback. Writes through `HookContext.Tx` and `Tx.DB()` are rolled back between attempts, so they are unaffected. Anything else a hook does is repeated.
- Hooked writes need transaction support. A write to a table that fires hooks always opens a transaction. MongoDB only supports transactions on a replica set or sharded cluster, so the MongoDB adapter requires one. `Boot` fails on a standalone server (`behemoth.TransactionChecker`, see [`../database/adapters/transactions.md`](../database/adapters/transactions.md)).
- Hooks hold the transaction open. A slow handler keeps locks for as long as it runs. On SQLite that blocks every other writer.
- Hooks fire only for `users`. The transaction rules apply to any table that gains hook points in `coreDataHookPoints`. The `auth.session.*` and `token.*` points are not data points: the session and token managers fire them as Tier 2 points, so `sessions` and `tokens` have no entry there. The managers build a `HookContext` per dispatch (`hookContext` in `auth/session.go`) with the point, the phase, the operation's `Values`, the request and the `AuthContext` that `Boot` passes to their constructors. `Tx` is nil.

## Invariants

These invariants hold:

- A data hook does only work that the transaction's rollback undoes. An email or a request to another service can't be taken back when the write fails. Such work belongs in an after-commit point or in a Tier 2 after point.
- A handler reaches a core table through the store's methods on `Tx`, and never through `Tx.DB()`. The store is the only place that applies the invariants of those tables.

## Design decisions

### After-commit callbacks stay in the caller's goroutine, and their panics are recovered

**Context:** The commit queue runs in the goroutine that called `Transaction`, before it returns. Two things followed. A callback that panicked unwound into the caller after the commit, so a stored sign-up looked like a failure and the callbacks behind it never ran. A slow callback (an email sent inline from `data.user.created`) delays the response.

**Options considered:**

- *Recover each callback's panic in `Store.Transaction`.* About fifteen lines and no API change. It fixes the panic and leaves the latency.
- *Run the queue in a goroutine.* Fixes the latency for every application. The store then needs a wait for shutdown, a bound on concurrent callbacks and a timeout, since the request's cancellation no longer applies. Handlers lose two things they can rely on today: `hctx.Request` may be read after the response is written, and `data.user.created` no longer runs before `auth.signUp.after`. The audit recorders that are not written in the transaction share the queue and would become asynchronous too.
- *An executor supplied by the application.* `store.WithCommitRunner(func(run func()))`, passed through `BootConfig`, with the synchronous loop as the default. The application owns the pool, the bound and the shutdown, and core gains no background state. The stale request and the lost ordering apply to the applications that opt in.
- *A transactional outbox in core.* The only option where queued work survives a crash. [ADR-0025](../decisions/0025-storing-models.md) has its cost.

**Decision:** Recover the panic and stay synchronous. A handler with slow work can start its own goroutine or queue a job, which solves the latency where it occurs, while the hazards of an asynchronous queue would reach every handler. The executor option and the outbox are deferred, not rejected: [`../../ongoing.md`](../../ongoing.md) tracks both.

**Revisit if:** an application needs every committed callback off the request path (the executor), or core needs delivery that survives a crash (the outbox).
