package migration

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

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

	snapshot, err := startingSnapshot(ctx, declared.Schemas, backend.Introspector, runner)
	if err != nil {
		return nil, err
	}
	report := RunIntrospectionFromSnapshotDiff(snapshotAsRegistry(snapshot), declared.Schemas)
	plan, issues, err := BuildPlan(report, declared.Schemas)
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
	m, err := generate.Generator.Generate(resolved, snapshot.Version)
	if errs.IsCode(err, errs.CodeMigrationNothingToGenerate) {
		return &RunResult{Status: StatusNoChanges, Undeclared: undeclaredColumns(report, resolved.Operations),
			Message: "Nothing to apply: the snapshot in the database matches the declared schema."}, nil
	}
	if err != nil {
		return nil, err
	}

	// Rendered before anything is applied: some drivers derive statements
	// from the live schema. A failure stops the run, since the result is the
	// only place that shows the SQL.
	ddl, err := renderMigrationDDL(ctx, *m, generate.Renderer)
	if err != nil {
		return nil, err
	}
	res := &RunResult{Migration: m, Undeclared: undeclaredColumns(report, m.Up)}
	if ddl != nil {
		res.Script = ddl.body
	}
	if !opts.Confirm {
		res.Status = StatusAwaitingConfirmation
		res.Message = fmt.Sprintf("Migration %s is ready. Re-run with --confirm to apply it.", m.ID)
		return res, nil
	}
	if err := runner.Apply(ctx, []Migration{*m}); err != nil {
		return nil, err
	}
	res.Status = StatusApplied
	res.Message = fmt.Sprintf("Migration %s applied.", m.ID)
	return res, nil
}

// startingSnapshot returns the schema that the next migration starts from:
// the snapshot in the database, or an empty one when no migration has run.
// It refuses a database from which no migration can be planned:
//
//   - The ledger and the snapshot disagree about the last migration.
//   - No migration is recorded, and declared tables (current) exist already.
//     Creating them would fail, and nothing says what they hold.
func startingSnapshot(ctx context.Context, current schema.Registry, introspector SchemaIntrospector, runner *DefaultMigrationRunner) (SchemaSnapshot, error) {
	const op = "Migration.startingSnapshot"
	ledger, err := runner.loadLedger(ctx)
	if err != nil {
		return SchemaSnapshot{}, err
	}
	snapshot, err := runner.LoadSnapshot(ctx)
	if err != nil {
		return SchemaSnapshot{}, err
	}
	last := ""
	for _, entry := range ledger {
		last = max(last, entry.ID) // zero-padded, so they order as strings
	}
	if snapshot.Version != last {
		return SchemaSnapshot{}, errs.NewMigrationError(op, errs.CodeMigrationLedgerSnapshotMismatch,
			fmt.Errorf("the ledger's last migration is %s and the snapshot is of %s: the record of this database is damaged, so no migration can be planned from it", orNone(last), orNone(snapshot.Version)))
	}
	if last != "" {
		return snapshot, nil
	}

	existing, _, err := PartitionForBaseline(ctx, current, introspector)
	if err != nil {
		return SchemaSnapshot{}, err
	}
	if len(existing) > 0 {
		names := make([]string, len(existing))
		for i, table := range existing {
			names[i] = table.Table
		}
		return SchemaSnapshot{}, errs.NewMigrationError(op, errs.CodeMigrationTablesWithoutLedger,
			fmt.Errorf("no migration is recorded in this database, but it already has %d of the declared tables: %s. Another tool created them, another run is creating them now, or an earlier run stopped partway on a database that can't roll back DDL, such as MySQL", len(names), strings.Join(names, ", ")))
	}
	return snapshot, nil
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

// givenAnswers is the [ResolutionPresenter] of a run without a folder. It
// asks nobody and keeps nothing: the answers come with the run.
type givenAnswers struct {
	answers map[string]string   // RunOptions.Answers
	leave   []string            // RunOptions.Leave
	keep    map[string]keepRule // by question ID

	decisions map[string]int
	open      []Question // the questions that are left without an answer
}

// Present implements [ResolutionPresenter].
func (g *givenAnswers) Present(_ context.Context, issues []PlanIssue, _ map[string]int) error {
	entries := make([]draftEntry, len(issues))
	for i, issue := range issues {
		entries[i] = openEntry(issue)
	}
	if refused := applyGiven(entries, g.answers); len(refused) > 0 {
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
