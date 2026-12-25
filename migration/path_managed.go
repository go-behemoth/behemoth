package migration

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/schema"
	"github.com/go-behemoth/behemoth/telemetry"
)

type RunState string

const (
	StateFirstRunEmpty                   RunState = "first_run_empty"
	StateFirstRunAwaitingBaselineConfirm RunState = "first_run_awaiting_confirm"
	StateOngoing                         RunState = "ongoing"
)

type RunStatus string

const (
	StatusApplied              RunStatus = "applied"
	StatusAwaitingConfirmation RunStatus = "awaiting_confirmation"
	StatusNoChanges            RunStatus = "no_changes"

	// StatusOpenQuestions is the status of a run with
	// MigrationConfig.NoFolder that stopped on questions without an answer.
	// It comes with an error.
	StatusOpenQuestions RunStatus = "open_questions"
)

type RunResult struct {
	Status RunStatus

	// Migration is the migration that Message is about: the one that is
	// written, or the first one that waits to be applied. After a run that
	// applied several, it is the last of them.
	Migration *Migration
	Message   string // CLI-ready human text; not meant to be parsed

	// Applied lists the migrations that this run applied, and the baseline
	// it recorded, in order.
	Applied []Migration

	// Waiting lists the migrations in FolderPath that the database doesn't
	// have, in the order in which Migrate applies them. Only a run on
	// PathManaged that stopped because of them sets it: Migrate without
	// RunOptions.Confirm, for example, or Generate, which can't plan the
	// next migration before these are applied.
	Waiting []Migration

	// Script is Migration as the database's own script, such as SQL. Only a
	// run with MigrationConfig.NoFolder sets it: on the other runs the script
	// is a file next to the migration's. It is empty when the Backend has no
	// Renderer.
	Script string

	// Questions are the questions that stopped the run, which is none
	// unless Status is StatusOpenQuestions. RunOptions.Answers takes their
	// answers.
	Questions []Question

	// Undeclared is, for each column that stays in the database although
	// nothing declares it anymore, the question that asks whether to drop
	// it. The question is settled: the column stays until a run's
	// RunOptions.Answers picks the option that drops it. Such a column is
	// left behind by a plugin that is no longer used, for example.
	Undeclared []Question

	// Left is the question about each column that still differs from its
	// declaration, because an answer or RunOptions.Leave left it as it is: a
	// column that stays longer than the declared one, for example. Show them
	// to the user. An ID in RunOptions.Leave also settles the question about
	// a later change to the same column, and nothing else tells of it.
	//
	// Each run lists them again until the column changes. An answer in
	// RunOptions.Answers changes it, and comes before RunOptions.Leave.
	//
	// Only a run with MigrationConfig.NoFolder sets Questions, Undeclared,
	// and Left.
	Left []Question
}

// The managed path (Path I) has two entry points, one per thing a developer
// asks for. RunManagedGenerate writes the next migration file and never
// changes the database. RunManagedApply applies the files that are waiting
// and never writes one. A new migration is therefore always reviewed between
// the two calls.
//
// One folder serves several databases, such as those of each developer, of
// CI, and of production. Any of them can lack more than one migration.
//
// Both start from DetermineRunState, so they agree on where a database
// stands: untouched, waiting for its baseline to be recorded, or ongoing.
// Both serve PathManaged alone and return a configuration error for any
// other path, before they create the folder or read the database. Generate
// and Migrate build deps from a Backend and call them.

// RunManagedGenerate produces the next migration of the managed path: the
// baseline of a database that already holds declared tables, or else the
// difference between the declaration and the snapshot. Without confirmWrite
// it reports that migration. With it, it writes the .json and its script to
// FolderPath for review (writeForReview).
//
// It generates nothing while a migration on disk is unapplied: the snapshot
// the next one is compared with would be out of date.
func RunManagedGenerate(
	ctx context.Context,
	cfg MigrationConfig,
	declared Declared,
	deps MigrationDeps,
	confirmWrite bool,
) (*RunResult, error) {
	const op = "Migration.RunManagedGenerate"
	if err := checkPath(op, cfg, PathManaged); err != nil {
		return nil, err
	}
	if err := EnsureMigrationFolder(cfg); err != nil {
		return nil, err
	}
	state, disk, err := DetermineRunState(ctx, cfg, deps)
	if err != nil {
		return nil, err
	}

	switch state {
	case StateFirstRunEmpty:
		candidates, _, err := PartitionForBaseline(ctx, declared.Schemas, deps.Introspector)
		if err != nil {
			return nil, err
		}
		if len(candidates) == 0 {
			return generateNext(ctx, cfg, declared, deps, confirmWrite)
		}
		baseline, err := buildBaselineMigrationOnly(ctx, candidates, deps)
		if err != nil {
			return nil, err
		}
		if !confirmWrite {
			return &RunResult{Status: StatusAwaitingConfirmation, Migration: baseline,
				Message: fmt.Sprintf("Some declared tables already exist, so the first migration is a baseline that records them (not yet written). Re-run with --confirm to write it to %s.", cfg.FolderPath)}, nil
		}
		written, err := writeForReview(ctx, cfg, deps, *baseline)
		if err != nil {
			return nil, err
		}
		return &RunResult{Status: StatusGenerated, Migration: baseline,
			Message: fmt.Sprintf("Baseline migration written to %s. Review it, then run migrate to record it.", written)}, nil

	case StateFirstRunAwaitingBaselineConfirm:
		if len(disk) > 1 {
			// The files after the baseline build on it, so it isn't written
			// again. RunManagedApply compares it with this database.
			return waitingToGenerate(disk), nil
		}
		existing := disk[0]
		regenerated, err := regenerateBaseline(ctx, declared, deps, existing)
		if err != nil {
			return nil, err
		}
		if migrationsEqual(existing, *regenerated) {
			return &RunResult{Status: StatusAwaitingConfirmation, Migration: &existing, Waiting: disk,
				Message: fmt.Sprintf("Baseline migration %s is written and waiting. Run migrate to record it.", existing.ID)}, nil
		}
		// Live schema drifted since the baseline was written: a stale
		// review is never recorded. It is written again, and reviewed again.
		if !confirmWrite {
			return &RunResult{Status: StatusAwaitingConfirmation, Migration: regenerated,
				Message: fmt.Sprintf("Live schema changed since baseline %s was written. Re-run with --confirm to write it again.", existing.ID)}, nil
		}
		written, err := writeForReview(ctx, cfg, deps, *regenerated)
		if err != nil {
			return nil, err
		}
		return &RunResult{Status: StatusGenerated, Migration: regenerated,
			Message: fmt.Sprintf("Live schema changed since the baseline was written. It has been written again to %s. Review it, then run migrate to record it.", written)}, nil

	case StateOngoing:
		// Reusing Runner.Pending (dependency-ordered, ledger-diffed) rather than
		// a naive "compare snapshot.Version to the last file" check — more
		// robust if history is ever non-linear, and avoids duplicating logic
		// Runner already owns correctly.
		pending, err := deps.Runner.Pending(ctx, disk)
		if err != nil {
			return nil, err
		}
		if len(pending) > 0 {
			return waitingToGenerate(pending), nil
		}
		return generateNext(ctx, cfg, declared, deps, confirmWrite)

	default:
		return nil, errs.NewInternalError(op, fmt.Errorf("unhandled run state %q", state))
	}
}

// waitingToGenerate is RunManagedGenerate's result while the migrations in
// pending, of which there is at least one, are not applied.
func waitingToGenerate(pending []Migration) *RunResult {
	msg := fmt.Sprintf("Migration %s is written and not applied yet.", pending[0].ID)
	if len(pending) > 1 {
		msg = fmt.Sprintf("%d migrations are written and not applied yet: %s.", len(pending), migrationIDs(pending))
	}
	return &RunResult{Status: StatusAwaitingConfirmation, Migration: &pending[0], Waiting: pending,
		Message: msg + " Run migrate before generating the next one."}
}

// generateNext plans the migration that follows the snapshot. Resolution's
// own review (renames, narrowing alters) runs inside it, through the draft
// file.
func generateNext(ctx context.Context, cfg MigrationConfig, declared Declared, deps MigrationDeps, confirmWrite bool) (*RunResult, error) {
	m, consumed, err := buildMigrationPlan(ctx, cfg, declared, deps.GenerateDeps, true)
	if err != nil {
		if errs.IsCode(err, errs.CodeMigrationNothingToGenerate) {
			return &RunResult{Status: StatusNoChanges, Message: "No schema changes detected."}, nil
		}
		return nil, err
	}
	if !confirmWrite {
		return &RunResult{Status: StatusAwaitingConfirmation, Migration: m,
			Message: fmt.Sprintf("Migration %s ready (not yet written). Re-run with --confirm to write it to %s.", m.ID, cfg.FolderPath)}, nil
	}
	written, err := writeForReview(ctx, cfg, deps, *m)
	if err != nil {
		return nil, err
	}
	used, err := consumeAnswers(ctx, deps.GenerateDeps.Presenter, consumed, *m)
	if err != nil {
		return nil, err
	}
	return &RunResult{Status: StatusGenerated, Migration: m,
		Message: fmt.Sprintf("Migration %s written to %s. Review it, then run migrate to apply it.", m.ID, written) + used}, nil
}

// writeForReview writes m and, when the driver renders, its script next to
// it, and returns what it wrote as text for a message.
//
// The script is what a developer reads to review the migration. It is not
// what gets applied: RunManagedApply runs m's operations, and checks first
// that they still render to this script.
//
// It is rendered before anything is written, so a failure leaves no .json
// without its script.
func writeForReview(ctx context.Context, cfg MigrationConfig, deps MigrationDeps, m Migration) (string, error) {
	ddl, err := renderMigrationDDL(ctx, m, deps.GenerateDeps.Renderer)
	if err != nil {
		return "", err
	}
	if err := writeMigrationFile(cfg, m); err != nil {
		return "", err
	}
	if err := ddl.write(cfg, m); err != nil {
		return "", err
	}
	if ddl == nil {
		return migrationFilePath(cfg, m), nil
	}
	return fmt.Sprintf("%s, with its script at %s", migrationFilePath(cfg, m), migrationDDLPath(cfg, m, ddl.ext)), nil
}

// RunManagedApply applies the migrations that are written and not applied
// yet, in order, and records the baseline when it is one of them. Without
// confirmApply it reports which migrations those are. It never writes a
// migration file: one that does not exist yet, or a baseline that no longer
// matches the database, is RunManagedGenerate's to write.
//
// Each migration is applied and recorded on its own. When one fails, those
// before it stay, and the next run starts with the one that failed.
//
// Before it applies a migration, it renders it again and compares the result
// with the script that was reviewed. Some drivers derive statements from the
// live schema, so the same operations can become other statements once the
// database has changed. A script that differs is written again, and the run
// stops before that migration until the script has been reviewed.
//
// Several runs can start at once, such as one for each replica of a service.
// The driver's lock lets one of them apply at a time, and the ledger refuses
// a migration that another run has recorded. The run then goes on with the
// first migration that is still missing.
func RunManagedApply(
	ctx context.Context,
	cfg MigrationConfig,
	declared Declared,
	deps MigrationDeps,
	confirmApply bool,
) (*RunResult, error) {
	const op = "Migration.RunManagedApply"
	if err := checkPath(op, cfg, PathManaged); err != nil {
		return nil, err
	}
	state, disk, err := DetermineRunState(ctx, cfg, deps)
	if err != nil {
		return nil, err
	}

	switch state {
	case StateFirstRunEmpty:
		return &RunResult{Status: StatusNoChanges, Message: "Nothing to apply: no migration has been written yet. Run generate first."}, nil

	case StateFirstRunAwaitingBaselineConfirm:
		if len(disk) > 1 {
			if err := checkBaselineTables(ctx, deps, disk[0]); err != nil {
				return nil, err
			}
			break
		}
		baseline := disk[0]
		regenerated, err := regenerateBaseline(ctx, declared, deps, baseline)
		if err != nil {
			return nil, err
		}
		if !migrationsEqual(baseline, *regenerated) {
			return &RunResult{Status: StatusAwaitingConfirmation, Migration: &baseline, Waiting: disk,
				Message: fmt.Sprintf("Live schema changed since baseline %s was written, so it was not recorded. Run generate with --confirm to write it again, and review it.", baseline.ID)}, nil
		}

	case StateOngoing:

	default:
		return nil, errs.NewInternalError(op, fmt.Errorf("unhandled run state %q", state))
	}

	var applied []Migration
	for {
		// Read again after each migration: another run can have applied some.
		pending, err := deps.Runner.Pending(ctx, disk)
		if err != nil {
			return nil, afterApplying(applied, err)
		}
		if len(pending) == 0 {
			return appliedResult(applied), nil
		}
		next := pending[0]

		written := false // whether the script is on disk
		ddl, renderErr := renderMigrationDDL(ctx, next, deps.GenerateDeps.Renderer)
		if renderErr == nil {
			var differs bool
			if written, differs, err = compareScript(cfg, next, ddl); err != nil {
				return nil, afterApplying(applied, err)
			}
			if differs {
				// The script also differs when another run applied the
				// migration in between. The file has to stay as it is then.
				if recorded, err := isRecorded(ctx, deps.Runner, next); err != nil {
					return nil, afterApplying(applied, err)
				} else if recorded {
					continue
				}
				if err := ddl.write(cfg, next); err != nil {
					return nil, afterApplying(applied, err)
				}
				return staleScript(applied, pending, migrationDDLPath(cfg, next, ddl.ext)), nil
			}
		}
		if !confirmApply {
			return &RunResult{Status: StatusAwaitingConfirmation, Migration: &next, Waiting: pending, Message: readyMessage(pending)}, nil
		}

		if err := deps.Runner.Apply(ctx, []Migration{next}); err != nil {
			if recorded, pendingErr := isRecorded(ctx, deps.Runner, next); pendingErr == nil && recorded {
				continue // another run applied it first
			}
			return nil, afterApplying(applied, fmt.Errorf("migration %s: %w", next.ID, err))
		}
		// The script is there already when generate wrote it, and the folder
		// can be read-only where the migration is deployed. A migration file
		// from before generate wrote scripts, or one whose script was
		// deleted, gets it now. Neither failure is fatal: Apply has
		// committed, and a missing script must not be reported as if the
		// migration had failed.
		if renderErr != nil {
			warn(ctx, deps.Telemetry, "failed to render migration script", telemetry.ErrorFields(renderErr, behemoth.M{"id": next.ID}))
		} else if !written {
			if err := ddl.write(cfg, next); err != nil {
				warn(ctx, deps.Telemetry, "failed to write migration script", telemetry.ErrorFields(err, behemoth.M{"id": next.ID}))
			}
		}
		applied = append(applied, next)
	}
}

// isRecorded reports whether the ledger has the migration m by now, which
// means that another run applied it.
func isRecorded(ctx context.Context, runner MigrationRunner, m Migration) (bool, error) {
	pending, err := runner.Pending(ctx, []Migration{m})
	return len(pending) == 0, err
}

// afterApplying adds to err, which ended a run, the migrations that the run
// had applied by then (applied). The database keeps those.
func afterApplying(applied []Migration, err error) error {
	if len(applied) == 0 {
		return err
	}
	return fmt.Errorf("%w; this run applied %s before that, and the next run goes on from there", err, migrationIDs(applied))
}

// appliedResult is the result of a run that left no migration waiting, after
// it applied those in applied.
func appliedResult(applied []Migration) *RunResult {
	if len(applied) == 0 {
		return &RunResult{Status: StatusNoChanges, Message: "Nothing to apply: every migration on disk is applied."}
	}
	return &RunResult{Status: StatusApplied, Migration: &applied[len(applied)-1], Applied: applied, Message: appliedMessage(applied)}
}

// appliedMessage says what a run did with the migrations in applied, of
// which there is at least one. A baseline is only recorded, because its
// tables already exist.
func appliedMessage(applied []Migration) string {
	baseline := ""
	if applied[0].IsBaseline {
		baseline, applied = applied[0].ID, applied[1:]
	}
	msg := ""
	switch len(applied) {
	case 0:
		return fmt.Sprintf("Baseline migration %s recorded. The database was not changed.", baseline)
	case 1:
		msg = fmt.Sprintf("Migration %s applied.", applied[0].ID)
	default:
		msg = fmt.Sprintf("%d migrations applied: %s.", len(applied), migrationIDs(applied))
	}
	if baseline != "" {
		msg = fmt.Sprintf("Baseline migration %s recorded. ", baseline) + msg
	}
	return msg
}

// readyMessage says what a confirmed run would do with the migrations in
// pending, of which there is at least one.
func readyMessage(pending []Migration) string {
	switch first := pending[0]; {
	case len(pending) == 1 && first.IsBaseline:
		return fmt.Sprintf("Baseline migration %s is ready. Re-run with --confirm to record it.", first.ID)
	case len(pending) == 1:
		return fmt.Sprintf("Migration %s is ready. Re-run with --confirm to apply it.", first.ID)
	case first.IsBaseline:
		return fmt.Sprintf("%d migrations are ready: %s. Re-run with --confirm to record the baseline %s and apply the others, in this order.", len(pending), migrationIDs(pending), first.ID)
	default:
		return fmt.Sprintf("%d migrations are ready: %s. Re-run with --confirm to apply them in this order.", len(pending), migrationIDs(pending))
	}
}

// staleScript is the result of a run that stopped before the first migration
// in pending, because its script no longer matched the database and was
// written again at path. applied are the migrations it had applied by then.
func staleScript(applied, pending []Migration, path string) *RunResult {
	next, before, outcome := pending[0], "", "nothing was applied"
	if len(applied) > 0 {
		before, outcome = appliedMessage(applied)+" ", "it was not applied"
	}
	return &RunResult{Status: StatusAwaitingConfirmation, Migration: &next, Applied: applied, Waiting: pending,
		Message: before + fmt.Sprintf("The database changed since %s was generated, and its operations now run as different statements. The script at %s has been written again and %s. Review it, then run migrate again.",
			next.ID, path, outcome)}
}

// migrationIDs lists the IDs of migrations for a message, such as "0001, 0002".
func migrationIDs(migrations []Migration) string {
	ids := make([]string, len(migrations))
	for i, m := range migrations {
		ids[i] = m.ID
	}
	return strings.Join(ids, ", ")
}

func buildBaselineMigrationOnly(ctx context.Context, candidates []BaselineCandidate, deps MigrationDeps) (*Migration, error) {
	tables, err := baselineTables(ctx, candidates, deps)
	if err != nil {
		return nil, err
	}
	m := BuildBaselineMigration(tables)
	return &m, nil
}

// baselineTables reads the live tables that candidates name, in the shape in
// which a baseline records them.
func baselineTables(ctx context.Context, candidates []BaselineCandidate, deps MigrationDeps) (map[string]schema.Table, error) {
	report, err := RunIntrospection(ctx, registryFromCandidates(candidates), deps.Introspector, true)
	if err != nil {
		return nil, err
	}
	if err := RejectAmbiguousTypes(report); err != nil {
		return nil, err
	}
	tables := map[string]schema.Table{}
	for table, ti := range report.Tables {
		if ti.IncompatibleObject {
			return nil, errs.NewMigrationError("Baseline.Build", errs.CodeMigrationIncompatibleObject,
				fmt.Errorf("table %q exists live as a non-table object; resolve manually before baselining", table))
		}
		tables[table] = introspectedShape(ti)
	}
	return tables, nil
}

// checkBaselineTables checks that the live database holds every table of
// baseline, as the baseline describes it. The migrations after the baseline
// change those tables.
//
// regenerateBaseline reads the live tables against the declaration. That
// doesn't work here, because the declaration already has the changes of the
// later migrations.
func checkBaselineTables(ctx context.Context, deps MigrationDeps, baseline Migration) error {
	const op = "Migration.checkBaselineTables"
	recorded, err := applyOperationsToSnapshot(nil, baseline.Up)
	if err != nil {
		return errs.NewMigrationError(op, errs.CodeMigrationSnapshotProjectionFailed, err)
	}
	present, missing, err := PartitionForBaseline(ctx, &snapshotRegistry{tables: recorded}, deps.Introspector)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return errs.NewMigrationError(op, errs.CodeMigrationBaselineMismatch,
			fmt.Errorf("baseline %s records tables that this database doesn't have: %s. Create them with the tool that made them, then run migrate again", baseline.ID, strings.Join(missing, ", ")))
	}
	live, err := baselineTables(ctx, present, deps)
	if err != nil {
		return err
	}
	var differ []string
	for name, table := range recorded {
		only := func(t schema.Table) Migration { return BuildBaselineMigration(map[string]schema.Table{name: t}) }
		if !migrationsEqual(only(table), only(live[name])) {
			differ = append(differ, name)
		}
	}
	if len(differ) > 0 {
		slices.Sort(differ)
		return errs.NewMigrationError(op, errs.CodeMigrationBaselineMismatch,
			fmt.Errorf("these tables differ from what baseline %s records: %s. The migrations after it were made for the recorded tables, so nothing was applied", baseline.ID, strings.Join(differ, ", ")))
	}
	return nil
}

// regenerateBaseline builds the baseline again from the live database, to
// be compared with the one on disk. A baseline that was reviewed against a
// schema that has since changed must not be recorded.
func regenerateBaseline(ctx context.Context, declared Declared, deps MigrationDeps, existing Migration) (*Migration, error) {
	candidates, _, err := PartitionForBaseline(ctx, declared.Schemas, deps.Introspector)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, errs.NewMigrationError("Migration.regenerateBaseline", errs.CodeMigrationBaselineCandidatesVanished,
			fmt.Errorf("no baseline candidate tables found live, but %s is on disk awaiting confirmation — resolve manually", existing.ID))
	}
	return buildBaselineMigrationOnly(ctx, candidates, deps)
}

// compareScript compares ddl, m rendered against the database as it is now,
// with the script on disk (written: whether there is one). A migration
// without a script on disk, or a driver that does not render, has nothing
// that can differ.
func compareScript(cfg MigrationConfig, m Migration, ddl *renderedDDL) (written, differs bool, err error) {
	if ddl == nil {
		return false, false, nil
	}
	reviewed, err := os.ReadFile(migrationDDLPath(cfg, m, ddl.ext))
	if os.IsNotExist(err) {
		return false, false, nil
	}
	if err != nil {
		return false, false, errs.NewMigrationError("Migration.compareScript", errs.CodeMigrationReadFileFailed, err)
	}
	return true, string(reviewed) != ddl.body, nil
}

func warn(ctx context.Context, tel *telemetry.Telemetry, msg string, fields behemoth.M) {
	if tel != nil && tel.Logger != nil {
		telemetry.Named(tel.Logger, "migration").Warn(ctx, msg, fields)
	}
}

// DetermineRunState returns where the database stands, and the migrations in
// cfg.FolderPath, ordered by number. It returns an error for a folder and a
// database from which no run can continue:
//
//   - Two files have the same number.
//   - The ledger has rows and the folder has no file.
//   - No migration is recorded, and tables that the files create exist
//     already. Creating them would fail, and nothing says which of the files
//     somebody ran by hand.
//
// The last case can also be another run's migration that is only half
// visible. So before it is refused, DetermineRunState waits for that run
// ([MigrationWaiter]) and reads the database again.
func DetermineRunState(ctx context.Context, cfg MigrationConfig, deps MigrationDeps) (RunState, []Migration, error) {
	const op = "Migration.DetermineRunState"
	files, err := readMigrationFiles(cfg)
	if err != nil {
		return "", nil, err
	}
	if err := checkNumbers(op, files); err != nil {
		return "", nil, err
	}
	disk := make([]Migration, len(files))
	for i, f := range files {
		disk[i] = f.migration
	}

	if len(disk) == 0 {
		recorded, err := deps.Introspector.TableExists(ctx, LedgerCanonicalName)
		if err != nil {
			return "", nil, err
		}
		if recorded {
			// The ledger and the snapshot have real history that the folder
			// can't reconstruct. Generating from here risks silently redoing
			// work.
			return "", disk, errs.NewMigrationError(op, errs.CodeMigrationLedgerWithoutFiles,
				fmt.Errorf("a migrations table exists but no migration files were found in %q — cannot reconstruct history; resolve manually", cfg.FolderPath))
		}
		return StateFirstRunEmpty, disk, nil
	}

	for waited := false; ; waited = true {
		// The snapshot's version tells whether a migration is recorded. The
		// ledger's table can exist without a row: MySQL creates it before
		// the first statement of a migration, which can fail.
		snapshot, err := deps.Runner.LoadSnapshot(ctx)
		if err != nil {
			return "", nil, err
		}
		if snapshot.Version != "" {
			return StateOngoing, disk, nil
		}
		existing, err := existingTables(ctx, deps.Introspector, disk)
		if err != nil {
			return "", nil, err
		}
		switch {
		case len(existing) == 0 && disk[0].IsBaseline:
			return StateFirstRunAwaitingBaselineConfirm, disk, nil
		case len(existing) == 0:
			return StateOngoing, disk, nil
		case waited:
			return "", disk, errs.NewMigrationError(op, errs.CodeMigrationUnappliedNoLedger,
				fmt.Errorf("no migration is recorded in this database, but it already has tables that the files in %q create: %s. Another tool created them, somebody ran a script by hand, or an earlier run stopped partway on a database that can't roll back DDL, such as MySQL", cfg.FolderPath, strings.Join(existing, ", ")))
		}
		if waiter, ok := deps.Runner.(interface{ waitForMigration(context.Context) error }); ok {
			if err := waiter.waitForMigration(ctx); err != nil {
				return "", nil, err
			}
		}
	}
}

// existingTables returns the tables that the migrations create and that the
// database has already, sorted. A baseline creates nothing: its tables are
// expected to exist. Neither does a migration that drops a table before it
// creates it.
func existingTables(ctx context.Context, introspector SchemaIntrospector, migrations []Migration) ([]string, error) {
	var existing []string
	seen := map[string]bool{} // tables that an earlier operation created or dropped
	for _, m := range migrations {
		for _, op := range m.Up {
			if op.Kind == OpCreateTable && !m.IsBaseline && !seen[op.Table] {
				exists, err := introspector.TableExists(ctx, op.Table)
				if err != nil {
					return nil, errs.NewMigrationError("Migration.existingTables", errs.CodeMigrationExistenceCheckFailed, err)
				}
				if exists {
					existing = append(existing, op.Table)
				}
			}
			if op.Kind == OpCreateTable || op.Kind == OpDropTable {
				seen[op.Table] = true
			}
		}
	}
	slices.Sort(existing)
	return existing, nil
}

// checkNumbers refuses two files with the same number, which is what two
// branches leave behind when each of them generated a migration. The ledger
// records a migration by its number, so only one of the two would run.
func checkNumbers(op string, files []migrationFile) error {
	for i := 1; i < len(files); i++ {
		if a, b := files[i-1], files[i]; a.migration.ID == b.migration.ID {
			return errs.NewMigrationError(op, errs.CodeMigrationDuplicateNumber,
				fmt.Errorf("%s and %s both hold migration %s. Keep the one that a database may already have, delete the other one and its script, and run migrate. Then run generate, which writes the missing changes as the next migration", a.name, b.name, a.migration.ID))
		}
	}
	return nil
}

func BuildBaselineMigration(tables map[string]schema.Table) Migration {
	names := make([]string, 0, len(tables))
	for name := range tables {
		names = append(names, name)
	}
	sort.Strings(names) // Required for Migration equality check performed later. A mere map-iteration order is non-deterministic

	var up []SchemaOperation

	for _, table := range names {
		ts := tables[table]
		// Neither is inline, as in a planned migration (checkNoInlineIndexes,
		// checkNoInlineForeignKeys). The operations below carry them, and
		// the snapshot is built from the operations: an index left on the
		// table would be recorded twice.
		bare := ts
		bare.Indexes = nil
		bare.ForeignKeys = nil
		up = append(up, SchemaOperation{
			ID:        baselineTableID(table),
			Kind:      OpCreateTable,
			Table:     table,
			NewTable:  &bare,
			Confirmed: true,
		})

		for _, idx := range ts.Indexes {
			up = append(up, SchemaOperation{
				ID:        baselineIndexID(table, idx.Name),
				Kind:      OpAddIndex,
				Table:     table,
				Index:     &idx,
				Confirmed: true,
			})
		}

		for _, fk := range ts.ForeignKeys {
			up = append(up, SchemaOperation{
				ID:         baselineForeignKeyID(table, fk.Name),
				Kind:       OpAddForeignKey,
				Table:      table,
				ForeignKey: &fk,
				Confirmed:  true,
			})
		}
	}

	return Migration{
		// The ID is the number alone, as for every migration: the snapshot's
		// version is this ID, and checkNoUnappliedMigrations compares it
		// with the number a file name starts with (LatestMigrationID). The
		// file is 0000_baseline.json.
		ID:         "0000",
		Name:       "baseline",
		Up:         up,
		Down:       nil,
		IsBaseline: true,
		CreatedAt:  time.Now(),
	}
}

// ReadDiskMigrations returns the migrations in cfg.FolderPath, ordered by
// number. A folder that doesn't exist holds none.
func ReadDiskMigrations(cfg MigrationConfig) ([]Migration, error) {
	files, err := readMigrationFiles(cfg)
	if err != nil {
		return nil, err
	}
	var migrations []Migration
	for _, f := range files {
		migrations = append(migrations, f.migration)
	}
	return migrations, nil
}

// migrationFile is a migration and the name of the file that holds it.
type migrationFile struct {
	name      string
	migration Migration
}

// readMigrationFiles reads the migration files in cfg.FolderPath, ordered by
// number, and by name where two have the same one. A file with another kind of
// name is not a migration and is left out.
func readMigrationFiles(cfg MigrationConfig) ([]migrationFile, error) {
	const op = "Migration.ReadDiskMigrations"
	entries, err := os.ReadDir(cfg.FolderPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, errs.NewMigrationError(op, errs.CodeMigrationReadDirFailed, err)
	}

	var files []migrationFile
	for _, e := range entries {
		if e.IsDir() || !migrationFilePattern.MatchString(e.Name()) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(cfg.FolderPath, e.Name()))
		if err != nil {
			return nil, errs.NewMigrationError(op, errs.CodeMigrationReadFileFailed, err)
		}
		f := migrationFile{name: e.Name()}
		if err := json.Unmarshal(b, &f.migration); err != nil {
			return nil, errs.NewMigrationError(op, errs.CodeMigrationUnmarshalFailed, fmt.Errorf("%s: %w", e.Name(), err))
		}
		files = append(files, f)
	}
	slices.SortStableFunc(files, func(a, b migrationFile) int { return strings.Compare(a.migration.ID, b.migration.ID) })
	return files, nil
}

func migrationFilePath(cfg MigrationConfig, m Migration) string {
	return filepath.Join(cfg.FolderPath, m.ID+"_"+m.Name+".json")
}

func registryFromCandidates(candidates []BaselineCandidate) schema.Registry {
	r := &snapshotRegistry{tables: map[string]schema.Table{}}
	for _, c := range candidates {
		r.tables[c.Table] = c.Current
	}
	return r
}

func introspectedShape(ti TableIntrospection) schema.Table {
	var cols []schema.Column
	var indexes []schema.Index
	var fks []schema.ForeignKey

	// A matching column records its declaration, not the live column: the
	// two only match up to driver normalization (ColumnNormalizer), and every
	// later snapshot diff compares declarations with what is recorded here.
	// Recording the live shape would make a normalized column (e.g. a blob
	// read back as bytes) differ on every run after the baseline.
	for _, f := range ti.Columns {
		switch {
		case f.Kind == ColMatch && f.Declared != nil:
			cols = append(cols, *f.Declared)
		case f.Live != nil:
			cols = append(cols, *f.Live)
		}
	}

	for _, f := range ti.Indexes {
		if f.Live != nil {
			indexes = append(indexes, *f.Live)
		}
	}

	for _, f := range ti.ForeignKeys {
		if f.Live != nil {
			fks = append(fks, *f.Live)
		}
	}

	return schema.Table{
		Name:         ti.Table,
		PhysicalName: ti.Table,
		Columns:      cols,
		Indexes:      indexes,
		ForeignKeys:  fks,
	}
}

func migrationsEqual(a, b Migration) bool {
	ab, errA := json.Marshal(a.Up)
	bb, errB := json.Marshal(b.Up)
	return errA == nil && errB == nil && string(ab) == string(bb) // migration is built deterministically
}
