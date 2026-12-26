# Contributed columns

A table can gain columns from declarers other than its owner: a plugin's `ExtendColumn` (`two_factor_enabled` on `users`), or the application's (`plan` on `users`). Migrations create those columns, because `schema.Registry` merges contributions into the table. The rest of this page follows such a column from the declaration to the models and back.

## The schema decides which columns exist

The schema works as follows:

- `behemoth.SchemaResolver` has `Columns(canonicalTable) []string`: the table's declared columns, canonical names, in declaration order, contributions included (base columns first, as the registry merges them). `migration.DefaultSchemaResolver` serves it from `SchemaResolverTable.ColumnOrder`, built by `BuildSchemaResolverTable` from the frozen registry. `IdentityResolver` returns `nil`.
- Adapters read through `adapters.ReadColumns(resolver, model, selected)`: the resolver's columns when it knows the table, otherwise the model's own `ToMap` keys (sorted, so query text is stable), which is the fallback for tables nobody declared, such as the migration ledger. `QueryOptions.Select` narrows that list.
- The column list for reads comes from the schema, and the one for writes comes from the model's row (`ToMap`, extras included). A contributed column a model doesn't carry a value for is not written, and the database applies its default.

## Models carry contributed values

Models carry values as follows:

- `behemoth.Extensible` is a model with `Extras() M` and `SetExtra(column, value)`. `models.Extension` (embeddable) implements it; `User`, `Session`, and `Token` embed it.
- `ToMap` merges the extras into the row; the model's own columns win (the registry already rejects a contribution that reuses a base column's name, so they never legitimately collide).
- `FromMap` keeps every column that isn't one of the model's own as an extra, and replaces the extras each time, so a model that is read again never keeps stale values.
- Each model's own columns are listed once (`userColumns`, ...) from its column constants, the same constants its `ToMap`/`FromMap` and its table declaration use.

## Typed access: `schema.Field[T]`

```go
var TwoFactorEnabled = schema.Field[bool]{Table: "users", Name: "two_factor_enabled"}

ic.Schemas.ExtendColumn(TwoFactorEnabled.Contribution(schema.Column{Type: schema.ColTypeBoolean, Default: false}))
on, ok, err := TwoFactorEnabled.Get(user)     // ok=false: no value (absent or NULL)
_ = TwoFactorEnabled.Set(newUser, true)       // before CreateUser
changes, err := TwoFactorEnabled.Update(true) // for Store.UpdateUser
```

- A field declares its type once; plugins never handle raw column-name strings or untyped values.
- `Get` converts what drivers return: integers and `0/1` into `bool`, `[]byte` into strings and numbers, `int64`/`float64` across numeric kinds (losslessly), text into `time.Time`, named types by their kind (`type Plan string`). Anything else is an error naming the field and suggesting a codec.
- `Decode`/`Encode` replace the built-in conversions, the per-column codec for a type no driver maps (an enum, a database-specific type).
- `Get`/`Set` on a model of another table is an error.

## The store

The store handles contributed columns as follows:

- `store.WithSchema(resolver)` tells the store each table's columns, and `Boot` passes `PreparedApp.Resolver`. The store's column check (create rewrites, updates, update-hook rewrites) accepts both a model's own columns and the declared ones, so contributed columns can be written, and a typo is still a validation error naming the column. Without the option, only a model's own columns are accepted.
- Data hooks see contributed columns in the row like any other column, and may set them: this is how a contributing plugin fills its own column on create.

## Core declares its tables

`models.UserTableSchema()`, `SessionTableSchema()`, and `TokenTableSchema()` describe `users`, `sessions` (foreign key to `users`, cascade; index on `user_id`) and `tokens` (unique on `kind, lookup_hash`; index on `kind, subject`), built from the models' column constants; `CoreDeclareSchema` declares them. Without a declaration the resolver wouldn't know the table and contributions would fall back to invisibility. A test checks each declared table lists exactly its model's own columns. Ids are bounded strings (`VARCHAR(36)`), not a database UUID type, so every driver stores and returns the string the models hold.

## Adapter support

| Adapter | Contributed columns |
| --- | --- |
| SQLite, Postgres, MySQL, SQL Server | Read through `ReadColumns`; physical names mapped through the resolver. |
| MongoDB | Documents carry every field; `CanonicalFields` maps contributed physical names back using the declared columns. |
| GORM, bun | Map-based I/O through the application's `*gorm.DB` / `bun.IDB` (below); same behavior as the SQL adapters. |

**ORM adapters: map-based I/O.** `gorm.NewGormAdapter(db, resolver)` and `bun.NewBunAdapter(db, resolver)` run every operation through the application's `*gorm.DB` / `bun.IDB` (its pool, dialect, logger, hooks, or plugins, and transactions), but rows never pass through the ORM's struct mapping:

- Writes: GORM's `Table(physical).Create(row)` / `Updates(row)`, bun's `NewInsert().Model(&row).TableExpr(physical)` / `NewUpdate().Set(...)`, where `row` is the model's `ToMap` keyed by physical column (`PhysicalDocument`). Extras are in `ToMap`, so contributed columns are written.
- Reads: a select of the physical `ReadColumns` with the physical condition, executed with `Rows()` (both ORMs have it), scanned into `ScanTargets` and handed to `FromMap` under canonical names, the SQL adapters' path, so drivers' value shapes are the same.
- Conditions: `PhysicalExpression`, rendered with `?` placeholders; GORM rewrites them to the dialect's bind variables, bun formats the arguments into the query itself.
- Single-row operations: `UpdateOne` / `DeleteOne` pick the row as `pk IN (SELECT pk FROM (SELECT pk ... WHERE expr LIMIT 1) AS _sub)` and repeat `expr` on the row (the guard). The derived table is MySQL's requirement (no subquery on the table being updated) and is valid everywhere, so there's no per-dialect branch. Zero matches are `NotFound` via `ExpectOneRow`, with the count fallback for dialects reporting changed rows.
- Errors: unique and foreign-key violations map to `DuplicateKey` / `ForeignKeyViolation` whatever driver the application uses. A duplicate key names the columns of the key it broke ([`../database/adapters/unique_keys.md`](../database/adapters/unique_keys.md)). GORM: the dialect's `gorm.ErrorTranslator`, applied whether or not the application set `Config.TranslateError`. bun has no translator: `adapters.ConstraintKind` reads the SQLSTATE where the driver exposes one (`SQLState()`: lib/pq, pgx; `Field('C')`: bun's pgdriver) and otherwise the engine's code in the message (SQLite, MySQL 1062 / 1452, SQL Server). A missing table maps to `UndefinedTable` on both, through `adapters.MissingTable`: SQLSTATE 42P01, SQL Server's number 208 (`SQLErrorNumber()`), or the engine's text (SQLite, MySQL 1146, SQL Server).
- Transactions: bun's `RunInTx` is on `bun.IDB`, so an adapter holding a `bun.Tx` nests as a savepoint instead of refusing.
- ORM model hooks don't run on Behemoth's models (GORM's `BeforeCreate`, bun's `BeforeAppendModel`, ...): the ORM never sees a struct. Behemoth's data hooks (`data.user.beforeCreate`, ...) are the extension point for these writes. Behemoth's models need no gorm or bun tags.

`tests/store/contract_test.go` runs the store, session manager and token manager (including concurrent single-use consumption) over raw SQLite / Postgres as control, and GORM and bun over SQLite / Postgres, with Behemoth's own models and a contributed column under another physical name.

## Rules for contributed columns

Follow these rules:

- Never build a model from a request body (`FromMap(payload)`). With extensions, a client could then write every column a model knows, contributed ones included (mass assignment: `"role": "admin"`, a verified flag). Copy an explicit list of fields. Other plugins add their columns through data hooks. A test of `emailpassword`'s sign-up sends `"email_verified": true` and `"role": "admin"` and checks that neither is stored.
- A contributed column that is `NOT NULL` needs a `Default`, or the contributing plugin must set it on every create (a `data.<table>.beforeCreate` hook); otherwise inserts into the table fail.
- A contribution is owned by its declarer: other plugins read it through the declarer's exported `schema.Field`, never by name.

## Lifecycle of a contributed column

A contributed column goes through these steps:

1. Declare: the two-factor plugin calls `ic.Schemas.ExtendColumn(TwoFactorEnabled.Contribution(...))` in `Declare`.
2. Prepare: the registry merges it into `users`; the resolver lists it in `Columns("users")`.
3. Migrate: the planner sees a declared column missing live and adds it (`OpAddColumn`, automatic).
4. Create: `CreateUser` writes the model's row; the column is set if the model (or a before-create hook) set it, otherwise the database default applies.
5. Read: adapters select every declared column; `FromMap` puts `two_factor_enabled` into the user's extras; `TwoFactorEnabled.Get(user)` returns `true`/`false`, converted from whatever the driver returned.
6. Update: `ac.Store.UpdateUser(ctx, id, TwoFactorEnabled.Update(true))` passes the store's column check because the schema lists the column.

## Adopt an existing users table

An application can't replace the user model with its own ([ADR-0025](../decisions/0025-storing-models.md) has the reasons). These scenarios show what it does instead.

### 1. The application has its own `User` struct with extra fields

The extra fields are, for example, `plan` and `company`:

- Each extra field becomes a contribution the application declares in `PrepareConfig.Schema` (`reg.ExtendColumn(Plan.Contribution(...))`), with one `schema.Field` per column.
- At runtime the values live in the user's extras; the application reads them through its fields. To keep its own type it can wrap the model:
  ```go
  type AppUser struct{ *models.User }
  func (u AppUser) Plan() string { p, _, _ := Plan.Get(u.User); return p }
  ```
  or convert at its own boundary.
- Existing table on the generate-only path: the contributions match the live columns; the diff is clean if the declared types match (otherwise ordinary alter/narrowing rules apply).
- Existing table on the managed path: the baseline records the declared shape for matching columns (see [Baseline recording](../migrations/column_comparison.md#baseline-recording)).

### 2. An existing users table has a column the driver can't map

An example is a Postgres enum `mood`:

- Not needed by Behemoth: leave it undeclared. It's not in `Columns("users")`, so it is never selected and never written, and the generate-only path ignores undeclared live columns. The managed path's baseline still stops on it: it records every live column, and an unmappable one is rejected (`RejectAmbiguousTypes`).
- Needed at runtime: declare it with a canonical type the driver can read and write as (a string, for an enum) and give its `schema.Field` a `Decode`/`Encode` for the Go type. Reads and writes then work.
- Migrations with such a column declared: the introspector still can't map the live type, so generation stops for it in both paths. Deferred: a per-driver native type override ("this column is `mood` in Postgres") would let the declaration describe it exactly; until then such a column must be managed outside Behemoth's migrations.

### 3. A plugin needs a column on users

The two-factor plugin does. It uses `schema.Field` and `ExtendColumn` in `Declare`, a before-create hook if the column has no default, and `Get` and `Update` at runtime.

### 4. An existing users table with a different primary-key type

Such a key is an auto-increment integer, for example. `models.User.ID` is a string and core tables reference users by `VARCHAR(36)`; such a table can't be adopted as `users` directly. Deferred: a string-typed id column alongside, or making the id type configurable for core tables.

### 5. An existing users table with extra columns Behemoth shouldn't touch

Undeclared columns are never read or written, and the generate-only path never plans them. On the managed path, the baseline records them (it tracks extras), so every later run raises each as a drop issue needing confirmation (default: leave as-is). Declare them as contributions to stop the question.
