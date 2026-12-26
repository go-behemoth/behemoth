package testutils

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/migration"
	"github.com/go-behemoth/behemoth/schema"
	bunAdapter "github.com/go-behemoth/behemoth/storage/adapters/bun"
	gormAdapter "github.com/go-behemoth/behemoth/storage/adapters/gorm"
	mongoAdapter "github.com/go-behemoth/behemoth/storage/adapters/mongo"
	mysqlAdapter "github.com/go-behemoth/behemoth/storage/adapters/mysql"
	pgAdapter "github.com/go-behemoth/behemoth/storage/adapters/postgres"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	sqlserverAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlserver"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/mssqldialect"
	"github.com/uptrace/bun/dialect/mysqldialect"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/dialect/sqlitedialect"
	bunschema "github.com/uptrace/bun/schema"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/x/mongo/driver/connstring"
	gormmysql "gorm.io/driver/mysql"
	gormpostgres "gorm.io/driver/postgres"
	gormsqlite "gorm.io/driver/sqlite"
	gormsqlserver "gorm.io/driver/sqlserver"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Database is a storage adapter together with a database it runs on, such as
// Bun on SQL Server. Databases lists them.
//
// Most tests call Setup. Start and Open are its two halves: a test can start
// a database, and give the connection string to another process that opens it.
type Database struct {
	// Name is the adapter and the database, such as "bun/sqlserver". The
	// adapter that uses database/sql without an ORM is "sql", as in
	// "sql/postgres". MongoDB has one adapter, and its name is "mongo".
	Name string

	start func(t testing.TB) (dsn string)
	open  func(dsn string, resolver behemoth.SchemaResolver, faults *SQLFaults) (*OpenedDatabase, error)
	move  moveServer
}

// moveServer replaces the server's address in dsn with what to returns for it.
// It is nil for a database without a server.
type moveServer func(dsn string, to func(address string) string) (string, error)

// OpenedDatabase is a Database that Open opened.
type OpenedDatabase struct {
	// Adapter is the adapter over the database. Pass it to engine.Boot.
	Adapter behemoth.Database

	// Migration migrates the database. It is empty for MongoDB, which has no
	// migration driver.
	Migration migration.Backend

	createTables func(ctx context.Context, tables []schema.Table) error
	close        func() error
	limit        func(n int) // nil for MongoDB
}

// Databases returns every combination of adapter and database that Behemoth
// supports, sorted by the database.
func Databases() []Database {
	var all []Database
	for _, server := range []sqlDatabase{
		{
			name: "sqlite", driver: "sqlite3", start: startSQLite,
			schemaDriver: func(db *sql.DB, r behemoth.SchemaResolver) migration.SchemaDriver {
				return sqliteAdapter.NewSQLiteDriver(db, r)
			},
			adapter: func(db *sql.DB, r behemoth.SchemaResolver) behemoth.Database {
				return sqliteAdapter.NewSQLiteAdapter(db, r)
			},
			gorm: func(db *sql.DB) gorm.Dialector { return gormsqlite.New(gormsqlite.Config{Conn: db}) },
			bun:  func() bunschema.Dialect { return sqlitedialect.New() },
		},
		{
			name: "postgres", driver: "postgres", start: inContainer("PostgreSQL", StartPostgres), move: moveInURL,
			schemaDriver: func(db *sql.DB, r behemoth.SchemaResolver) migration.SchemaDriver {
				return pgAdapter.NewPostgreSQLDriver(db, r)
			},
			adapter: func(db *sql.DB, r behemoth.SchemaResolver) behemoth.Database {
				return pgAdapter.NewPostgresAdapter(db, r)
			},
			gorm: func(db *sql.DB) gorm.Dialector { return gormpostgres.New(gormpostgres.Config{Conn: db}) },
			bun:  func() bunschema.Dialect { return pgdialect.New() },
		},
		{
			name: "mysql", driver: "mysql", start: inContainer("MySQL", StartMySQL), move: moveInMySQLDSN,
			schemaDriver: func(db *sql.DB, r behemoth.SchemaResolver) migration.SchemaDriver {
				return mysqlAdapter.NewMySQLDriver(db, r)
			},
			adapter: func(db *sql.DB, r behemoth.SchemaResolver) behemoth.Database {
				return mysqlAdapter.NewMySQLAdapter(db, r)
			},
			gorm: func(db *sql.DB) gorm.Dialector { return gormmysql.New(gormmysql.Config{Conn: db}) },
			bun:  func() bunschema.Dialect { return mysqldialect.New() },
		},
		{
			name: "sqlserver", driver: "sqlserver", start: inContainer("SQL Server", StartMSSQL), move: moveInURL,
			schemaDriver: func(db *sql.DB, r behemoth.SchemaResolver) migration.SchemaDriver {
				return sqlserverAdapter.NewSQLServerDriver(db, r)
			},
			adapter: func(db *sql.DB, r behemoth.SchemaResolver) behemoth.Database {
				return sqlserverAdapter.NewSQLServerAdapter(db, r)
			},
			gorm: func(db *sql.DB) gorm.Dialector { return gormsqlserver.New(gormsqlserver.Config{Conn: db}) },
			bun:  func() bunschema.Dialect { return mssqldialect.New() },
		},
	} {
		all = append(all, server.with("sql", func(db *sql.DB, r behemoth.SchemaResolver) (behemoth.Database, error) {
			return server.adapter(db, r), nil
		}))
		all = append(all, server.with("gorm", func(db *sql.DB, r behemoth.SchemaResolver) (behemoth.Database, error) {
			// A new Config for every database. gorm.Open stores the dialect's
			// clause builders and callbacks on the Config it is given, so one
			// shared between databases carries SQLite's rules to MySQL: SQLite
			// drops FOR clauses, and the MySQL re-count then runs without its
			// FOR SHARE.
			gdb, err := gorm.Open(server.gorm(db), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			if err != nil {
				return nil, err
			}
			return gormAdapter.NewGormAdapter(gdb, r), nil
		}))
		all = append(all, server.with("bun", func(db *sql.DB, r behemoth.SchemaResolver) (behemoth.Database, error) {
			return bunAdapter.NewBunAdapter(bun.NewDB(db, server.bun()), r), nil
		}))
	}
	return append(all, Database{Name: "mongo", start: inContainer("MongoDB", StartMongo), open: openMongo, move: moveInMongoURI})
}

// Start starts an empty database and returns its connection string. The
// test's end stops it. A database that runs in a container skips the test
// under go test -short.
func (d Database) Start(t testing.TB) (dsn string) {
	t.Helper()
	return d.start(t)
}

// Open opens the database at dsn, which Start returned, in this process or in
// another one. resolver gives the physical names of the tables and columns.
func (d Database) Open(dsn string, resolver behemoth.SchemaResolver) (*OpenedDatabase, error) {
	return d.open(dsn, resolver, nil)
}

// OpenWithFaults opens the database as Open does, with faults under the
// adapter. It returns an error for MongoDB, which has no database/sql driver.
func (d Database) OpenWithFaults(dsn string, resolver behemoth.SchemaResolver, faults *SQLFaults) (*OpenedDatabase, error) {
	return d.open(dsn, resolver, faults)
}

// IsSQL reports whether the database is a SQL one, so that OpenWithFaults can
// open it.
func (d Database) IsSQL() bool { return strings.Contains(d.Name, "/") }

// BehindProxy starts a Proxy on host in front of the database at dsn, and
// returns the connection string that leads through it. For SQLite, which has no
// server, it returns dsn and a nil Proxy. host is as in NewProxyOn.
func (d Database) BehindProxy(t testing.TB, host, dsn string) (string, *Proxy, error) {
	t.Helper()
	if d.move == nil {
		return dsn, nil, nil
	}
	var proxy *Proxy
	moved, err := d.move(dsn, func(address string) string {
		proxy = NewProxyOn(t, host, address)
		return proxy.Address()
	})
	return moved, proxy, err
}

// Setup starts the database, creates tables in it, and returns the adapter.
// The test's end closes the adapter and stops the database.
//
// It creates the tables on a connection pool that it closes, and returns the
// adapter over another. This checks that the tables are there for the next one
// to open the connection string, which can be another process.
func (d Database) Setup(t testing.TB, tables []schema.Table, resolver behemoth.SchemaResolver) behemoth.Database {
	t.Helper()
	return d.SetupWithFaults(t, tables, resolver, nil)
}

// SetupWithFaults does what Setup does, but the adapter it returns was opened
// with OpenWithFaults.
func (d Database) SetupWithFaults(t testing.TB, tables []schema.Table, resolver behemoth.SchemaResolver, faults *SQLFaults) behemoth.Database {
	t.Helper()
	dsn := d.Start(t)
	first, err := d.Open(dsn, resolver)
	require.NoError(t, err)
	err = first.CreateTables(t.Context(), tables)
	require.NoError(t, first.Close())
	require.NoError(t, err)

	opened, err := d.open(dsn, resolver, faults)
	require.NoError(t, err)
	t.Cleanup(func() { _ = opened.Close() })
	return opened.Adapter
}

// CreateTables creates tables in the database, as an application's first
// migration does. MongoDB has no migration driver, and gets the indexes.
func (o *OpenedDatabase) CreateTables(ctx context.Context, tables []schema.Table) error {
	return o.createTables(ctx, tables)
}

// LimitConnections limits how many connections the adapter opens at once. It
// does nothing for MongoDB, whose driver opens 100 at most.
func (o *OpenedDatabase) LimitConnections(n int) {
	if o.limit != nil {
		o.limit(n)
	}
}

// Close closes the adapter's connections.
func (o *OpenedDatabase) Close() error { return o.close() }

// sqlDatabase is a database that database/sql opens. Every SQL adapter runs
// on it.
type sqlDatabase struct {
	name         string
	driver       string // the name of the database/sql driver
	start        func(t testing.TB) (dsn string)
	move         moveServer
	schemaDriver func(*sql.DB, behemoth.SchemaResolver) migration.SchemaDriver
	adapter      func(*sql.DB, behemoth.SchemaResolver) behemoth.Database
	gorm         func(*sql.DB) gorm.Dialector
	bun          func() bunschema.Dialect
}

// with returns the Database of s under the adapter that build builds.
func (s sqlDatabase) with(adapter string, build func(*sql.DB, behemoth.SchemaResolver) (behemoth.Database, error)) Database {
	return Database{
		Name:  adapter + "/" + s.name,
		start: s.start,
		move:  s.move,
		open: func(dsn string, resolver behemoth.SchemaResolver, faults *SQLFaults) (*OpenedDatabase, error) {
			open := sql.Open
			if faults != nil {
				open = faults.Open
			}
			db, err := open(s.driver, dsn)
			if err != nil {
				return nil, err
			}
			built, err := build(db, resolver)
			if err != nil {
				_ = db.Close()
				return nil, err
			}
			schemaDriver := s.schemaDriver(db, resolver)
			return &OpenedDatabase{
				Adapter: built,
				Migration: migration.Backend{
					// Each of the four drivers is all three.
					Introspector: schemaDriver.(migration.SchemaIntrospector),
					Renderer:     schemaDriver.(migration.MigrationRenderer),
					Driver:       schemaDriver,
					DB:           built,
				},
				createTables: func(ctx context.Context, tables []schema.Table) error {
					return CreateTables(ctx, schemaDriver, tables)
				},
				close: db.Close,
				limit: db.SetMaxOpenConns,
			}, nil
		},
	}
}

// startSQLite returns the connection string of a database in a file of the
// test's. SQLite has one write lock and no queue for it. If every commit
// synced the disk, the many writers of a concurrent test would keep the lock
// so busy that one of them could miss it for the whole busy timeout.
func startSQLite(t testing.TB) (dsn string) {
	return "file:" + filepath.Join(t.TempDir(), "test.db") + "?_foreign_keys=on&_busy_timeout=10000&_synchronous=OFF"
}

// inContainer returns a start function that runs start, which starts a
// container of the database called name.
func inContainer(name string, start func(testing.TB, context.Context) (string, func())) func(testing.TB) string {
	return func(t testing.TB) string {
		t.Helper()
		if testing.Short() {
			t.Skipf("starts a %s container", name)
		}
		dsn, stop := start(t, t.Context())
		t.Cleanup(stop)
		return dsn
	}
}

func moveInURL(dsn string, to func(address string) string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", err
	}
	u.Host = to(u.Host)
	return u.String(), nil
}

func moveInMySQLDSN(dsn string, to func(address string) string) (string, error) {
	parsed, err := mysql.ParseDSN(dsn)
	if err != nil {
		return "", err
	}
	return strings.Replace(dsn, "("+parsed.Addr+")", "("+to(parsed.Addr)+")", 1), nil
}

// moveInMongoURI also sets directConnection. Without it, the driver goes past
// the new address to the one that the replica set reports.
func moveInMongoURI(uri string, to func(address string) string) (string, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return "", err
	}
	query := u.Query()
	query.Set("directConnection", "true")
	u.Host, u.RawQuery = to(u.Host), query.Encode()
	return u.String(), nil
}

func openMongo(uri string, resolver behemoth.SchemaResolver, faults *SQLFaults) (*OpenedDatabase, error) {
	if faults != nil {
		return nil, errors.New("SQLFaults can't wrap MongoDB")
	}
	parsed, err := connstring.ParseAndValidate(uri)
	if err != nil {
		return nil, err
	}
	client, err := mongo.Connect(context.Background(), options.Client().ApplyURI(uri))
	if err != nil {
		return nil, err
	}
	adapter := mongoAdapter.NewMongoAdapter(client, parsed.Database, resolver)
	return &OpenedDatabase{
		Adapter:      adapter,
		createTables: adapter.EnsureIndexes,
		close:        func() error { return client.Disconnect(context.Background()) },
	}, nil
}
