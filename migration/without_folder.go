package migration

import (
	"context"
	"fmt"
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
			"RunOptions.Presenter is set together with MigrationConfig.NoFolder: a presenter keeps its answers for a later run, and without a folder there is nowhere to keep them", nil)
	}
	generate, err := generateDeps(op, cfg, declared, backend, openQuestions{})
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
	// The number follows the snapshot this run plans from, and not the
	// ledger. Two runs that planned from the same snapshot then pick the
	// same number, and the ledger accepts it once. A number read from the
	// ledger after another run had finished would be accepted, for a plan
	// that doesn't know about that run's change. See ADR-0018.
	m, _, err := planNext(ctx, report, declared.Schemas, nil, snapshot.Version, generate, false)
	if errs.IsCode(err, errs.CodeMigrationNothingToGenerate) {
		return &RunResult{Status: StatusNoChanges, Message: "Nothing to apply: the declared schema matches the snapshot in the database."}, nil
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
	res := &RunResult{Migration: m}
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

// openQuestions is a [ResolutionPresenter] without any answer, so a run that
// raises a question stops and names it.
type openQuestions struct{}

// Present implements [ResolutionPresenter].
func (openQuestions) Present(context.Context, []PlanIssue, map[string]int) error { return nil }

// Collect implements [ResolutionPresenter].
func (openQuestions) Collect(context.Context) (map[string]int, error) { return nil, nil }
