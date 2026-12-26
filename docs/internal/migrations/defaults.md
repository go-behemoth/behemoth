# Column defaults

This page explains how a declared column default is represented, how each database stores it, and how the two are compared. [`column_comparison.md`](column_comparison.md) covers the other fields of a column.

## How a default is represented

A column's default has two forms, and exactly one applies:

- `Column.Default`: a **literal value** (`"active"`, `7`, `true`).
- `Overrides[driver].Default`: a **raw expression** in that driver's language (`now()`, `CURRENT_TIMESTAMP`). It wins over the literal.

Introspectors report a live default the same way: a literal they can parse becomes `Default`, and anything else is kept verbatim under their own override. `NormalizeColumn` maps a declaration onto that shape.

## Comparison: `defaultsEqual`

A default is compared by kind:

- Literals compare by value, and numbers numerically, whatever their Go type. A declaration holds `7` (`int`), an introspector reads `int64(7)`, and a migration file or a snapshot that went through JSON holds `float64(7)`.
- Expressions compare per driver with `sameExpression`, which ignores case, whitespace, and parentheses that enclose the whole expression. Quoted strings and quoted identifiers have to match exactly (`'A'` is not `'a'`, `'a b'` != `'ab'`).
- `hasDefault` (used by the narrowing rule) is true for a non-nil literal or any non-empty override expression.

## Postgres defaults

The Postgres workflow has these steps:

1. Render (`renderDefaultExpr`): the postgres override expression if set, otherwise the literal (`'it''s'`, `7`, `TRUE`). An identity column gets no default.
2. Store: Postgres rewrites what it stores. Observed with a probe against Postgres 15:

| Declared | Stored (`information_schema.columns.column_default`) |
| --- | --- |
| `-1` on `INTEGER`; `-5` on `BIGINT` | `'-1'::integer`; `'-5'::integer` |
| `7`, `1.5`, `1.50` | `7`, `1.5`, `1.50` |
| `TRUE` | `true` |
| `'x'` on `TEXT` / `VARCHAR` | `'x'::text` / `'x'::character varying` |
| `NOW()`, `now()` | `now()` |
| `current_timestamp` | `CURRENT_TIMESTAMP` |
| `(1+1)` | `(1 + 1)` |
| `'{}'` on `JSONB` | `'{}'::jsonb` |
| `NULL` | no default |
| `'2020-01-01'` on `TIMESTAMP` | `'2020-01-01 00:00:00'::timestamp without time zone` |

3. Read back (`pgDefaultFromStored` -> `parsePgDefault(expr, columnType)`): a quoted literal with an optional cast is a literal, and on a numeric column it is parsed as a **number** (Postgres quotes negatives); bare numbers, `true`/`false` (any case) and `NULL` are literals; `nextval(...)` is handled before this as `AutoInc` (serial); everything else is an expression, kept verbatim under `Overrides["postgres"]`.
4. Normalize = step 3 applied to step 1's output.

## SQLite defaults

The SQLite workflow has these steps:

1. Render: the sqlite override as `DEFAULT (expr)`, otherwise the literal (`DEFAULT 'x'`, `DEFAULT 1` for `true`).
2. Store: SQLite keeps the text as written, except that it **drops exactly one pair of parentheses** around an expression default. Observed with a probe:

| Written | Reported (`PRAGMA table_info` -> `dflt_value`) |
| --- | --- |
| `DEFAULT ('{}')`, `DEFAULT '{}'` | `'{}'` |
| `DEFAULT (CURRENT_TIMESTAMP)` | `CURRENT_TIMESTAMP` |
| `DEFAULT (1+1)` | `1+1` |
| `DEFAULT (datetime('now'))` | `datetime('now')` |
| `DEFAULT (-1)`, `DEFAULT -1` | `-1` |
| `DEFAULT ((('x')))` | `(('x'))` |

3. Read back (`sqliteDefaultFromStored` -> `parseSQLiteDefault(text, columnType)`): a single quoted string, a number, `NULL`, `TRUE`/`FALSE` are literals; `0`/`1` on a `BOOLEAN` column read back as booleans; everything else is an expression under `Overrides["sqlite"]` (one more enclosing pair stripped).
4. Normalize = step 3 applied to the text step 2 would report (`storedDefault`): the override expression itself, or the literal's text. Consequently an override that is only a quoted literal (`'{}'`) normalizes, and reads back, as the literal `{}`.

## MySQL defaults

The MySQL workflow has these steps:

1. Render (`renderDefaultExpr`): the mysql override as `DEFAULT (expr)`. MySQL requires the parentheses for every expression except `CURRENT_TIMESTAMP`, and with them `now()` is accepted on a `DATETIME(6)` column whatever its precision. Otherwise the literal: `'it''s'` (backslashes doubled), `TRUE`/`FALSE`, `7`. On a `TEXT`, `BLOB`, or `JSON` column MySQL accepts no literal default, so the literal is rendered as a quoted string in parentheses: `('it''s')`, `('-1')`. An `AUTO_INCREMENT` column gets no default.
2. Store: observed with a probe against MySQL 8.0.36 (`information_schema.COLUMNS`):

| Written | `COLUMN_DEFAULT` | `EXTRA` |
| --- | --- | --- |
| `DEFAULT 'it''s'` | `it's` | |
| `DEFAULT ''` | empty string (not `NULL`) | |
| `DEFAULT 'NULL'` | `NULL` as a string; no default is SQL `NULL` | |
| `DEFAULT 7`, `-1`, `1.5`, `1.50` | `7`, `-1`, `1.5`, `1.5` | |
| `DEFAULT 1.5` on `DECIMAL(65,30)` | `1.500000000000000000000000000000` | |
| `DEFAULT TRUE` / `FALSE` | `1` / `0` | |
| `DEFAULT '2020-01-01'` on `DATETIME(6)` | `2020-01-01 00:00:00.000000` | |
| `DEFAULT CURRENT_TIMESTAMP(6)` | `CURRENT_TIMESTAMP(6)` | `DEFAULT_GENERATED` |
| `DEFAULT (CURRENT_TIMESTAMP(6))`, `(NOW(6))` | `now(6)` | `DEFAULT_GENERATED` |
| `DEFAULT (now())`, `(CURRENT_TIMESTAMP)` on `DATETIME(6)` | `now()` | `DEFAULT_GENERATED` |
| `DEFAULT (LOCALTIMESTAMP(3))` | `now(3)` | `DEFAULT_GENERATED` |
| `DEFAULT (UUID())` | `uuid()` | `DEFAULT_GENERATED` |
| `DEFAULT (1+1)` | `(1 + 1)` | `DEFAULT_GENERATED` |
| `DEFAULT (7)`, `(1.50)`, `(true)` | `7`, `1.50`, `true` | `DEFAULT_GENERATED` |
| `DEFAULT (-1)` | `-(1)` | `DEFAULT_GENERATED` |
| `DEFAULT ('it''s')` | `_utf8mb4\'it\\\'s\'` | `DEFAULT_GENERATED` |
| `DEFAULT ('a\\b')` (the value `a\b`) | `_utf8mb4\'a\\\\b\'` | `DEFAULT_GENERATED` |
| `DEFAULT (concat('a', 'b'))` | `concat(_utf8mb4\'a\',_utf8mb4\'b\')` | `DEFAULT_GENERATED` |

   A literal default is bare text. Every parenthesized default is flagged `DEFAULT_GENERATED`, and its text is the expression with each quote and backslash escaped once more. String literals in it get a charset introducer that names the charset of the connection that created the column (`_latin1` from a latin1 client).
3. Read back (`mysqlDefaultFromStored(text, generated, columnType)`):
   - not generated: the column type decides. `1`/`0` on a boolean column are booleans, a number on a numeric column is a number, anything else is a string.
   - generated: the text is unescaped (`unescapeStoredExpression`), charset introducers and enclosing parentheses are removed, and then a single quoted string, a number, `true`/`false` are literals; `NULL` is no default; `CURRENT_TIMESTAMP`, `LOCALTIME`, `LOCALTIMESTAMP`, and `NOW` are spelled `now(n)`; everything else is an expression under `Overrides["mysql"]`.
4. Normalize = step 3 applied to what step 2 would report (`storedDefault`): the override expression flagged generated, a literal on a `TEXT`/`BLOB`/`JSON` column as its quoted string flagged generated, any other literal as its bare text (`1`/`0` for a boolean).

`-(1)` shows that MySQL rewrites expressions beyond case and spacing. The driver never writes a negative number in parentheses itself (a number on a `TEXT` column is quoted), but an override such as `(-1)` or one with a string literal containing a quote inside a larger expression reads back differently from its declaration and is altered on every run. Declare such defaults in their stored form.

## SQL Server defaults

The SQL Server workflow has these steps:

1. Render (`renderDefaultExpr`): the sqlserver override expression as written, otherwise the literal: `N'it''s'`, `7`, and `1`/`0` for a boolean (T-SQL has no `TRUE`). A default is a constraint; it is written inline (`DEFAULT expr`) on `CREATE TABLE` and `ADD`, and as `ALTER TABLE ... ADD DEFAULT expr FOR column` on an alter. The constraint is left unnamed, so SQL Server names it (`DF__table__column__hash`), and the driver finds it in `sys.default_constraints` when it has to drop it. An identity column gets no default.
2. Store: observed with a probe against SQL Server 2019 (`sys.default_constraints.definition`):

| Written | Stored |
| --- | --- |
| `N'it''s'`, `'x'`, `N''` | `(N'it''s')`, `('x')`, `(N'')` |
| `7`, `-1`, `1.5`, `1.50` | `((7))`, `((-1))`, `((1.5))`, `((1.50))` |
| `1` / `0` on `BIT` | `((1))` / `((0))` |
| `'2020-01-01'` on `DATETIME2` | `('2020-01-01')` |
| `GETDATE()`, `CURRENT_TIMESTAMP` | `(getdate())` |
| `SYSDATETIMEOFFSET()`, `(sysutcdatetime())`, `NEWID()` | `(sysdatetimeoffset())`, `(sysutcdatetime())`, `(newid())` |
| `(1+1)` | `((1)+(1))` |
| `CONVERT(nvarchar(10), 5)` | `(CONVERT([nvarchar](10),(5)))` |
| `NULL` | `(NULL)` |

   Everything is wrapped in one pair of parentheses and each number in another. Function names are lower-cased, type names bracketed.
3. Read back (`sqlServerDefaultFromStored(expr, columnType)`): enclosing parentheses are removed; a single string literal (`'x'` or `N'x'`) or a number is a literal, and `1`/`0` on a `BIT` column are booleans; `NULL` is no default; `CURRENT_TIMESTAMP` is spelled `getdate()`; everything else is an expression under `Overrides["sqlserver"]`.
4. Normalize = step 3 applied to step 1's output.

SQL Server rewrites expressions beyond case and spacing (`1+1` -> `(1)+(1)`, `nvarchar` -> `[nvarchar]`). An override it rewrites this way reads back differently from its declaration and is altered on every run. Declare such defaults in their stored form.

## Limits

A literal that the database reformats on storage never compares equal. Postgres stores `'2020-01-01'` on a timestamp column as `'2020-01-01 00:00:00'::timestamp...`, MySQL as `2020-01-01 00:00:00.000000`. Such a column gets an automatic `SET DEFAULT` on every run, which is noisy and changes nothing. Declare these defaults in their stored form, or as an override expression. Deferred: a full fix would need each driver to reproduce the database's value formatting.
