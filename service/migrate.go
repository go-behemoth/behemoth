package service

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/internal/migratecmd"
	"github.com/go-behemoth/behemoth/migration"
	"github.com/go-behemoth/behemoth/storage/database"
)

// runMigration runs the migration command cmd, "generate" or "migrate", with
// the arguments after its name (args). Its other parameters are those of run.
//
// Of the secrets that the configuration file names, it reads only the
// database's connection string. The job that migrates a database doesn't need
// the master secret.
func runMigration(ctx context.Context, cmd migratecmd.Command, args, environ []string, stdin io.Reader, stdout, stderr io.Writer, factories []core.PluginFactory, openers []database.Opener) int {
	var path string // set by the -config flag, which is parsed before prepareApp runs
	var cfg *Config // set by prepareApp, which runs before openBackend and Leave

	prepareApp := func() (*engine.PreparedApp, error) {
		var app *engine.PreparedApp
		var err error
		if cfg, app, err = prepare(path, environ, factories, openers); err != nil {
			// On lines of their own, so that each problem starts with the
			// place to correct.
			return nil, fmt.Errorf("the configuration can't be used:\n%w", err)
		}
		return app, nil
	}
	openBackend := func(ctx context.Context, app *engine.PreparedApp) (migration.Backend, error) {
		opened, err := database.Open(ctx, openers, cfg.Database, app.Resolver, nil)
		if err != nil {
			return migration.Backend{}, err
		}
		backend := opened.Migration
		backend.Close = opened.Close // database.Open leaves it nil, for a caller that keeps using the pool
		return backend, nil
	}
	return cmd.Run(ctx, migratecmd.Program{
		Name:       program,
		Flags:      func(flags *flag.FlagSet) { configFlag(flags, &path) },
		FlagsUsage: "[-config file]",
		RefuseGenerate: func(migration.MigrationConfig) string {
			return fmt.Sprintf("migration.path is %q, which writes no files. \"%s migrate\" shows the next migration, and applies it with -confirm. To apply the migrations with a tool of your own, set migration.path to %q",
				migration.PathManaged, program, migration.PathGenerateOnly)
		},
		RefuseMigrate: func(migration.MigrationConfig) string {
			return fmt.Sprintf("migration.path is %q, so a tool of your own applies the migrations, from the scripts that \"%s generate\" writes. To have %s apply them, set migration.path to %q",
				migration.PathGenerateOnly, program, program, migration.PathManaged)
		},
		Leave: func() []string { return cfg.Migration.Leave },
	}, args, stdin, stdout, stderr, prepareApp, openBackend)
}
