# Introspection

This stage compares the declared `schema.Registry` (`Declared.Schemas`) with the live database and describes where the two disagree. It introspects the database, computes the differences, and reports ambiguities.

## Physical names

Before any comparison, every declared table and column is resolved to its `PhysicalName`. All comparison below uses these physical identifiers, the ones in the database. The introspection report translates physical identifiers back to the canonical `Name` before a person sees them.

## Extra objects

Extra objects are handled as follows:

- Behemoth manages an extra column, index, or foreign key only on the managed path.
- Extra objects found live are tracked only when the `trackExtraColumns` argument is true. The managed path passes it, and these objects can then be dropped.

## Tables

A table is handled as follows:

- Declared table missing live: a fresh table, queued as a create candidate.
- Declared table found live: the column, index, and foreign-key rules below take over.
- Extra table found live that nothing declares: ignored, because Behemoth manages only what is declared.
- Declared table that exists live as an incompatible object (for example a view in place of a table): a blocking error. Behemoth doesn't try to replace the object, so someone has to resolve it by hand.

## Columns

A column is handled as follows:

- Declared column found live, and the definition matches (every field `columnsEqual` compares, after the driver normalizes the declaration; see [`column_comparison.md`](column_comparison.md)): no action.
- Declared column found live, and the definition differs: a divergence, recorded as a candidate alter. Planning decides whether it is safe to apply automatically or needs confirmation.
- Declared column missing live: a candidate add, unless it pairs with an extra live column (see the rename detection below).
- Extra column found live that nothing declares: no action. The developer's own columns are left alone, provided the owning `Model` implements `Serializable`. Behemoth persists what it is given and doesn't need to own every column.
- Rename detection: a declared column that is missing and an extra live column pair up when they have the same type, length, nullability, primary key, and uniqueness, using the normalized declaration. Such a pair is always an unresolved ambiguity that needs explicit confirmation. An extra live column whose type couldn't be mapped never takes part in rename matching.
	- When several candidates fit one column equally well, Behemoth doesn't guess a pair. Every column involved becomes an independent add or drop candidate, and each is flagged for review on its own.

## Types that can't be mapped

A type mapping ambiguity arises when the type of a live column has no counterpart in Behemoth's list of column types. Resolving it is out of scope, because Behemoth isn't a complete migration engine that maps every type of every database. The introspector can learn more types as the need comes up, which doesn't guarantee that it covers all of them.

For a column of such a type, see [Adopt an existing users table](../models/contributed_columns.md#adopt-an-existing-users-table), scenario 2. Leave the column undeclared if Behemoth doesn't need it. Otherwise declare it with a type the driver can read and write, and give its `schema.Field` a codec.

- The introspector reports such a column as `Text` with a `ColumnAmbiguity`, and `RejectAmbiguousTypes` stops generation on both paths, because there is no option to offer for a type that nobody can determine. Each driver maps the type names it renders plus common SQL names (SQLite: `INT`, `CHAR(n)`, `DOUBLE`, `DECIMAL(p,s)`, `BOOL`, ...) and flags everything else (Postgres: enums, `POINT`, ...; SQLite: `DATE`, a column with no declared type). The SQLite driver doesn't fall back on SQLite's type-affinity rules. An affinity says how values are stored, which doesn't tell what the column means (`DATE` gets NUMERIC affinity).
- A mapping that loses information but can be determined is not an ambiguity. SQLite's `BLOB` (uuid, blob, or bytes) and `TEXT` (text or json) read back as `blob` and `text`. The column is fully usable as the type reported, and `ColumnNormalizer` makes the declaration compare equal (see [`column_comparison.md`](column_comparison.md)).

## Indexes

Index findings mirror the column level:

- Declared index found live: no action.
- Declared index found live, and the definition differs (columns or uniqueness disagree): a divergence.
- Declared index missing live: an add candidate, which is additive and safe.
- Extra index found live that nothing declares: no action.

The rule for extra columns and tables applies here too.

## Foreign keys

Foreign keys have the same four cases as indexes:

- Declared foreign key found live: no action.
- Declared foreign key found live, and the definition differs (RefTable/RefColumns/OnDelete disagree): a divergence.
- Declared foreign key missing live: an add candidate, which is additive and safe.
- Extra foreign key found live that nothing declares: no action.

## The introspection report

The stage produces one introspection report, which is an input to the Plan stage. For each table, column, index, and foreign key, it has the matches, divergences, and ambiguities, all keyed by canonical name.

Notes on the report:

- Both paths need introspection, so `SchemaIntrospector` is a required driver capability for migration support.
- Findings come out in declaration order (then live order for extras), so the report, and every baseline built from it, is identical across runs.
- On SQLite, structure comes from `PRAGMA table_info`, `index_list`/`index_info` and `foreign_key_list`. What the pragmas don't report (foreign-key constraint names and `AUTOINCREMENT`) is read from the table's stored `CREATE TABLE` text, with the same parser that table rebuilds use. Partial and expression indexes are skipped (the canonical `Index` can't express them); a composite `UNIQUE` constraint keeps its constraint name; `REFERENCES parent` without columns resolves to the parent's primary key; an unnamed foreign key keeps an empty name. Views and indexes sharing the table's name are reported as incompatible objects.

## The `trackExtraColumns` argument

Both paths share `RunIntrospection`. The generate-only path calls it on every `generate`, and the managed path once, for the baseline. Its `trackExtraColumns` argument differs by caller:

- The baseline of the managed path passes `true`. The managed path owns a durable canonical snapshot. A column that exists live but was never part of any Behemoth declaration is real data the tool must account for, so it belongs in the baseline recording.
- The standing diff of the generate-only path passes `false`. On a first run, the generate-only path has no prior canonical record that distinguishes "Behemoth's own column that isn't declared anymore" from "the developer's own unrelated custom field". An unmatched extra live column is left out of the report, where it could otherwise become a wrong drop candidate.

## How often each path introspects

Each path introspects at a different rate:

- The managed path introspects once, at onboarding (baseline or adoption). After the baseline, Behemoth's own ledger and snapshot are the authority on the previous state. A `generate` call compares the canonical snapshot with the canonical declaration and doesn't read the live database.
- The generate-only path introspects on every `generate` call. Behemoth never applies anything on this path, so it has no ledger that says what is live. Only the live database can be trusted as the previous state.

## Deferred: a cached snapshot for the generate-only path

This is a proposal to avoid the introspection on every call. The mechanism is a cached snapshot that is checked against a fingerprint of the live database. The check itself is never skipped:

- A one-time command (for example `behemoth schema snapshot`) introspects the database and writes the result to a file that the developer commits to their repository (`.behemoth/schema-cache.json`). The file is a cache, and Behemoth doesn't write to it automatically.
- A later `generate` call first compares a cheap fingerprint with the live database: table names, column counts, a lightweight checksum. When it matches the fingerprint recorded in the file, the cached snapshot counts as the previous state and full introspection is skipped. When it doesn't match, Behemoth falls back to full introspection and warns that the cache is stale.
- A mismatch always leads to full introspection, so the cache can't hide a drift. An explicit flag forces full introspection even when the fingerprint matches. No flag makes Behemoth trust a cache whose fingerprint doesn't match, because that could lose data.
- Which facts are cheap enough to check on every call, and therefore belong in the fingerprint, is left open for the implementation.

Also deferred: a driver that can't introspect could fall back to comparing canonical snapshots only. It would have fewer capabilities, but would keep its migration support. This isn't designed yet.

## Invariants

These invariants hold:

- An extra live column whose type couldn't be mapped never takes part in rename matching. The match compares types, and an unknown type would pair columns that hold different things.
- Findings come out in declaration order. A baseline is built again and compared with the file on disk, and a random order would read as a changed database.
- A generate-only run trusts only the live database as the previous state. Behemoth applies nothing on that path, so no record of its own says what is live.
