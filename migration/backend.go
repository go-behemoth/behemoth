package migration

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/telemetry"
)

// Backend is one database's side of a migration run: everything the pipeline
// needs from the database, in one value. A dialect module builds it from a
// connection (postgres.MigrationBackend) and Generate and Migrate take it
// from there, so an
// application does not assemble GenerateDeps and MigrationDeps by hand.
//
// The two paths need different parts of it:
//
//	PathGenerateOnly  Introspector
//	PathManaged       Introspector, Driver and DB
//
// This package imports no database: the fields are its own interfaces, and
// each dialect module fills them.
type Backend struct {
	// Introspector reads the live schema. Required on both paths.
	Introspector SchemaIntrospector

	// Renderer writes a migration as a script next to its .json file.
	// Optional: nil writes the .json alone.
	Renderer MigrationRenderer

	// Driver applies migrations and records them. PathManaged only.
	Driver SchemaDriver

	// DB reads back the ledger and the snapshot Driver writes. PathManaged
	// only. It has to be built with the same SchemaResolver as Driver, or
	// the two disagree on the names of those tables.
	DB behemoth.Database

	// Close releases the connection the backend was built on. Optional.
	// Generate and Migrate do not call it: it is for whoever asked for the backend, such as the
	// cli package, to call when its command ends.
	Close func() error
}

// RunOptions are the choices of one call to Generate or Migrate.
type RunOptions struct {
	// Confirm is the developer's go-ahead for the step the call exists for.
	// For Generate that is writing the migration to FolderPath, and for
	// Migrate it is applying the ones that wait. Without Confirm the call
	// reports what it would do.
	Confirm bool

	// Telemetry is optional. nil = no-op. PathManaged uses it for the audit
	// event of an applied migration and for warnings about a script that
	// could not be written.
	Telemetry *telemetry.Telemetry

	// Presenter shows the questions planning raises and collects their
	// answers. nil keeps them in the draft file at DraftPath, where a run
	// with an open question stops. A PromptPresenter over that file asks
	// them in a terminal. Only Generate raises questions, and Migrate with
	// MigrationConfig.NoFolder, which takes Answers and Leave and refuses a
	// Presenter.
	Presenter ResolutionPresenter

	// Answers are the answers to this run's questions: for each question's
	// ID, the label of one of its options, compared without regard to case.
	// Only Migrate with MigrationConfig.NoFolder reads them.
	//
	// An answer for a question the run doesn't raise, or with a label that
	// isn't one of the question's options, is an error of code
	// errs.CodeMigrationInvalidAnswer, and nothing is applied. An answer can
	// also drop a column that nothing declares anymore (RunResult.Undeclared),
	// which raises no question of its own.
	//
	// Don't keep an answer for later runs: its question can come back with
	// the same ID for another change to the same column. Leave is for that.
	Answers map[string]string

	// Leave lists questions, by ID, that every run answers with the option
	// that loses nothing: a column that would become narrower stays as it
	// is, and of a column that may have been renamed, the old one stays and
	// the new one is added. It suits a configuration file. Only Migrate with
	// MigrationConfig.NoFolder reads it.
	//
	// The result lists the columns that stay different from their declaration
	// (RunResult.Left).
	//
	// An ID that a run doesn't raise is ignored. Answers comes first when
	// both name a question. Two kinds of question need an answer in Answers:
	//
	//   - a column that nothing declares and that makes every insert into
	//     its table fail: NOT NULL, without a default, and not numbered by
	//     the database
	//   - a group of columns that may have been renamed, whose ID
	//     ("rename_group_...") doesn't name the columns
	Leave []string
}

// draftFileName is the resolution draft's name inside FolderPath.
// ReadDiskMigrations and LatestMigrationID skip it, since it does not start
// with a migration number.
const draftFileName = "draft.json"

// DraftPath is where Generate keeps the resolution draft: the file a developer
// edits to answer the questions planning raised (see FilePresenter).
func DraftPath(cfg MigrationConfig) string {
	return filepath.Join(cfg.FolderPath, draftFileName)
}

// Generate produces the next migration for declared and never changes the
// database. It is the entry point for an application or a CLI on either
// path: it checks that backend has what the path needs, and builds the rest
// itself. That is the draft file (DraftPath), the default generator and, on
// PathManaged, the runner.
//
//	PathGenerateOnly  RunGenerateCLI: compares with the live database
//	PathManaged       RunManagedGenerate: compares with the snapshot
//
// Without opts.Confirm it reports the migration. With it, it writes the
// migration to cfg.FolderPath.
//
// Zero fields of cfg take the defaults of NewMigrationConfig. A
// PreparedApp's Migration already has them. With cfg.NoFolder set, Generate
// returns a configuration error.
func Generate(ctx context.Context, cfg MigrationConfig, declared Declared, backend Backend, opts RunOptions) (*RunResult, error) {
	const op = "Migration.Generate"
	cfg = NewMigrationConfig(cfg)
	if err := ValidateMigrationConfig(cfg, declared.Custom); err != nil {
		return nil, err
	}
	if cfg.NoFolder {
		return nil, errs.NewConfigurationError(op, "MigrationConfig.NoFolder is set, so there is no folder to write a migration to: Migrate plans and applies in one run", nil)
	}
	generate, err := generateDeps(op, cfg, declared, backend, opts.Presenter)
	if err != nil {
		return nil, err
	}

	switch cfg.Path {
	case PathGenerateOnly:
		return RunGenerateCLI(ctx, cfg, declared, generate, opts.Confirm)
	case PathManaged:
		deps, err := managedDeps(op, cfg, backend, generate, opts)
		if err != nil {
			return nil, err
		}
		return RunManagedGenerate(ctx, cfg, declared, deps, opts.Confirm)
	default:
		return nil, errs.NewConfigurationError(op, fmt.Sprintf("unknown MigrationPath %q", cfg.Path), nil)
	}
}

// Migrate applies the migrations that Generate wrote and that the database
// doesn't have yet, in order (RunManagedApply). Without opts.Confirm it
// reports which ones those are. A confirmed run can still end with
// StatusAwaitingConfirmation: a script no longer matched the database and has
// to be reviewed again. RunResult.Applied then lists what it applied before.
//
// With cfg.NoFolder set, nothing is written beforehand. Migrate plans the
// migration itself, from the snapshot in the database to declared, and
// applies it in the same run. Without opts.Confirm the result holds that
// migration and its script. The next confirmed run plans again, so it applies
// something else when the database or declared has changed by then.
//
// A run with a question that neither opts.Answers nor opts.Leave settles
// applies nothing. It returns an error of code
// errs.CodeMigrationUnresolvedIssues, together with a result that lists the
// questions (RunResult.Questions). This is the only error with a result.
//
// It serves PathManaged alone. On PathGenerateOnly the application applies
// the files with its own tool, and Migrate returns a configuration error
// without reading the database.
func Migrate(ctx context.Context, cfg MigrationConfig, declared Declared, backend Backend, opts RunOptions) (*RunResult, error) {
	const op = "Migration.Migrate"
	cfg = NewMigrationConfig(cfg)
	if err := ValidateMigrationConfig(cfg, declared.Custom); err != nil {
		return nil, err
	}
	if cfg.NoFolder {
		return migrateWithoutFolder(ctx, op, cfg, declared, backend, opts)
	}
	if err := checkPath(op, cfg, PathManaged); err != nil {
		return nil, err
	}
	generate, err := generateDeps(op, cfg, declared, backend, opts.Presenter)
	if err != nil {
		return nil, err
	}
	deps, err := managedDeps(op, cfg, backend, generate, opts)
	if err != nil {
		return nil, err
	}
	return RunManagedApply(ctx, cfg, declared, deps, opts.Confirm)
}

// generateDeps checks what both paths need and builds the dependencies they
// share. A nil presenter is the FilePresenter at DraftPath.
func generateDeps(op string, cfg MigrationConfig, declared Declared, backend Backend, presenter ResolutionPresenter) (GenerateDeps, error) {
	if err := checkInputs(op, declared, backend); err != nil {
		return GenerateDeps{}, err
	}
	if presenter == nil {
		presenter = NewFilePresenter(DraftPath(cfg))
	}
	return GenerateDeps{
		Introspector: backend.Introspector,
		Presenter:    presenter,
		Generator:    &DefaultMigrationGenerator{},
		Renderer:     backend.Renderer,
	}, nil
}

// checkInputs refuses a call without the declared tables, or without the
// means to read the database's own.
func checkInputs(op string, declared Declared, backend Backend) error {
	if declared.Schemas == nil {
		return errs.NewConfigurationError(op, "Declared.Schemas is nil: pass PreparedApp.Declared()", nil)
	}
	if backend.Introspector == nil {
		return errs.NewConfigurationError(op, "Backend.Introspector is required", nil)
	}
	return nil
}

// managedDeps adds what PathManaged needs to generate: the runner, built on
// the backend's driver and adapter. One presenter serves the baseline and
// the generation after it.
func managedDeps(op string, cfg MigrationConfig, backend Backend, generate GenerateDeps, opts RunOptions) (MigrationDeps, error) {
	if err := checkManagedBackend(op, backend); err != nil {
		return MigrationDeps{}, err
	}
	runner := NewMigrationRunner(backend.DB, backend.Driver, cfg, opts.Telemetry)
	generate.Runner = runner
	return MigrationDeps{
		Introspector: backend.Introspector,
		Runner:       runner,
		GenerateDeps: generate,
		Presenter:    generate.Presenter,
		Telemetry:    opts.Telemetry,
	}, nil
}

// checkManagedBackend refuses a backend without the two fields that only
// PathManaged uses.
func checkManagedBackend(op string, backend Backend) error {
	if backend.Driver == nil || backend.DB == nil {
		return errs.NewConfigurationError(op,
			fmt.Sprintf("the %s path keeps a ledger, so it needs Backend.Driver and Backend.DB", PathManaged), nil)
	}
	return nil
}

// checkPath refuses an entry point called with another path's configuration,
// or with NoFolder, which only Generate and Migrate know.
// Each entry point reads only its own path's dependencies, so without the
// check a mismatch ends in a nil dereference, or in a migration applied by
// an application that asked for files only.
func checkPath(op string, cfg MigrationConfig, want MigrationPath) error {
	if cfg.NoFolder {
		return errs.NewConfigurationError(op, "MigrationConfig.NoFolder is set and this entry point needs a migration folder: use Migrate", nil)
	}
	if cfg.Path == want {
		return nil
	}
	return errs.NewConfigurationError(op,
		fmt.Sprintf("MigrationConfig.Path is %q and this entry point serves %q: use Generate or Migrate, which pick the entry point by path", cfg.Path, want), nil)
}
