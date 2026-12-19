package database_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/migration"
	"github.com/go-behemoth/behemoth/secretsource"
	"github.com/go-behemoth/behemoth/storage/database"
	"github.com/go-behemoth/behemoth/telemetry"
)

// fakeDatabase stands in for an adapter. Open never calls it.
type fakeDatabase struct{ behemoth.Database }

// fakeResolver stands in for the resolver Prepare builds.
type fakeResolver struct{ behemoth.SchemaResolver }

// fakeSource is a secret source that returns secrets and current, or err.
type fakeSource struct {
	secrets map[int]string
	current int
	err     error
}

func (s fakeSource) Load(context.Context) (map[int]string, int, error) {
	return s.secrets, s.current, s.err
}

// dsnSource returns a source whose current secret is dsn.
func dsnSource(dsn string) fakeSource {
	return fakeSource{secrets: map[int]string{1: dsn}, current: 1}
}

// recordingOpener returns an opener named name that records its input in
// *got and returns result and err. calls counts its calls.
func recordingOpener(name string, got *database.OpenInput, calls *int, result *database.Opened, err error) database.Opener {
	return database.Opener{
		Name: name,
		Open: func(_ context.Context, in database.OpenInput) (*database.Opened, error) {
			*calls++
			if got != nil {
				*got = in
			}
			return result, err
		},
	}
}

// opened returns a result with a database and a Close that counts its
// calls in *closed.
func opened(closed *int) *database.Opened {
	return &database.Opened{
		Database: fakeDatabase{},
		Close:    func() error { *closed++; return nil },
	}
}

func isConfigurationError(err error) bool {
	return errs.IsCategory(err, errs.CategoryConfiguration)
}

func TestOpenPassesTheInputAndReturnsTheResult(t *testing.T) {
	var got database.OpenInput
	var calls, closed, backendClosed int
	result := opened(&closed)
	result.Migration = migration.Backend{Close: func() error { backendClosed++; return nil }}
	openers := []database.Opener{
		recordingOpener("mysql", nil, new(int), nil, errors.New("not this one")),
		recordingOpener("postgres", &got, &calls, result, nil),
	}
	pool := database.Pool{MaxOpenConns: 20, MaxIdleConns: 5, ConnMaxLifetime: time.Hour, ConnMaxIdleTime: time.Minute}
	cfg := database.Config{Adapter: "postgres", DSN: dsnSource("postgres://u:p@h/db"), Pool: pool}
	resolver := fakeResolver{}
	logger := telemetry.NoOpLogger{}

	db, err := database.Open(t.Context(), openers, cfg, resolver, logger)
	require.NoError(t, err)

	assert.Equal(t, 1, calls)
	assert.Equal(t, database.OpenInput{DSN: "postgres://u:p@h/db", Resolver: resolver, Logger: logger, Pool: pool}, got)
	assert.Same(t, result, db)
	assert.Equal(t, fakeDatabase{}, db.Database)
	assert.Nil(t, db.Migration.Close, "a migration run must not close the pool the instance uses")
	require.NoError(t, db.Close())
	assert.Equal(t, 1, closed)
	assert.Zero(t, backendClosed)
}

func TestOpenRefusesAConfigWithAProblem(t *testing.T) {
	cases := map[string]struct {
		cfg  database.Config
		want string
	}{
		"no adapter":                  {database.Config{DSN: dsnSource("x")}, "Adapter is empty"},
		"no DSN":                      {database.Config{Adapter: "postgres"}, "DSN is nil"},
		"negative max_open_conns":     {database.Config{Adapter: "postgres", DSN: dsnSource("x"), Pool: database.Pool{MaxOpenConns: -1}}, "pool.max_open_conns is negative"},
		"negative max_idle_conns":     {database.Config{Adapter: "postgres", DSN: dsnSource("x"), Pool: database.Pool{MaxIdleConns: -1}}, "pool.max_idle_conns is negative"},
		"negative conn_max_lifetime":  {database.Config{Adapter: "postgres", DSN: dsnSource("x"), Pool: database.Pool{ConnMaxLifetime: -time.Nanosecond}}, "pool.conn_max_lifetime is negative"},
		"negative conn_max_idle_time": {database.Config{Adapter: "postgres", DSN: dsnSource("x"), Pool: database.Pool{ConnMaxIdleTime: -time.Nanosecond}}, "pool.conn_max_idle_time is negative"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var calls int
			openers := []database.Opener{recordingOpener("postgres", nil, &calls, opened(new(int)), nil)}

			_, err := database.Open(t.Context(), openers, tc.cfg, nil, nil)
			require.Error(t, err)
			assert.True(t, isConfigurationError(err), "%v", err)
			assert.ErrorContains(t, err, tc.want)
			assert.Zero(t, calls)
		})
	}
}

func TestOpenRefusesAListWithAProblem(t *testing.T) {
	// Each list has a correct opener for the adapter the config names. A
	// mistake elsewhere in the list fails too, so that it shows up at the
	// first start, whichever adapter the file names.
	good := func(calls *int) database.Opener {
		return recordingOpener("postgres", nil, calls, opened(new(int)), nil)
	}
	cases := map[string]struct {
		extra database.Opener
		want  string
	}{
		"an opener with no name": {database.Opener{Open: good(new(int)).Open}, "opener 1 of the list has no Name or no Open"},
		"an opener with no Open": {database.Opener{Name: "mysql"}, "opener 1 of the list has no Name or no Open"},
		"two openers, one name":  {good(new(int)), `two openers in the list are named "postgres"`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var calls int
			openers := []database.Opener{good(&calls), tc.extra}
			cfg := database.Config{Adapter: "postgres", DSN: dsnSource("x")}

			_, err := database.Open(t.Context(), openers, cfg, nil, nil)
			require.Error(t, err)
			assert.True(t, isConfigurationError(err), "%v", err)
			assert.ErrorContains(t, err, tc.want)
			assert.Zero(t, calls)
		})
	}
}

func TestOpenNamesTheOpenersForAnAdapterItDoesNotKnow(t *testing.T) {
	openers := []database.Opener{
		recordingOpener("postgres", nil, new(int), nil, nil),
		recordingOpener("mysql", nil, new(int), nil, nil),
	}
	cfg := database.Config{Adapter: "sqlite", DSN: dsnSource("x")}

	_, err := database.Open(t.Context(), openers, cfg, nil, nil)
	require.Error(t, err)
	assert.True(t, isConfigurationError(err), "%v", err)
	assert.ErrorContains(t, err, `no opener for the adapter "sqlite"; the openers are: mysql, postgres`)
}

func TestOpenRefusesADSNItCannotRead(t *testing.T) {
	cases := map[string]struct {
		source fakeSource
		want   string
	}{
		"a source that fails":      {fakeSource{err: errors.New("no such file")}, "no such file"},
		"an empty current secret":  {fakeSource{secrets: map[int]string{1: ""}, current: 1}, "no current secret, or an empty one"},
		"no secret at the current": {fakeSource{secrets: map[int]string{1: "x"}, current: 2}, "no current secret, or an empty one"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var calls int
			openers := []database.Opener{recordingOpener("postgres", nil, &calls, opened(new(int)), nil)}
			cfg := database.Config{Adapter: "postgres", DSN: tc.source}

			_, err := database.Open(t.Context(), openers, cfg, nil, nil)
			require.Error(t, err)
			assert.True(t, isConfigurationError(err), "%v", err)
			assert.ErrorContains(t, err, "the postgres DSN")
			assert.ErrorContains(t, err, tc.want)
			assert.Zero(t, calls)
		})
	}
}

func TestOpenRefusesAnIncompleteResult(t *testing.T) {
	cases := map[string]struct {
		result     func(closed *int) *database.Opened
		wantClosed int
	}{
		"no result":   {func(*int) *database.Opened { return nil }, 0},
		"no Database": {func(closed *int) *database.Opened { o := opened(closed); o.Database = nil; return o }, 1},
		"no Close":    {func(closed *int) *database.Opened { o := opened(closed); o.Close = nil; return o }, 0},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var closed int
			openers := []database.Opener{recordingOpener("postgres", nil, new(int), tc.result(&closed), nil)}
			cfg := database.Config{Adapter: "postgres", DSN: dsnSource("x")}

			db, err := database.Open(t.Context(), openers, cfg, nil, nil)
			require.Error(t, err)
			assert.Nil(t, db)
			assert.True(t, isConfigurationError(err), "%v", err)
			assert.ErrorContains(t, err, "the postgres opener returned no Database or no Close")
			assert.Equal(t, tc.wantClosed, closed, "a pool that was opened is closed")
		})
	}
}

func TestOpenWrapsTheOpenersError(t *testing.T) {
	refused := errors.New("connection refused")
	openers := []database.Opener{recordingOpener("postgres", nil, new(int), nil, refused)}
	cfg := database.Config{Adapter: "postgres", DSN: dsnSource("postgres://app:hunter2@db/app")}

	_, err := database.Open(t.Context(), openers, cfg, nil, nil)
	require.ErrorIs(t, err, refused)
	assert.EqualError(t, err, "database.Open: open the postgres database: connection refused")
}

func TestOpenRemovesTheDSNAndThePasswordFromTheOpenersError(t *testing.T) {
	const dsn = "postgres://app:hunter2@db/app"
	cases := map[string]string{
		"the DSN":      `cannot parse "` + dsn + `": invalid port`,
		"the password": `password authentication failed for "hunter2"`,
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			cause := errors.New(text)
			openers := []database.Opener{recordingOpener("postgres", nil, new(int), nil, cause)}
			cfg := database.Config{Adapter: "postgres", DSN: dsnSource(dsn)}

			_, err := database.Open(t.Context(), openers, cfg, nil, nil)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "hunter2")
			assert.Contains(t, err.Error(), "[redacted]")
			assert.Contains(t, err.Error(), "open the postgres database")
			assert.NotErrorIs(t, err, cause, "the original error still holds the secret, so it isn't wrapped")
		})
	}
}

func TestConfigDecodesFromAFileSection(t *testing.T) {
	section := map[string]any{
		"adapter": "postgres",
		"dsn":     map[string]any{"file": "/run/secrets/database-dsn"},
		"pool": map[string]any{
			"max_open_conns":     20,
			"max_idle_conns":     5,
			"conn_max_lifetime":  "1h",
			"conn_max_idle_time": "5m",
		},
	}
	var cfg database.Config
	require.NoError(t, config.Decode(section, &cfg, config.With(secretsource.Decode)))

	assert.Equal(t, database.Config{
		Adapter: "postgres",
		DSN:     secretsource.File{Path: "/run/secrets/database-dsn"},
		Pool:    database.Pool{MaxOpenConns: 20, MaxIdleConns: 5, ConnMaxLifetime: time.Hour, ConnMaxIdleTime: 5 * time.Minute},
	}, cfg)
	assert.NoError(t, cfg.Validate())
}

// A DSN in a directory with versions is the current version's, not the one
// with the highest number.
func TestOpenReadsTheCurrentVersionOfADirectory(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{"1": "postgres://old", "2": "postgres://staged", "current": "1\n"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	var cfg database.Config
	require.NoError(t, config.Decode(map[string]any{
		"adapter": "postgres", "dsn": map[string]any{"dir": dir},
	}, &cfg, config.With(secretsource.Decode)))

	for _, want := range []string{"postgres://old", "postgres://staged"} {
		var got database.OpenInput
		openers := []database.Opener{recordingOpener("postgres", &got, new(int), nil, errors.New("not opened"))}
		_, err := database.Open(t.Context(), openers, cfg, nil, nil)
		require.ErrorContains(t, err, "not opened")
		assert.Equal(t, want, got.DSN)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "current"), []byte("2\n"), 0o600))
	}
}

// TestConfigKeys compares the keys of database.Config in a
// configuration file with the saved list. A file that uses a key fails at
// start once the key is renamed or removed, so a change to this list needs
// a CHANGELOG entry.
func TestConfigKeys(t *testing.T) {
	keys, err := config.Keys(database.Config{})
	require.NoError(t, err)
	assert.Equal(t, []string{
		"adapter",
		"dsn",
		"pool.conn_max_idle_time",
		"pool.conn_max_lifetime",
		"pool.max_idle_conns",
		"pool.max_open_conns",
	}, keys)
}

// countingConnector opens fakeConns, so that a test can see what the pool
// does through sql.DBStats.
type countingConnector struct{}

func (countingConnector) Connect(context.Context) (driver.Conn, error) { return fakeConn{}, nil }
func (countingConnector) Driver() driver.Driver                        { return nil }

// fakeConn is a connection that supports nothing but closing.
type fakeConn struct{}

func (fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (fakeConn) Close() error                        { return nil }
func (fakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("not supported") }

// holdConns takes n connections from db and returns them to the pool.
func holdConns(t *testing.T, db *sql.DB, n int) {
	t.Helper()
	conns := make([]*sql.Conn, n)
	for i := range conns {
		c, err := db.Conn(t.Context())
		require.NoError(t, err)
		conns[i] = c
	}
	for _, c := range conns {
		require.NoError(t, c.Close())
	}
}

func TestPoolApplySetsTheLimits(t *testing.T) {
	db := sql.OpenDB(countingConnector{})
	t.Cleanup(func() { _ = db.Close() })
	database.Pool{MaxOpenConns: 3, MaxIdleConns: 1}.Apply(db)

	assert.Equal(t, 3, db.Stats().MaxOpenConnections)
	holdConns(t, db, 3)
	assert.Equal(t, 1, db.Stats().Idle, "the pool keeps MaxIdleConns idle connections")
	assert.Equal(t, int64(2), db.Stats().MaxIdleClosed)
}

func TestPoolApplySetsTheLifetime(t *testing.T) {
	db := sql.OpenDB(countingConnector{})
	t.Cleanup(func() { _ = db.Close() })
	database.Pool{ConnMaxLifetime: time.Millisecond}.Apply(db)

	holdConns(t, db, 1)
	time.Sleep(5 * time.Millisecond)
	holdConns(t, db, 1)
	assert.Equal(t, int64(1), db.Stats().MaxLifetimeClosed, "the connection past its lifetime is closed when it is next taken")
}

func TestPoolApplySetsTheIdleTime(t *testing.T) {
	db := sql.OpenDB(countingConnector{})
	t.Cleanup(func() { _ = db.Close() })
	database.Pool{ConnMaxIdleTime: time.Millisecond}.Apply(db)

	holdConns(t, db, 1)
	require.Eventually(t, func() bool { return db.Stats().MaxIdleTimeClosed == 1 },
		5*time.Second, 10*time.Millisecond, "the pool's cleaner closes the idle connection")
}

func TestPoolApplyKeepsTheDefaultsForZero(t *testing.T) {
	db := sql.OpenDB(countingConnector{})
	t.Cleanup(func() { _ = db.Close() })
	database.Pool{}.Apply(db)

	assert.Zero(t, db.Stats().MaxOpenConnections, "no limit")
	holdConns(t, db, 3)
	assert.Equal(t, 2, db.Stats().Idle, "database/sql keeps 2 idle connections by default")
}
