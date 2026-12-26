# Check constraints

The model has no check constraints. `Column.Check` and `ColumnOverride.Check`, which held raw SQL, were removed, and [ADR-0024](../decisions/0024-migrating-the-schema.md) has the reasons.

SQLite's table rebuild still parses and preserves `CHECK` constraints that already exist in a live table (`itemCheck` in `rebuild.go`), so that a rebuild doesn't destroy them. New ones can't be declared.

## Deferred: typed constraints

The design would have these parts:

1. Typed, declarative constraints instead of SQL text: for example, `Enum []any`, `Min`/`Max`, `MinLength`/`MaxLength`, `Pattern`. Structured values can be compared and diffed; strings of SQL can't.
2. Table-level and named, like indexes: `schema.Table.Constraints []Constraint{Name, Columns, ...}`. A name is what makes diffing and dropping possible (Postgres needs one to drop a constraint), and multi-column rules (`starts_at < ends_at`) need table level anyway. Contributions from other plugins would work like `ExtendIndex`.
3. Rendered natively per driver: SQL drivers as named `CHECK` constraints; MongoDB as a `$jsonSchema` collection validator (which supports `enum`, `minimum`/`maximum`, `minLength`/`maxLength`, `pattern`).
4. Introspected and normalized like everything else: each driver reads its constraints back into the same structure, and `NormalizeColumn`'s counterpart for constraints absorbs whatever the database rewrites (Postgres re-formats `CHECK` expressions; a probe decides how).
5. Narrowing: adding or tightening a constraint is narrowing (existing rows may violate it); removing or loosening one is widening.
6. Also enforced in the application, so databases that enforce nothing still get the guarantee.
7. No raw escape hatch in core. Database-specific SQL belongs in a custom migration, once data operations (`OpExec`) exist.
