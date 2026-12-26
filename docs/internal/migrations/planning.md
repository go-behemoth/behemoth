# Planning

This stage turns the introspection report's divergences and ambiguities into a list of candidate `SchemaOperation`s, each with a tier. It decides what kind of change each divergence implies and whether that change is safe to apply automatically. The candidates come out in no order. The Generate stage turns them into an ordered, immutable artifact.

## Operation tiers

Each operation has one of these tiers:

1. Safe/Auto: can be applied automatically.
2. Data Dependent: affects existing data, for example by adding a unique index. It is resolved to either 'Safe' or 'Manual'.
3. Requires Confirmation: can lose data, for example by dropping a table.
4. Manual: should be performed by hand.

## Extra objects in the plan

The introspection stage has already handled extra objects found live. An extra entity that reaches the planning stage was part of the old schema registry, and can now be dropped after the user confirms.

## Differences of a table

A table-level divergence is planned as follows:

- Fresh table (declared, missing live): an `OpCreateTable` candidate, tier Auto. The table in it carries columns only. Each declared index becomes its own `OpAddIndex` and each foreign key its own `OpAddForeignKey`, both tier Auto ([ADR-0024](../decisions/0024-migrating-the-schema.md)).
- Table found live, matches: no candidate.
- Table found live, incompatible object (the view in place of a table): tier Manual. It blocks the plan and has no candidate, until someone resolves it outside the tool.

## Differences of a column

A column-level divergence is planned as follows:

- Declared column missing live, no rename pairing found: an `OpAddColumn` candidate, tier Auto.
- Extra live column, no rename pairing found: an `OpDropColumn` candidate, tier Requires Confirmation. Only a column that was declared before reaches this point:
	- The managed path: the snapshot says which columns were previously declared.
	- The generate-only path: no snapshot exists, and the introspector excludes all extra columns before it passes the live state to the planner.

- Rename-paired columns (from the structural matching of the introspection stage): an `OpRenameColumn` candidate, tier Requires Confirmation.
- Definition divergence (any field `columnsEqual` compares differs: type, length, nullability, primary key, uniqueness, auto-increment, default): an `OpAlterColumn` candidate, built from the declaration with `PrevColumn` set to the live column. The direction decides the tier (full rules and rationale in [Narrowing: `isNarrowingChange(live, declared)`](column_comparison.md#narrowing-isnarrowingchangelive-declared)):

	- Widening (`NOT NULL` removed, length increases, a default is added or changed): tier Auto.
	- Narrowing (any type change, `NOT NULL` added, length decreases, auto-increment added or removed, a default is removed): tier Data Dependent, raised as a `PlanIssue`. It is judged on the normalized declaration (`ColumnFinding.Normalized`), so a type the driver stores identically (uuid in SQLite's BLOB) is not a change, and a string declared without a length is 255, not 0.

- Defaults are compared in the shape introspectors report them, after normalization. Adding or changing one is widening, and removing one is narrowing. Details, per-driver behavior and the limits are in [`defaults.md`](defaults.md).

## Differences of an index

An index-level divergence is planned as follows:

- Declared, missing live: `OpAddIndex`, tier Auto.
- Extra live, unpaired: `OpDropIndex`, tier Auto.
- Definition differs (columns or uniqueness disagree): drop and recreate, because no `OpAlterIndex` kind exists. Both candidates are generated together, and both are tier Auto, since dropping an index alone can't lose row data.

## Differences of a foreign key

A foreign-key-level divergence is planned as follows:

- Declared, missing live: `OpAddForeignKey`, tier Auto.
- Extra live, unpaired: `OpDropForeignKey`, tier Auto. It removes a constraint, not data.
- Definition differs (RefTable/RefColumns/OnDelete disagree): drop and recreate, both halves tier Auto.

## Custom operations

Custom operations follow these rules:

- A developer can add a hand-written operation to the candidate set at Plan time. It is typically a step that affects data and has no structural divergence behind it, for example a backfill.
- These are `CustomMigration`s, declared in code and attached to the plan as they are. They are never tiered or raised as issues, and the Generation stage orders them. See [`custom_migrations.md`](custom_migrations.md).

## Plan issues

A `PlanIssue` presents the candidate operations of one divergence or ambiguity that needs a decision:

```go
type ResolutionOption struct {
	Label      string            // human-readable, for example, "Rename email -> email_address"
	Operations []SchemaOperation // what accepting this option produces -> built by Planning, never by Resolution
}

type PlanIssue struct {
	ID          string // STABLE, content-derived; see resolution.md, Identity stability.
	Table       string
	Description string
	Options     []ResolutionOption
	Default     int // Planning's suggested option index. a hint for the presenter's default selection
}
```

A `PlanIssue`'s `ID` is composed only from the stable artifact the issue is about (for example `table + ":dropped_column:" + columnName`). The computed pairing and the option set aren't part of it. A later run can therefore offer other options for the same issue, even when the database state changes.

## Handled issues and their options

| Issue                                                             | Options offered                                                                                   |
| ----------------------------------------------------------------- | ------------------------------------------------------------------------------------------------- |
| Rename candidate (single structural match)                        | Rename, Drop old and add new independently, Leave as-is |
| Ambiguous rename (multiple equally-plausible candidates)          | Manually pair specific columns, Fall back to independent add/drop for all involved, Leave as-is |
| Narrowing alter (type change, `NOT NULL` added, length shrinks, auto-increment added or removed, default removed) | Apply alter, Leave as-is. Deferred: Apply alter with a specified default for existing rows |
| Table found live as an incompatible object (for example a view)           | none: it blocks, and the message says to resolve it outside the tool |
| Extra live column, never Behemoth-declared                        | none: it is never raised |

"Leave as-is" is offered everywhere it applies. It produces zero operations and is recorded as a decision. With it, a developer who resolves something by hand, directly in the database, tells the system not to ask again.

## The output of planning

The output is a flat set of candidate operations. Each has a tier and, where relevant, a confirmation state (resolved or unresolved).

Plan doesn't order the operations. Two candidates with a real dependency (for example a column addition on a table that this same run creates) are both in the output, unordered. Putting them in sequence belongs to the Generation stage.

## How a candidate is confirmed

The workflow depends on the context:

- Interactive context (local developer machine): each unresolved candidate is presented to accept or reject. Rejecting a proposed `OpRenameColumn` splits it into an independent `OpAddColumn` (auto) and an `OpDropColumn`, which needs its own separate confirmation.
- Non-interactive context (CI): the run fails closed. Any unresolved "Requires Confirmation" candidate blocks the whole run, which lists every such candidate. A destructive or ambiguous candidate never has a default answer when nobody is there to confirm it.
- Multiple ambiguous rename candidates for one column: they appear as a named group in the same review. The developer picks a pairing by hand, or accepts independent adds and drops for all involved columns.

A resolved review session produces a draft that a person can edit, and never a finished artifact. Both paths use this mechanism.

## Invariants

These invariants hold:

- The ID of a `PlanIssue` comes from the artifact that the issue is about, and never from its options. With the options in it, an answer would be lost as soon as a run offers other options.
- The planner never orders operations and never answers a question. Ordering belongs to [generation](generation.md), and answers belong to a person.
