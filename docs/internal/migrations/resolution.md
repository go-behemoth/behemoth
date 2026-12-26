# Resolution

This stage presents the `PlanIssue`s that the Planning stage generated to the user, and produces a resolved set of operations.

## How the questions are asked

Several media can carry the questions and the answers. The design picks one as the default, and the others can replace it behind a single interface:

```go
type ResolutionPresenter interface {
	// Present writes/updates whatever medium holds unresolved issues,
	// alongside decisions already made in a prior session, so a partial
	// resolution session is never silently discarded.
	Present(ctx context.Context, issues []PlanIssue, priorDecisions map[string]int) error
	// Collect reads back developer decisions, keyed by PlanIssue.ID.
	Collect(ctx context.Context) (decisions map[string]int, err error)
}
```

The media are:

- Editable draft file, the default: stored on disk, so it can be compared in git and survives process restarts.
- Live terminal prompt: a thin front end. It writes every answer to the same file immediately and never holds one only in process memory.
	- A prompt without a backing file is not allowed, because an interrupted session must not lose decisions already made. Other tools whose flows are only interactive fail this way: an interrupted or non-interactive run has no persisted answer to fall back on.
- Remote or shared registry: suits teams and setups with several environments. A self-hosted default doesn't need it. Deferred: it has no implementation, and the interface accommodates one without a redesign.
- Programmatic resolver: a developer-supplied callback that resolves specific issue IDs in code, for CI automation of known or expected changes. It uses the same interface.

A non-interactive run with any unresolved issue fails closed. It is aborted, and lists every unresolved `PlanIssue.ID` with its available options. A destructive or ambiguous issue has no default answer in an unattended context.

## How a run uses the draft

A `PlanIssue.ID` is stable and derived from content (the table, the kind, and the names of the columns, indexes, or foreign keys involved), so it identifies an issue across runs. The draft file on disk is a list of `{id, description, options, chosen: <index or null>}` entries. On every later run:

1. Planning derives the current issue set again. It is a pure function and doesn't depend on any persisted state.
2. Resolution loads the existing draft file, if there is one, and matches by `ID`. An issue whose `ID` already has a non-null `chosen` value in the file counts as resolved and is never presented again.
3. Only issues with a new ID, one that isn't in the old draft, are appended as pending for the developer to address.
4. An issue whose `ID` no longer appears, because live state changed and the divergence is gone, is dropped from the next draft.

How it is built (2026-10-25), with the plan in [`../plans/migration_questions.md`](../plans/migration_questions.md):

- A new issue stays pending. `FilePresenter.Present` writes it with `"chosen": null` and the planner's suggestion as `"default"`, a hint that is never read as an answer. `ResolveIssues` fails closed on it with `unresolved_issues`, and the command line lists each open issue with its options. Before this, a new issue was written with its default chosen and read back in the same run, so nobody decided it.
- The terminal prompt: `PromptPresenter` embeds the `FilePresenter` of the draft. Its `Present` asks each open issue, a new one or a stale one, and writes each answer to the file before it asks the next, so that an interrupted session loses no answer. `RunOptions.Presenter` puts it in front of the draft. The command line does so when its input is a terminal, unless `-no-input` is given.
- Answers given in advance: `FilePresenter.Given` holds answers decided before the run, by question ID and option label. They are the command line's `-answer` flags. `Present` writes them into the draft before a prompt asks anything. A label that is not an option, or an ID the run does not raise, is refused with `invalid_answer`. An answer names a label and not an index, so that one given against other options can't select a different option.
- The other media of the list above are later steps of the plan: an editor round trip, a local web page, and answers as data for the standalone service.
- `ResolveIssues` keeps its `interactive` parameter, and no longer reads it: a presenter that asks does so in `Present`.

## Identity stability

This stage depends on one property above all: a `PlanIssue`'s `ID` must be derived from the artifact it describes, and not from the resolution options that Planning has computed. Without it, the following scenarios fail:

### A pending question whose options change

When the option set of a pending issue changes between runs, the old issue can be discarded and the new one written. This happens when the user changes the live state by hand in the meantime, for example when a new column appears that is also a structurally plausible rename target, which turns a single-candidate rename into an ambiguous one.

The issue's `ID` is unchanged, because it comes from the stable side of the divergence: the artifact that is live or declared. Resolution presents the issue again with the new option set. No decision is lost and no issue is duplicated.

### An answered question whose options change

A confirmed decision whose option set changes is handled as follows:

- An already-confirmed issue's option set changes before the draft is consumed: a new candidate appears after the developer already chose an option, but before `Generate` has run.
	- A confirmed decision is sticky. Planning doesn't reopen it when a later run finds a new candidate, because that could discard what a person decided. The draft shows a warning at that entry instead: "resolved as X; a new candidate (Y) has since appeared; review recommended." Only the developer can reopen it.
- A pending issue's underlying divergence disappears entirely, because it was fixed outside the tool or the model change was reverted. Its `ID` no longer appears in the issue set of the next run, and the entry is dropped from the draft.
- Two unrelated issues could collide on one ID. An ID therefore always includes the table name and the operation kind alongside the artifact name, so that divergences in different tables never get the same one.

## An invalid draft

A hand-edited draft may contain a malformed decision: an out-of-range option index, two options marked chosen, a decision recorded against an `ID` that no longer exists in the current issue set. `Collect` must treat any such entry as invalid and still pending, and report it as an error to review. It must not fall back to any option, including `Default`.

## The life of a draft

A draft is scoped to a single generation session and doesn't accumulate. Once `Generate` consumes a `ResolvedOperationSet` and freezes a `Migration`, the draft is consumed or archived. A future `generate` run would otherwise compare against it, although the previous state has moved forward and the old entries no longer correspond to anything Planning could regenerate.

How it is built (2026-10-24):

- `ResolveIssues` lists in `ResolvedOperationSet.Consumed` the issues whose chosen option produced operations. After the migration's files are written, `consumeAnswers` passes them to the presenter's `Consume` (`ResolutionConsumer`, which `FilePresenter` implements), and the run's message says how many were removed. A preview removes nothing.
- "Leave as-is" answers stay. They produce no operation, and they are the way to say "don't ask again". Every issue's default is "Leave as-is", so a kept answer, or a question that starts over, never changes the database.
- An issue's ID names only its artifact (`alter_column_users_plan`). Before this, an "Apply alter" answer stayed in the draft until a run in which the issue was absent, and a second narrowing of the same column, with no run in between, was altered without a question.
- If a written migration is deleted before it is applied and generated again, its questions come back with their defaults and have to be answered again.
- A kept "Leave as-is" answer also answers a later, different change to the same column. It changes nothing, but the developer is not told that the change differs. Storing a fingerprint of the divergence with each answer would flag it.
- The migration's files are written first. If `Consume` fails, the run returns `draft_write_failed` with the IDs to remove by hand, and the files stay.

## The output of resolution

The output is a `ResolvedOperationSet`. Every operation in it either has an automatic tier, and never required a decision, or was resolved by a person in this stage. `Generate` accepts only this type, never `MigrationPlan` or raw `PlanIssue` data, so code that bypasses Resolution doesn't compile.

```go
type ResolvedOperationSet struct {
	Operations []SchemaOperation
	Custom     []CustomMigration
}
```

## Invariants

These invariants hold:

- A run without a person fails closed on an open question. A default answer to a destructive question would lose data that nobody agreed to lose.
- Every answer is on disk before the next question is asked. An interrupted session would otherwise lose decisions.
- An invalid entry of a draft counts as unanswered. Any fallback, the planner's suggestion included, would be a decision that nobody made.
- An answered question stays answered. Only the developer opens it again.
