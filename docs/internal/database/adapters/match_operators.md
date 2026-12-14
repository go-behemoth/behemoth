# Match operators: values taken literally

This document explains how the adapters write the match operators (`clause.OpContains`, `OpStartsWith`, and `OpEndsWith`) so that the value matches only itself, on every database.

The code lives in:

- `clause/clause.go`: the operators and their contract
- `storage/adapters/clause_builder.go`: `likeEscape`, `likeEscaper`, `escapeLike`, and `likeSQL`, which every SQL adapter uses, GORM and Bun included
- `storage/adapters/mongo/mongo.go`: `quoteRegex`, which `buildMongoCondition` uses

## The contract

A match operator selects the rows whose string field contains the value, starts with it, or ends with it. No character of the value is a wildcard or pattern syntax. [ADR-0016](../../decisions/0016-retiring-a-version-of-the-master-secret.md) depends on this: `emailpassword` counts the password hashes made under a key version with `OpContains` on `,kv=<version>$`. If MongoDB read that `$` as the end of the string, the count would find no hash and let the version retire.

## SQL: `LIKE` with an escape character

Each operator becomes `(<field> LIKE <placeholder> ESCAPE '!')`. The bound value is the escaped value with `%` around it:

| Operator | Pattern |
| --- | --- |
| `OpContains` | `%<escaped>%` |
| `OpStartsWith` | `<escaped>%` |
| `OpEndsWith` | `%<escaped>` |

`escapeLike` puts `!` before each character that a pattern reads as special:

- `!`: the escape character itself
- `%` and `_`: the wildcards of every engine
- `[`: the start of a set of characters on SQL Server, such as `[a-c]`

Every engine reads `!` followed by any other character as that character, so one escaped value means the same on all of them, and one builder serves every SQL adapter and GORM and Bun over any engine. SQL Server documents this for a character that isn't a wildcard. The contract test shows it for `[` on SQLite, PostgreSQL, and MySQL.

The escape character isn't the usual backslash because the spelling of `ESCAPE '\'` differs between engines. MySQL also reads a backslash in a string literal as an escape, so it needs `ESCAPE '\\'`, and PostgreSQL and SQL Server need `ESCAPE '\'`. `!` is written the same way everywhere. Naming an escape character also turns off the default one of PostgreSQL and MySQL, which is a backslash, so a `\` in the value matches a backslash.

A value that isn't a string is formatted with `fmt.Sprint` before it is escaped.

## MongoDB: a quoted regular expression

Each operator becomes a `$regex` on the field:

| Operator | Expression |
| --- | --- |
| `OpContains` | `<quoted>` |
| `OpStartsWith` | `^<quoted>` |
| `OpEndsWith` | `<quoted>\z` |

`quoteRegex` quotes the value with `regexp.QuoteMeta`, which puts a backslash before each of `\.+*?()|[]{}^$`. MongoDB runs the expression with PCRE, which reads a backslash before any character other than a letter or a digit as that character, so Go's quoting holds there.

`OpEndsWith` ends at `\z`, the end of the string. A `$` also matches before a newline at the end, so with `$`, `end` would match `"end\n"`, which `LIKE '%end'` doesn't match.

## Letter case

`[Limit]` Whether letter case counts depends on the engine. The contract backends give these results:

- PostgreSQL and MongoDB: case counts. `mixed` doesn't match `MiXeD`.
- SQLite: case doesn't count for ASCII letters, since its `LIKE` ignores their case.
- MySQL and SQL Server: case doesn't count with the default collations of the test containers. On these engines the column's collation decides.

The doc comment of the match operators says that case depends on the database. The values ADR-0016 matches are lowercase, as is the text they are matched against, so case doesn't change its counts. See `docs/ongoing.md`.

## Tests

| Test | File | What it covers |
| --- | --- | --- |
| `matchOperatorsContract`, part of `TestStoreContract` | `tests/store/contract_test.go` | all 13 contract backends: plain SQL, GORM, and Bun over SQLite, PostgreSQL, MySQL, and SQL Server, and MongoDB. Each stored value holds a special character, next to a value that would match only if that character were read as special. `FindMany` and `Count` must return the matches worked out in Go |
| `TestBuildSQLiteWhereClauseEdgeCases` | `tests/storage/sqladapter_test.go` | the patterns the SQL builder binds for `!`, `%`, `_`, `[`, and `\` |
| `TestBuildMongoFilterEdgeCases` | `tests/storage/mongoadapter_test.go` | the quoted expressions, with `$` and `\z` |
