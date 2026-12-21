package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/clause"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/messaging"
	"github.com/go-behemoth/behemoth/migration"
	"github.com/go-behemoth/behemoth/schema"
	"github.com/go-behemoth/behemoth/storage/database"
	"github.com/go-behemoth/behemoth/telemetry"
)

const (
	masterSecret  = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	webhookSecret = "whsec_MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="
)

// testDatabase is a database without a server, for the steps of start. It has
// every table the application declares, except what the fields say. Its
// Database has one working method, the read of engine.Instance.Ready, so the
// files of these tests turn off the parts of engine.Boot that use another: the
// secret_versions table and the purges.
type testDatabase struct {
	openErr, readErr, closeErr error
	empty                      bool   // the database has no tables
	lacksTable                 string // the table that the database doesn't have
	lacksColumn                string // the column that its table users doesn't have

	resolver behemoth.SchemaResolver // what the opener was given
	dsn      string
	logger   telemetry.Logger
	adapter  *testAdapter
	events   *events
}

// testAdapter is the Database of a testDatabase.
type testAdapter struct {
	behemoth.Database // nil: its other methods panic

	mu      sync.Mutex
	findErr error // the error of FindOne; nil finds nothing
}

// FindOne finds nothing, which is the answer engine.Instance.Ready expects,
// or fails with the error that failFind set.
func (a *testAdapter) FindOne(context.Context, behemoth.Model, clause.Expression) (behemoth.Model, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.findErr != nil {
		return nil, a.findErr
	}
	return nil, errs.NewNotFound("FindOne", "users", nil)
}

// failFind makes FindOne fail with err, or find nothing again when err is
// nil.
func (a *testAdapter) failFind(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.findErr = err
}

func (db *testDatabase) opener() database.Opener {
	return database.Opener{Name: "test", Open: func(_ context.Context, in database.OpenInput) (*database.Opened, error) {
		if db.openErr != nil {
			return nil, db.openErr
		}
		db.resolver, db.dsn, db.logger = in.Resolver, in.DSN, in.Logger
		db.adapter = &testAdapter{}
		return &database.Opened{
			Database:  db.adapter,
			Migration: migration.Backend{Introspector: db},
			Close:     func() error { db.events.add("database closed"); return db.closeErr },
		}, nil
	}}
}

func (db *testDatabase) TableExists(_ context.Context, name string) (bool, error) {
	return !db.empty && name != db.lacksTable, db.readErr
}

func (db *testDatabase) Introspect(_ context.Context, name string) (migration.IntrospectedTable, error) {
	if db.readErr != nil {
		return migration.IntrospectedTable{}, db.readErr
	}
	table := schema.Table{Name: name}
	for _, column := range db.resolver.Columns(name) {
		if name != "users" || column != db.lacksColumn {
			table.Columns = append(table.Columns, schema.Column{Name: column})
		}
	}
	return migration.IntrospectedTable{Schema: table, Kind: migration.ObjectTable, Exists: !db.empty && name != db.lacksTable}, nil
}

// events is what happened during a test, in order.
type events struct {
	mu   sync.Mutex
	list []string
}

func (e *events) add(event string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.list = append(e.list, event)
}

func (e *events) all() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string{}, e.list...)
}

// routes is an HTTP driver that keeps the routes it is given.
type routes struct{ paths []string }

func (r *routes) Mount(list ...httpapi.Route) error {
	for _, route := range list {
		r.paths = append(r.paths, route.Path)
	}
	return nil
}

// secretFiles writes the secrets that startFile names, and returns their
// directory.
func secretFiles(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "master"), 0o700))
	for name, content := range map[string]string{
		"master/1": masterSecret, "master/current": "1",
		"dsn": "the-dsn", "mail": webhookSecret, "sms": webhookSecret,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content+"\n"), 0o600))
	}
	return dir
}

// startFile returns the configuration file of a service that sends mail and
// text messages to receiver, with its secrets in dir. Its plugin needs the
// mail sender. An entry of changes replaces a section.
func startFile(dir, receiver string, changes map[string]string) string {
	sections := map[string]string{
		"secrets":              "{dir: " + dir + "/master}",
		"skip_secret_versions": "true",
		"purge":                "{interval: 0s}",
		"database":             "{adapter: test, dsn: {file: " + dir + "/dsn}}",
		"mail":                 "{url: " + receiver + "/mail, secret: {file: " + dir + "/mail}}",
		"sms":                  "{url: " + receiver + "/sms, secret: {file: " + dir + "/sms}}",
	}
	for key, section := range changes {
		sections[key] = section
	}
	return fileWith(sections)
}

// startWith prepares the configuration file and starts the service on db.
func startWith(t *testing.T, file string, db *testDatabase, driver httpapi.FrameworkDriver) (*running, error) {
	t.Helper()
	openers := []database.Opener{db.opener()}
	cfg, app, err := prepare(writeFile(t, file), nil, Factories(), openers)
	require.NoError(t, err)
	return start(t.Context(), cfg, app, openers, driver, quiet())
}

func quiet() *telemetry.Telemetry {
	return telemetry.New(telemetry.NewTextLogger(io.Discard, 0), nil, nil)
}

// The whole life of a service: it serves the routes, it sends through the two
// URLs of the file, and it closes the database after the messages that were
// still queued.
func TestStartAndClose(t *testing.T) {
	happened := &events{}
	closing := make(chan struct{})
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-closing // both messages are still being sent when close is called
		happened.add("received " + r.URL.Path)
	}))
	defer receiver.Close()

	db := &testDatabase{events: happened}
	driver := &routes{}
	svc, err := startWith(t, startFile(secretFiles(t), receiver.URL, nil), db, driver)
	require.NoError(t, err)
	assert.Equal(t, "the-dsn", db.dsn)
	assert.NotNil(t, db.logger)
	assert.Same(t, db.logger, svc.instance.Auth.Telemetry.Logger)
	assert.Same(t, db.adapter, svc.instance.Auth.DB)
	assert.Contains(t, driver.paths, "/api/auth/sign-in/email")

	require.NoError(t, svc.instance.Auth.Mailer.SendAsync(t.Context(), core.MailMessage{Kind: core.MailPasswordChanged, To: "ada@example.com"}))
	require.NoError(t, svc.instance.Auth.SMS.SendAsync(t.Context(), core.SMSMessage{Kind: "test", To: "+14155550123"}))
	assert.Empty(t, happened.all())
	close(closing)
	require.NoError(t, svc.close(t.Context()))

	all := happened.all()
	require.Len(t, all, 3)
	assert.ElementsMatch(t, []string{"received /mail", "received /sms"}, all[:2])
	assert.Equal(t, "database closed", all[2])
}

// A file without a mail or an SMS section gives the service no sender, which
// is fine when no plugin needs one.
func TestStartWithoutSenders(t *testing.T) {
	file := startFile(secretFiles(t), "", map[string]string{"mail": "", "sms": "", "plugins": ""})
	svc, err := startWith(t, file, &testDatabase{events: &events{}}, nil)
	require.NoError(t, err)
	assert.False(t, svc.instance.Auth.Mailer.Configured())
	assert.False(t, svc.instance.Auth.SMS.Configured())
	require.NoError(t, svc.close(t.Context()))
}

// When the time to close runs out, the database is closed all the same, and
// both problems are reported.
func TestCloseAfterItsDeadline(t *testing.T) {
	release := make(chan struct{})
	receiver := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer receiver.Close()
	defer close(release)

	db := &testDatabase{events: &events{}, closeErr: errors.New("the pool is stuck")}
	svc, err := startWith(t, startFile(secretFiles(t), receiver.URL, nil), db, nil)
	require.NoError(t, err)
	require.NoError(t, svc.instance.Auth.Mailer.SendAsync(t.Context(), core.MailMessage{Kind: core.MailPasswordChanged, To: "ada@example.com"}))

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	err = svc.close(ctx)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.ErrorContains(t, err, "mail queue")
	assert.ErrorContains(t, err, "close the database: the pool is stuck")
	assert.Equal(t, []string{"database closed"}, db.events.all())
}

// Each step of start can fail. The error says what to correct, and the
// database doesn't stay open.
func TestStartClosesTheDatabaseWhenAStepFails(t *testing.T) {
	dir := secretFiles(t)
	for name, tc := range map[string]struct {
		db      testDatabase
		changes map[string]string
		want    string
	}{
		"a table is missing": {testDatabase{lacksTable: "sessions"}, nil,
			`the database needs a migration. It lacks: table sessions. Run "behemothd migrate" to see`},
		"a column is missing": {testDatabase{lacksColumn: "email"}, nil,
			`It lacks: column users.email. Run "behemothd migrate"`},
		"the tables can't be read": {testDatabase{readErr: errors.New("permission denied")}, nil, "permission denied"},
		"no master secret": {testDatabase{}, map[string]string{"secrets": "{dir: " + dir + "/nowhere}"},
			"nowhere"},
		"no mail secret": {testDatabase{}, map[string]string{"mail": "{url: https://m.example.com, secret: {file: " + dir + "/nowhere}}"},
			"mail.secret: "},
		"an SMS secret of another kind": {testDatabase{}, map[string]string{"sms": "{url: https://m.example.com, secret: {file: " + dir + "/master/1}}"},
			"sms.secret: "},
		"a plugin without its sender": {testDatabase{}, map[string]string{"mail": ""}, `plugin "emailpassword" Init failed`},
	} {
		t.Run(name, func(t *testing.T) {
			db := tc.db
			db.events, db.closeErr = &events{}, errors.New("the pool is stuck")
			svc, err := startWith(t, startFile(dir, "https://m.example.com", tc.changes), &db, nil)
			assert.Nil(t, svc)
			assert.ErrorContains(t, err, tc.want)
			assert.ErrorContains(t, err, "close the database: the pool is stuck")
			assert.NotContains(t, err.Error(), masterSecret)
			assert.Equal(t, []string{"database closed"}, db.events.all())
		})
	}
}

// prepare refuses these settings already. start reports them too, with the
// section, instead of relying on it.
func TestStartChecksItsSections(t *testing.T) {
	for name, breakIt := range map[string]func(*Config){
		"secrets: ": func(c *Config) { c.Secrets.Dir = "" },
		"mail: ":    func(c *Config) { c.Mail = &messaging.PostOptions{} },
		"sms: ":     func(c *Config) { c.SMS = &messaging.PostOptions{} },
	} {
		t.Run(name, func(t *testing.T) {
			db := &testDatabase{events: &events{}}
			openers := []database.Opener{db.opener()}
			cfg, app, err := prepare(writeFile(t, startFile(secretFiles(t), "https://m.example.com", nil)), nil, Factories(), openers)
			require.NoError(t, err)
			breakIt(cfg)
			_, err = start(t.Context(), cfg, app, openers, nil, quiet())
			require.Error(t, err)
			assert.True(t, strings.HasPrefix(err.Error(), name), err)
			assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), err)
			assert.Equal(t, []string{"database closed"}, db.events.all())
		})
	}
}

func TestStartWithoutADatabase(t *testing.T) {
	db := &testDatabase{events: &events{}, openErr: errors.New("connection refused to the-dsn")}
	svc, err := startWith(t, startFile(secretFiles(t), "https://m.example.com", nil), db, nil)
	assert.Nil(t, svc)
	assert.ErrorContains(t, err, "open the test database: connection refused")
	assert.NotContains(t, err.Error(), "the-dsn")
	assert.Empty(t, db.events.all())
}

// The fix depends on who applies the migrations.
func TestMissingTablesError(t *testing.T) {
	missing := []migration.MissingTable{{Name: "sessions"}, {Name: "users", Columns: []string{"email", "username"}}}
	assert.EqualError(t, missingTablesError(missing, Migration{}.migrationConfig()),
		"the database needs a migration. It lacks: table sessions; columns users.email, users.username. "+
			`Run "behemothd migrate" to see the migration it needs, and "behemothd migrate -confirm" to apply it`)
	assert.EqualError(t, missingTablesError(missing[:1], Migration{Path: migration.PathGenerateOnly, Folder: "/migrations"}.migrationConfig()),
		"the database needs a migration. It lacks: table sessions. "+
			`Run "behemothd generate -confirm", which writes the migration to /migrations, and apply it with your own tool`)
}

// Every setting of the file reaches engine.Boot. fullFile sets every key, so
// a field of BootConfig that is zero here is one that nobody copied.
func TestBootConfigHasEverySetting(t *testing.T) {
	cfg, _, err := load(writeFile(t, fullFile), nil)
	require.NoError(t, err)
	boot := cfg.bootConfig()

	elsewhere := map[string]string{
		"KV":                         "the service has none yet",
		"Telemetry":                  "start adds it",
		"HTTP":                       "start adds it",
		"Mail":                       "start adds it",
		"SMS":                        "start adds it",
		"CheckOnly":                  "start sets it when nothing is to be served",
		"Hooks":                      "code, which a plugin of a custom build registers",
		"AllowUnenforcedForeignKeys": "for SQLite, which the service has no opener for",
	}
	v := reflect.ValueOf(boot)
	for i := range v.NumField() {
		name := v.Type().Field(i).Name
		if elsewhere[name] == "" {
			assert.False(t, v.Field(i).IsZero(), "bootConfig leaves out BootConfig.%s", name)
		}
	}
	assert.Same(t, cfg.Password, boot.Crypto.Password)
	assert.Equal(t, cfg.PasswordLimit, boot.Crypto.PasswordLimit)
	assert.Equal(t, engine.PurgeConfig{Interval: 2 * time.Hour, KeepSessions: 24 * time.Hour, KeepTokens: 48 * time.Hour, KeepAuditEvents: 8760 * time.Hour}, boot.Purge)
}
