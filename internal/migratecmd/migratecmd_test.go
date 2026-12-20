package migratecmd

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/identity"
	"github.com/go-behemoth/behemoth/migration"
	"github.com/go-behemoth/behemoth/schema"
)

// The tests of package cli run the commands from a first migration to an
// answered question. The ones here cover what differs between programs.

// account is an application table.
type account struct{}

func (account) SchemaName() string     { return "notes" }
func (account) PrimaryKeyName() string { return "id" }
func (account) PrimaryKeyField() any   { return nil }
func (account) New() behemoth.Model    { return account{} }

// widerDatabase is a database whose notes.id is longer than the declared one,
// so that generate raises a question. It has every other declared table.
type widerDatabase struct{ app *engine.PreparedApp }

func (widerDatabase) TableExists(context.Context, string) (bool, error) { return true, nil }

func (d widerDatabase) Introspect(_ context.Context, name string) (migration.IntrospectedTable, error) {
	for _, table := range d.app.Schemas.All() {
		if table.Name != name {
			continue
		}
		if name == "notes" {
			table.Columns = []schema.Column{table.Columns[0]}
			table.Columns[0].Length += 10
		}
		return migration.IntrospectedTable{Schema: table, Kind: migration.ObjectTable, Exists: true}, nil
	}
	return migration.IntrospectedTable{}, nil
}

// notesd is a program whose user knows it by another name and other settings
// than those of package cli.
func notesd() Program {
	return Program{
		Name:           "notesd",
		RefuseGenerate: func(migration.MigrationConfig) string { return "migration.path has no folder" },
		RefuseMigrate:  func(cfg migration.MigrationConfig) string { return "migration.path is " + string(cfg.Path) },
	}
}

// runAs runs the command named name for p, against an application with the
// migration settings cfg.
func runAs(p Program, name string, cfg migration.MigrationConfig, args ...string) (code int, stdout, stderr string) {
	prepare := func() (*engine.PreparedApp, error) {
		return engine.Prepare(nil, engine.PrepareConfig{Migration: cfg, Schema: func(reg schema.Registry) error {
			return reg.Declare(account{}, schema.Table{Name: "notes", Columns: []schema.Column{
				{Name: "id", Type: schema.ColTypeString, Length: 36, PrimaryKey: true},
			}})
		}})
	}
	open := func(_ context.Context, app *engine.PreparedApp) (migration.Backend, error) {
		return migration.Backend{Introspector: widerDatabase{app}}, nil
	}
	var out, errOut bytes.Buffer
	for _, cmd := range Commands() {
		if cmd.Name == name {
			code = cmd.Run(context.Background(), p, args, nil, &out, &errOut, prepare, open)
			return code, out.String(), errOut.String()
		}
	}
	return -1, "", "no command " + name
}

// Every line that names the program names the one that runs the command, and
// a command that doesn't apply says so in the program's own words.
func TestCommandsNameTheirProgram(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "migrations")
	managed := migration.MigrationConfig{Path: migration.PathManaged, FolderPath: folder}
	generateOnly := migration.MigrationConfig{Path: migration.PathGenerateOnly, FolderPath: folder}
	noFolder := migration.MigrationConfig{Path: migration.PathManaged, NoFolder: true}

	for name, tc := range map[string]struct {
		command string
		cfg     migration.MigrationConfig
		args    []string
		code    int
		want    string
	}{
		"usage":                     {"migrate", managed, []string{"-h"}, exitOK, "Usage: notesd migrate [-confirm] [-answer ID=LABEL]...\n"},
		"a stray argument":          {"generate", managed, []string{"now"}, exitUsage, "notesd generate: unexpected argument \"now\"\n"},
		"a question":                {"generate", generateOnly, nil, exitFailure, "notesd generate: 1 question has no answer:\n"},
		"an answer to nothing":      {"generate", generateOnly, []string{"-answer", "a=b"}, exitFailure, "notesd generate: "},
		"an answer with a folder":   {"migrate", managed, []string{"-answer", "a=b"}, exitFailure, `so "notesd generate" raises the questions`},
		"generate without a folder": {"generate", noFolder, nil, exitFailure, "notesd generate: migration.path has no folder\n"},
		"migrate on the other path": {"migrate", generateOnly, nil, exitFailure, "notesd migrate: migration.path is generate_only\n"},
	} {
		t.Run(name, func(t *testing.T) {
			code, stdout, stderr := runAs(notesd(), tc.command, tc.cfg, tc.args...)
			if code != tc.code || stdout != "" || !strings.Contains(stderr, tc.want) {
				t.Errorf("exit code = %d, stdout = %q, stderr = %q; want %d and %q", code, stdout, stderr, tc.code, tc.want)
			}
			if strings.Contains(stderr, "behemoth") {
				t.Errorf("stderr = %q; want no other program in it", stderr)
			}
		})
	}
}

// A program's own flag is parsed with the command's, before the application
// is prepared, since it can say what to prepare.
func TestProgramFlags(t *testing.T) {
	var config string
	p := notesd()
	p.Flags = func(fs *flag.FlagSet) { fs.StringVar(&config, "config", "notes.yaml", "the configuration `file`") }
	p.FlagsUsage = "[-config file]"

	var out, errOut bytes.Buffer
	seen := ""
	prepare := func() (*engine.PreparedApp, error) {
		seen = config
		return nil, errors.New("stop here")
	}
	open := func(context.Context, *engine.PreparedApp) (migration.Backend, error) {
		t.Error("the database was opened for an application that failed to prepare")
		return migration.Backend{}, nil
	}
	code := Commands()[1].Run(context.Background(), p, []string{"-confirm", "-config", "other.yaml"}, nil, &out, &errOut, prepare, open)
	if code != exitFailure || seen != "other.yaml" || errOut.String() != "notesd migrate: stop here\n" {
		t.Errorf("exit code = %d, the prepare function saw %q, stderr = %q", code, seen, errOut.String())
	}

	_, _, stderr := runAs(p, "generate", migration.MigrationConfig{}, "-h")
	for _, want := range []string{"Usage: notesd generate [-config file] [-confirm] [-no-input]", "the configuration file (default \"notes.yaml\")"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want %q in it", stderr, want)
		}
	}
}

// The questions that the program leaves reach migrate with the answers of the
// run. The prepare function can be what reads them.
func TestProgramLeave(t *testing.T) {
	var got migration.RunOptions
	migrate := Commands()[1]
	migrate.run = func(_ context.Context, _ migration.MigrationConfig, _ migration.Declared, _ migration.Backend, opts migration.RunOptions) (*migration.RunResult, error) {
		got = opts
		return &migration.RunResult{}, nil
	}
	var leave []string
	prepare := func() (*engine.PreparedApp, error) {
		leave = []string{"alter_column_notes_id"}
		return engine.Prepare(nil, engine.PrepareConfig{Migration: migration.MigrationConfig{Path: migration.PathManaged, NoFolder: true}})
	}
	open := func(context.Context, *engine.PreparedApp) (migration.Backend, error) { return migration.Backend{}, nil }

	for name, tc := range map[string]struct {
		leave func() []string
		want  []string
	}{
		"none": {nil, nil},
		"one":  {func() []string { return leave }, []string{"alter_column_notes_id"}},
	} {
		p := notesd()
		p.Leave = tc.leave
		var out, errOut bytes.Buffer
		code := migrate.Run(context.Background(), p, []string{"-answer", "a=b"}, nil, &out, &errOut, prepare, open)
		if code != exitOK || !slices.Equal(got.Leave, tc.want) || got.Answers["a"] != "b" {
			t.Errorf("%s: exit code = %d, options = %+v, stderr = %q; want to leave %v", name, code, got, errOut.String(), tc.want)
		}
	}
}

// The help of migrate's -answer says whom it is for, in the program's words.
func TestProgramAnswerHelp(t *testing.T) {
	p := notesd()
	const end = "Repeat it for several\n"
	if _, _, stderr := runAs(p, "migrate", migration.MigrationConfig{}, "-h"); !strings.Contains(stderr, end) {
		t.Errorf("stderr = %q, want nothing after %q", stderr, end)
	}
	p.MigrateAnswerHelp = "Only on Mondays"
	if _, _, stderr := runAs(p, "migrate", migration.MigrationConfig{}, "-h"); !strings.Contains(stderr, "Repeat it for several. Only on Mondays\n") {
		t.Errorf("stderr = %q, want the program's sentence", stderr)
	}
	if _, _, stderr := runAs(p, "generate", migration.MigrationConfig{}, "-h"); strings.Contains(stderr, "Mondays") {
		t.Errorf("stderr = %q; want the sentence on migrate alone", stderr)
	}
}

// The program is the caller of what the command runs, so that a log line or
// an audit event names it.
func TestTheProgramIsTheCaller(t *testing.T) {
	var caller identity.Caller
	prepare := func() (*engine.PreparedApp, error) {
		return engine.Prepare(nil, engine.PrepareConfig{Migration: migration.MigrationConfig{FolderPath: t.TempDir()}})
	}
	open := func(ctx context.Context, _ *engine.PreparedApp) (migration.Backend, error) {
		caller = identity.CallerFrom(ctx)
		return migration.Backend{}, errors.New("stop here")
	}
	var out, errOut bytes.Buffer
	Commands()[0].Run(context.Background(), notesd(), nil, nil, &out, &errOut, prepare, open)
	if want := identity.System("notesd").Principal(); caller.Principal() != want {
		t.Errorf("caller = %+v, want %+v", caller.Principal(), want)
	}
}

// Both functions are needed, and a prepare function that returns neither an
// application nor an error is reported.
func TestRunWithoutAnApplication(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := Commands()[0].Run(context.Background(), notesd(), nil, nil, &out, &errOut, nil, nil); code != exitFailure {
		t.Errorf("no functions: exit code = %d, stderr = %q", code, errOut.String())
	}
	nothing := func() (*engine.PreparedApp, error) { return nil, nil }
	open := func(context.Context, *engine.PreparedApp) (migration.Backend, error) {
		return migration.Backend{}, os.ErrInvalid
	}
	errOut.Reset()
	if code := Commands()[0].Run(context.Background(), notesd(), nil, nil, &out, &errOut, nothing, open); code != exitFailure || !strings.Contains(errOut.String(), "returned no application") {
		t.Errorf("no application: exit code = %d, stderr = %q", code, errOut.String())
	}
}
