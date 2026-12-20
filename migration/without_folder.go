package migration

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/schema"
)

// The managed path without a folder (MigrationConfig.NoFolder). Migrate plans
// the next migration and applies it in one run. The ledger and the snapshot
// in the database are the only history, so nothing here reads or writes a
// file. See ADR-0018.

// ValidateMigrationConfig checks cfg together with the application's custom
// migrations (custom). With MigrationConfig.NoFolder set, it returns a
// configuration error in these cases:
//
//   - the path is not PathManaged: only that path keeps a history in the
//     database
//   - FolderPath is set
//   - there is a custom migration: only the files of a folder record which
//     custom migrations ran, so each run would apply it again
//
// engine.Prepare, Generate, and Migrate call it.
func ValidateMigrationConfig(cfg MigrationConfig, custom []CustomMigration) error {
	const op = "MigrationConfig.Validate"
	if !cfg.NoFolder {
		return nil
	}
	if cfg.Path != PathManaged {
		return errs.NewConfigurationError(op,
			fmt.Sprintf("MigrationConfig.NoFolder needs Path %q, and Path is %q", PathManaged, cfg.Path), nil)
	}
	if cfg.FolderPath != "" {
		return errs.NewConfigurationError(op,
			fmt.Sprintf("MigrationConfig.NoFolder is set together with FolderPath %q: leave one of them out", cfg.FolderPath), nil)
	}
	if len(custom) > 0 {
		names := make([]string, len(custom))
		for i, c := range custom {
			names[i] = c.Name
		}
		return errs.NewConfigurationError(op,
			fmt.Sprintf("MigrationConfig.NoFolder can't run custom migrations (%s): only the files of a migration folder record which ones ran", strings.Join(names, ", ")), nil)
	}
	return nil
}

// migrateWithoutFolder plans the migration from the snapshot to the declared
// schema (declared) and, with opts.Confirm, applies it. Without opts.Confirm
// the result holds the migration and its script, and the database is
// unchanged.
//
// Several runs can start at once, such as one for each replica of a service.
// The driver's lock lets one of them apply at a time, and the ledger refuses
// the others, because they planned the same number. Each of those plans again
// from the snapshot that the faster run left.
func migrateWithoutFolder(ctx context.Context, op string, cfg MigrationConfig, declared Declared, backend Backend, opts RunOptions) (*RunResult, error) {
	if opts.Presenter != nil {
		return nil, errs.NewConfigurationError(op,
			"RunOptions.Presenter is set together with MigrationConfig.NoFolder: a presenter keeps its answers for a later run, and without a folder there is nowhere to keep them. Use RunOptions.Answers", nil)
	}
	answers := &givenAnswers{answers: opts.Answers, leave: opts.Leave}
	generate, err := generateDeps(op, cfg, declared, backend, answers)
	if err != nil {
		return nil, err
	}
	if err := checkManagedBackend(op, backend); err != nil {
		return nil, err
	}
	runner := NewMigrationRunner(backend.DB, backend.Driver, cfg, opts.Telemetry)

	for {
		snapshot, err := startingSnapshot(ctx, declared.Schemas, backend.Introspector, runner)
		if err != nil {
			return nil, err
		}
		res, err := planWithoutFolder(ctx, snapshot, declared.Schemas, generate.Generator, answers)
		if err != nil || res.Status == StatusNoChanges {
			return res, err
		}
		err = runWithoutFolder(ctx, res, runner, generate.Renderer, opts.Confirm)
		if err == nil {
			return res, nil
		}
		// The snapshot only moves when a migration is recorded, so each new
		// attempt follows one that another run has applied.
		now, loadErr := runner.LoadSnapshot(ctx)
		if loadErr != nil || now.Version == snapshot.Version {
			return nil, err
		}
		runner.tel.Logger.Info(ctx, "another run applied a migration first, planning again",
			behemoth.M{"planned_from": orNone(snapshot.Version), "now": orNone(now.Version)})
	}
}

// planWithoutFolder plans the migration from snapshot to the declared schema
// (current). The result's status is StatusNoChanges when there is nothing to
// do, and StatusAwaitingConfirmation when it holds a migration. With an open
// question, it returns the questions together with the error.
func planWithoutFolder(ctx context.Context, snapshot SchemaSnapshot, current schema.Registry, generator MigrationGenerator, answers *givenAnswers) (*RunResult, error) {
	report := RunIntrospectionFromSnapshotDiff(snapshotAsRegistry(snapshot), current)
	plan, issues, err := BuildPlan(report, current)
	if err != nil {
		return nil, err
	}
	answers.keep = keepUndeclaredColumns(report, issues)
	resolved, err := ResolveIssues(ctx, plan, issues, answers, false)
	if err != nil {
		if len(answers.open) == 0 {
			return nil, err
		}
		return &RunResult{Status: StatusOpenQuestions, Questions: answers.open,
			Message: fmt.Sprintf("%d question(s) have no answer, so nothing was applied.", len(answers.open))}, err
	}
	// The number follows the snapshot this run plans from, and not the
	// ledger. Two runs that planned from the same snapshot then pick the
	// same number, and the ledger accepts it once. A number read from the
	// ledger after another run had finished would be accepted, for a plan
	// that doesn't know about that run's change. See ADR-0018.
	m, err := generator.Generate(resolved, snapshot.Version)
	if errs.IsCode(err, errs.CodeMigrationNothingToGenerate) {
		res := &RunResult{Status: StatusNoChanges, Undeclared: undeclaredColumns(report, resolved.Operations), Left: leftColumns(issues, answers.decisions),
			Message: "Nothing to apply: the snapshot in the database matches the declared schema."}
		if len(res.Left) > 0 {
			res.Message = fmt.Sprintf("Nothing to apply: the snapshot in the database matches the declared schema, except for %d column(s) left as they are.", len(res.Left))
		}
		return res, nil
	}
	if err != nil {
		return nil, err
	}
	return &RunResult{Status: StatusAwaitingConfirmation, Migration: m, Undeclared: undeclaredColumns(report, m.Up), Left: leftColumns(issues, answers.decisions),
		Message: fmt.Sprintf("Migration %s is ready. Re-run with --confirm to apply it.", m.ID)}, nil
}

// runWithoutFolder renders the script of the planned migration into res and,
// with confirm, applies the migration.
//
// The script comes first: some drivers derive statements from the live
// schema. A failure to render stops the run, since the result is the only
// place that shows the SQL.
func runWithoutFolder(ctx context.Context, res *RunResult, runner *DefaultMigrationRunner, renderer MigrationRenderer, confirm bool) error {
	ddl, err := renderMigrationDDL(ctx, *res.Migration, renderer)
	if err != nil {
		return err
	}
	if ddl != nil {
		res.Script = ddl.body
	}
	if !confirm {
		return nil
	}
	if err := runner.Apply(ctx, []Migration{*res.Migration}); err != nil {
		return err
	}
	res.Status = StatusApplied
	res.Message = fmt.Sprintf("Migration %s applied.", res.Migration.ID)
	return nil
}

// startingSnapshot returns the schema that the next migration starts from:
// the snapshot in the database, or an empty one when no migration has run.
// It refuses a database from which no migration can be planned:
//
//   - The ledger and the snapshot disagree about the last migration.
//   - No migration is recorded, and declared tables (current) exist already.
//     Creating them would fail, and nothing says what they hold.
//
// Both can also be another run's migration that is only half visible. So
// before it refuses, it waits for that run ([MigrationWaiter]) and reads the
// database again, for as long as the record of the database keeps changing.
func startingSnapshot(ctx context.Context, current schema.Registry, introspector SchemaIntrospector, runner *DefaultMigrationRunner) (SchemaSnapshot, error) {
	seen, refused, err := readState(ctx, current, introspector, runner)
	for err == nil && refused != nil {
		if waiter, ok := runner.driver.(MigrationWaiter); ok {
			if err := waiter.WaitForMigration(ctx, runner.cfg.TableName); err != nil {
				return SchemaSnapshot{}, err
			}
		}
		before := seen
		seen, refused, err = readState(ctx, current, introspector, runner)
		if err == nil && refused != nil && seen.last == before.last && seen.snapshot.Version == before.snapshot.Version {
			return SchemaSnapshot{}, refused
		}
	}
	return seen.snapshot, err
}

// databaseState is what a database says about its migrations.
type databaseState struct {
	last     string // the ledger's last migration, "" = none
	snapshot SchemaSnapshot
}

// readState reads the database's state once. refused says why no migration
// can be planned from it, and is nil when one can.
func readState(ctx context.Context, current schema.Registry, introspector SchemaIntrospector, runner *DefaultMigrationRunner) (state databaseState, refused, err error) {
	const op = "Migration.startingSnapshot"
	ledger, err := runner.loadLedger(ctx)
	if err != nil {
		return state, nil, err
	}
	if state.snapshot, err = runner.LoadSnapshot(ctx); err != nil {
		return state, nil, err
	}
	for _, entry := range ledger {
		state.last = max(state.last, entry.ID) // zero-padded, so they order as strings
	}
	if state.snapshot.Version != state.last {
		return state, errs.NewMigrationError(op, errs.CodeMigrationLedgerSnapshotMismatch,
			fmt.Errorf("the ledger's last migration is %s and the snapshot is of %s: the record of this database is damaged, so no migration can be planned from it", orNone(state.last), orNone(state.snapshot.Version))), nil
	}
	if state.last != "" {
		return state, nil, nil
	}

	existing, _, err := PartitionForBaseline(ctx, current, introspector)
	if err != nil || len(existing) == 0 {
		return state, nil, err
	}
	names := make([]string, len(existing))
	for i, table := range existing {
		names[i] = table.Table
	}
	return state, errs.NewMigrationError(op, errs.CodeMigrationTablesWithoutLedger,
		fmt.Errorf("no migration is recorded in this database, but it already has %d of the declared tables: %s. Another tool created them, or an earlier run stopped partway on a database that can't roll back DDL, such as MySQL", len(names), strings.Join(names, ", "))), nil
}

func orNone(id string) string {
	if id == "" {
		return "none"
	}
	return id
}

// keepUndeclaredColumns changes the questions (issues) about columns that
// exist and that nothing declares anymore, so that each of them has an option
// that keeps the column. It returns what RunOptions.Leave may do with each
// question, by ID.
//
// The planner asks about every such column. Without a folder most of them
// stay without a question: a rollback to a release without the column would
// otherwise stop on it, and leaving a column loses nothing. See ADR-0018.
func keepUndeclaredColumns(report *IntrospectionReport, issues []PlanIssue) map[string]keepRule {
	rules := make(map[string]keepRule, len(issues))
	byID := make(map[string]*PlanIssue, len(issues))
	for i := range issues {
		rules[issues[i].ID] = keepWhenListed
		byID[issues[i].ID] = &issues[i]
	}

	for table, found := range report.Tables {
		for _, f := range found.Columns {
			if f.Kind != ColExtraLive {
				continue
			}
			id := dropColumnID(table, f.Name)
			rules[id] = keepAlways
			if blocksInserts(*f.Live) {
				rules[id] = keepNever
				byID[id].Description += blockedInserts(table, f.Name)
			}
		}

		for _, r := range found.Renames {
			id := renameColumnID(table, r.From.Name, r.To.Name)
			label := fmt.Sprintf("Keep %s, add %s", r.From.Name, r.To.Name)
			if r.Ambiguous {
				id = renameGroupIssueID(table, r.GroupID)
				label = "Keep the old columns, add the new ones"
				rules[id] = keepNever
			}
			addInsteadOfLeaving(byID[id], label)
			if r.From.Name != "" && blocksInserts(r.From) {
				rules[id] = keepNever
				byID[id].Description += blockedInserts(table, r.From.Name)
			}
		}
	}
	return rules
}

// keepRule says when a question is settled by its default option, which keeps
// what the database has, without an answer in RunOptions.Answers.
type keepRule int

const (
	keepNever      keepRule = iota // it needs an answer for the run
	keepWhenListed                 // when RunOptions.Leave lists it
	keepAlways
)

// addInsteadOfLeaving replaces the last option of a question about a rename,
// "Leave as-is", by one with the given label that adds the declared columns
// and keeps the existing ones. Leaving all of it would leave a declared
// column out of the database, and every query for it would fail.
//
// The option before it drops the existing columns and adds the declared
// ones, so it holds the operations to take over.
func addInsteadOfLeaving(issue *PlanIssue, label string) {
	last := len(issue.Options) - 1
	var add []SchemaOperation
	for _, op := range issue.Options[last-1].Operations {
		if op.Kind == OpAddColumn {
			add = append(add, op)
		}
	}
	issue.Options[last] = ResolutionOption{Label: label, Operations: add}
}

// blocksInserts reports whether an insert that doesn't name column fails. No
// insert names a column that nothing declares.
func blocksInserts(column schema.Column) bool {
	if column.Nullable || column.AutoInc || hasDefault(column) {
		return false
	}
	for _, override := range column.Overrides {
		if override.AutoInc != nil && *override.AutoInc {
			return false
		}
	}
	return true
}

func blockedInserts(table, column string) string {
	return fmt.Sprintf(" %q is NOT NULL and has no default, so every insert into %s fails while it stays.", column, table)
}

// undeclaredColumns returns the question about each column in report that
// exists, that nothing declares, and that is still there after ops. They are
// in the order of their IDs.
func undeclaredColumns(report *IntrospectionReport, ops []SchemaOperation) []Question {
	gone := map[string]bool{}
	for _, op := range ops {
		if op.Kind == OpDropColumn || op.Kind == OpRenameColumn {
			gone[dropColumnID(op.Table, op.ColumnName)] = true
		}
	}
	var questions []Question
	add := func(table string, column schema.Column) {
		issue := dropColumnIssue(table, column)
		if gone[issue.ID] {
			return
		}
		gone[issue.ID] = true // an ambiguous rename lists a column once for each group member
		questions = append(questions, openEntry(issue).question())
	}
	for table, found := range report.Tables {
		for _, f := range found.Columns {
			if f.Kind == ColExtraLive {
				add(table, *f.Live)
			}
		}
		for _, r := range found.Renames {
			if r.From.Name != "" {
				add(table, r.From)
			}
		}
	}
	slices.SortFunc(questions, func(a, b Question) int { return strings.Compare(a.ID, b.ID) })
	return questions
}

// leftColumns returns the questions in issues about a declared column that
// the run's decisions leave different from its declaration, each with its
// answer. They are in the order of their IDs.
//
// Only a narrowing change can be left that way. A column that nothing
// declares is in undeclaredColumns, and an answer that keeps the old column
// of a possible rename still adds the declared one.
func leftColumns(issues []PlanIssue, decisions map[string]int) []Question {
	var questions []Question
	for _, issue := range issues {
		chosen := decisions[issue.ID]
		if !narrows(issue) || len(issue.Options[chosen].Operations) > 0 {
			continue
		}
		q := openEntry(issue).question()
		q.Chosen = &chosen
		questions = append(questions, q)
	}
	slices.SortFunc(questions, func(a, b Question) int { return strings.Compare(a.ID, b.ID) })
	return questions
}

// narrows reports whether issue is the question about a narrowing change,
// whose first option alters the column.
func narrows(issue PlanIssue) bool {
	ops := issue.Options[0].Operations
	return len(ops) == 1 && ops[0].Kind == OpAlterColumn
}

// givenAnswers is the [ResolutionPresenter] of a run without a folder. It
// asks nobody and keeps nothing: the answers come with the run. A run that
// plans again uses the same value.
type givenAnswers struct {
	answers map[string]string   // RunOptions.Answers
	leave   []string            // RunOptions.Leave
	keep    map[string]keepRule // by question ID

	decisions map[string]int
	open      []Question      // the questions that are left without an answer
	raised    map[string]bool // the IDs of the questions of every attempt so far
}

// Present implements [ResolutionPresenter].
func (g *givenAnswers) Present(_ context.Context, issues []PlanIssue, _ map[string]int) error {
	entries := make([]draftEntry, len(issues))
	ids := map[string]bool{}
	for i, issue := range issues {
		entries[i] = openEntry(issue)
		ids[issue.ID] = true
	}
	// A question that an earlier attempt raised and this one doesn't was
	// settled by the run that was faster. Its answer isn't a mistake.
	answers := maps.Clone(g.answers)
	maps.DeleteFunc(answers, func(id, _ string) bool { return g.raised[id] && !ids[id] })
	if g.raised == nil {
		g.raised = map[string]bool{}
	}
	maps.Copy(g.raised, ids)
	if refused := applyGiven(entries, answers); len(refused) > 0 {
		return errs.NewMigrationError("Migration.Answers", errs.CodeMigrationInvalidAnswer, errors.New(strings.Join(refused, "; ")))
	}
	g.decisions, g.open = map[string]int{}, nil
	for _, e := range entries {
		rule := g.keep[e.ID]
		switch {
		case e.Chosen != nil:
			g.decisions[e.ID] = *e.Chosen
		case rule == keepAlways, rule == keepWhenListed && slices.Contains(g.leave, e.ID):
			g.decisions[e.ID] = e.Default
		default:
			g.open = append(g.open, e.question())
		}
	}
	// The planner goes through the tables in no fixed order.
	slices.SortFunc(g.open, func(a, b Question) int { return strings.Compare(a.ID, b.ID) })
	return nil
}

// Collect implements [ResolutionPresenter].
func (g *givenAnswers) Collect(context.Context) (map[string]int, error) { return g.decisions, nil }
