package testutils

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	bunAdapter "github.com/go-behemoth/behemoth/storage/adapters/bun"
	gormAdapter "github.com/go-behemoth/behemoth/storage/adapters/gorm"
	mongoAdapter "github.com/go-behemoth/behemoth/storage/adapters/mongo"
	mysqlAdapter "github.com/go-behemoth/behemoth/storage/adapters/mysql"
	pgAdapter "github.com/go-behemoth/behemoth/storage/adapters/postgres"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	sqlserverAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlserver"
	"github.com/uptrace/bun/dialect/sqlitedialect"
	"github.com/uptrace/bun/driver/sqliteshim"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/lib/pq"
	_ "github.com/mattn/go-sqlite3"
	_ "github.com/microsoft/go-mssqldb"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/uptrace/bun"

	goredis "github.com/redis/go-redis/v9"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/mongodb"
	"github.com/testcontainers/testcontainers-go/modules/mysql"
	"github.com/testcontainers/testcontainers-go/modules/redis"
	"github.com/testcontainers/testcontainers-go/wait"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

var MongoDBName = "testdb"

// The images the container suites start. Each is the oldest release Behemoth
// supports (docs/api/supported-databases.md), and an environment variable
// replaces it, so the suites can run against any other release, such as the
// newest:
//
//	BEHEMOTH_TEST_POSTGRES_IMAGE=postgres:17 go test ./storage/...
const (
	defaultPostgresImage = "postgres:15"
	defaultMySQLImage    = "mysql:8.4"
	defaultMongoImage    = "mongo:7.0"
	defaultMSSQLImage    = "mcr.microsoft.com/mssql/server:2019-latest"
	defaultRedisImage    = "redis:6.2-alpine"
)

// Image returns the image named by the environment variable env, or def when
// the variable is empty.
func Image(env, def string) string {
	if v := os.Getenv(env); v != "" {
		return v
	}
	return def
}

// PostgresImage, MySQLImage, MongoImage, MSSQLImage and RedisImage return the
// image a container suite starts for that database.
func PostgresImage() string { return Image("BEHEMOTH_TEST_POSTGRES_IMAGE", defaultPostgresImage) }
func MySQLImage() string    { return Image("BEHEMOTH_TEST_MYSQL_IMAGE", defaultMySQLImage) }
func MongoImage() string    { return Image("BEHEMOTH_TEST_MONGO_IMAGE", defaultMongoImage) }
func MSSQLImage() string    { return Image("BEHEMOTH_TEST_MSSQL_IMAGE", defaultMSSQLImage) }
func RedisImage() string    { return Image("BEHEMOTH_TEST_REDIS_IMAGE", defaultRedisImage) }

func SetupSQLiteTestDB(t *testing.T) *sql.DB {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("failed to open sqlite database: %v", err)
	}

	return db
}

func SetupSQLiteTestDBWithSchema(t *testing.T, schema string) *sql.DB {
	db := SetupSQLiteTestDB(t)
	_, err := db.Exec(schema)
	if err != nil {
		t.Fatalf("failed to create table: %v", err)
	}

	return db
}

// waitForLogin pings db until the server accepts a login, for up to a
// minute. A container's wait strategy can pass a moment before that: the
// port is open, or the "ready" line is logged, and the first login is still
// reset, more often on a busy CI runner. On failure it calls cleanup, so the
// container does not outlive the test.
func waitForLogin(t testing.TB, ctx context.Context, db *sql.DB, cleanup func(), name string) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		err := db.PingContext(ctx)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			cleanup()
			t.Fatalf("%s did not accept a login within a minute: %v", name, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// StartPostgres starts a Postgres container and returns the URL of its
// test database, user postgres and password secret, once the server
// accepts a login. stop terminates the container. A test that opens the
// database itself, such as through an opener, starts it with this.
func StartPostgres(t testing.TB, ctx context.Context) (dsn string, stop func()) {
	t.Helper()
	return StartPostgresWith(t, ctx)
}

// StartPostgresWith starts the container of StartPostgres with opts applied
// to its request, such as a network that it joins under a name. The URL it
// returns is the one for the test's own process.
func StartPostgresWith(t testing.TB, ctx context.Context, opts ...testcontainers.ContainerCustomizer) (dsn string, stop func()) {
	t.Helper()
	req := testcontainers.ContainerRequest{
		Image:        PulledImage(t, ctx, PostgresImage()),
		Env:          map[string]string{"POSTGRES_PASSWORD": "secret", "POSTGRES_DB": "testdb"},
		ExposedPorts: []string{"5432/tcp"},
		// The image starts a server for its setup and then restarts it, and
		// Docker's port proxy accepts connections before either is up. The
		// second "ready" line is the server the tests use.
		WaitingFor: wait.ForAll(
			wait.ForListeningPort("5432/tcp"),
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(2*time.Minute),
		),
	}

	request := testcontainers.GenericContainerRequest{ContainerRequest: req, Started: true}
	for _, opt := range opts {
		if err := opt.Customize(&request); err != nil {
			t.Fatal(err)
		}
	}
	pgContainer, err := testcontainers.GenericContainer(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	// Not with ctx: a test's context is done by the time its cleanups run.
	stop = func() { _ = testcontainers.TerminateContainer(pgContainer) }

	host, _ := pgContainer.Host(ctx)
	port, _ := pgContainer.MappedPort(ctx, "5432")
	dsn = fmt.Sprintf("postgres://postgres:secret@%s:%s/testdb?sslmode=disable", host, port.Port())

	probe, err := sql.Open("postgres", dsn)
	if err != nil {
		stop()
		t.Fatal(err)
	}
	defer probe.Close()
	waitForLogin(t, ctx, probe, stop, "Postgres")
	return dsn, stop
}

// SetupPostgresTestDB creates Postgres Container and returns *sql.DB opened from the container instance
// and a cleanup function to be called afterwards
func SetupPostgresTestDB(t *testing.T, ctx context.Context) (db *sql.DB, cleanup func()) {
	dsn, stop := StartPostgres(t, ctx)
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		stop()
		t.Fatal(err)
	}
	return db, func() {
		db.Close()
		stop()
	}
}

func SetupPostgresTestDBWithSchema(t *testing.T, ctx context.Context, schema string) (db *sql.DB, cleanup func()) {
	db, cleanup = SetupPostgresTestDB(t, ctx)

	_, err := db.Exec(schema)
	if err != nil {
		t.Fatal(err)
	}

	return db, cleanup
}

// StartMySQL starts a MySQL container and returns the DSN of its test
// database, user root and password secret, in the form of
// github.com/go-sql-driver/mysql, once the server accepts a login. stop
// terminates the container. A test that opens the database itself, such as
// through an opener, starts it with this.
func StartMySQL(t testing.TB, ctx context.Context) (dsn string, stop func()) {
	t.Helper()
	return StartMySQLWith(t, ctx)
}

// StartMySQLWith starts the container of StartMySQL with opts applied to its
// request, such as a network that it joins under a name. The DSN it returns
// is the one for the test's own process.
func StartMySQLWith(t testing.TB, ctx context.Context, opts ...testcontainers.ContainerCustomizer) (dsn string, stop func()) {
	t.Helper()
	mysqlContainer, err := mysql.Run(ctx, PulledImage(t, ctx, MySQLImage()), append([]testcontainers.ContainerCustomizer{
		mysql.WithDatabase("testdb"),
		mysql.WithUsername("root"),
		mysql.WithPassword("secret"),
	}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	// Not with ctx: a test's context is done by the time its cleanups run.
	stop = func() { _ = testcontainers.TerminateContainer(mysqlContainer) }

	dsn, err = mysqlContainer.ConnectionString(ctx, "tls=false")
	if err != nil {
		stop()
		t.Fatal(err)
	}

	probe, err := sql.Open("mysql", dsn)
	if err != nil {
		stop()
		t.Fatal(err)
	}
	defer probe.Close()
	waitForLogin(t, ctx, probe, stop, "MySQL")
	return dsn, stop
}

// SetupMySQLTestDB creates a MySQL container and returns a *sql.DB opened
// on its test database, and a cleanup function that closes it and stops
// the container.
func SetupMySQLTestDB(t *testing.T, ctx context.Context) (db *sql.DB, cleanup func()) {
	dsn, stop := StartMySQL(t, ctx)
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		stop()
		t.Fatal(err)
	}
	return db, func() {
		_ = db.Close()
		stop()
	}
}

func SetupMySQLTestDBWithSchema(t *testing.T, ctx context.Context, schema string) (db *sql.DB, cleanup func()) {
	db, cleanup = SetupMySQLTestDB(t, ctx)

	_, err := db.Exec(schema)
	if err != nil {
		t.Fatal(err)
	}

	return db, cleanup
}

// StartMongo starts a MongoDB container and returns the URI of its test
// database, MongoDBName. The server is a replica set of one member, because
// transactions need one. stop terminates the container.
func StartMongo(t testing.TB, ctx context.Context) (uri string, stop func()) {
	t.Helper()
	mongodbContainer, err := mongodb.Run(ctx, PulledImage(t, ctx, MongoImage()), mongodb.WithReplicaSet("rs0"))
	stop = func() { _ = testcontainers.TerminateContainer(mongodbContainer) }
	if err != nil {
		stop()
		t.Fatalf("failed to start container: %s", err)
	}
	host, _ := mongodbContainer.Host(ctx)
	port, _ := mongodbContainer.MappedPort(ctx, "27017")
	return fmt.Sprintf("mongodb://%s:%s/%s", host, port.Port(), MongoDBName), stop
}

// SetupMongoTestDB starts the container of StartMongo and returns a client of
// its server, and a function that terminates the container.
func SetupMongoTestDB(ctx context.Context, t *testing.T) (*mongo.Client, func()) {
	t.Helper()
	uri, stop := StartMongo(t, ctx)
	mongoClient, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		stop()
		t.Fatalf("failed to connect to MongoDB: %v", err)
	}
	return mongoClient, stop
}

func CleanupMongoTestDB(ctx context.Context, t *testing.T, client *mongo.Client, dbName string) error {
	collections, err := client.Database(dbName).ListCollectionNames(context.TODO(), bson.M{})
	if err != nil {
		return err
	}

	for _, coll := range collections {
		err := client.Database(dbName).Collection(coll).Drop(context.TODO())
		if err != nil {
			return fmt.Errorf("failed to drop collection %s: %w", coll, err)
		}
	}
	return nil
}

// StartMSSQL starts a SQL Server container and returns the URL of its server,
// user sa, once it accepts a login. The database is the server's default,
// master. stop terminates the container.
func StartMSSQL(t testing.TB, ctx context.Context) (dsn string, stop func()) {
	t.Helper()
	password := "SuperStrong@Passw0rd"
	mssqlContainer, err := testcontainers.Run(
		ctx,
		PulledImage(t, ctx, MSSQLImage()),
		testcontainers.WithEnv(map[string]string{
			"ACCEPT_EULA": "Y",
			"SA_PASSWORD": password,
			// Without a limit, the server takes most of the machine's memory
			// as its cache.
			"MSSQL_MEMORY_LIMIT_MB": "1024",
		}),
		testcontainers.WithExposedPorts("1433/tcp"),
		// SQL Server opens its port before it accepts logins, so the
		// port alone is not enough. The log line comes once it does.
		testcontainers.WithWaitStrategy(wait.ForAll(
			wait.ForListeningPort("1433/tcp"),
			wait.ForLog("SQL Server is now ready for client connections").WithStartupTimeout(2*time.Minute),
		)),
	)
	// Not with ctx: a test's context is done by the time its cleanups run.
	stop = func() { _ = testcontainers.TerminateContainer(mssqlContainer) }
	if err != nil {
		stop()
		t.Fatal(err)
	}

	host, err := mssqlContainer.Host(ctx)
	if err != nil {
		stop()
		t.Fatal(err)
	}

	port, err := mssqlContainer.MappedPort(ctx, "1433/tcp")
	if err != nil {
		stop()
		t.Fatal(err)
	}

	dsn = fmt.Sprintf(
		"sqlserver://sa:%s@%s:%s?encrypt=false&TrustServerCertificate=true",
		password,
		host,
		port.Port(),
	)

	probe, err := sql.Open("sqlserver", dsn)
	if err != nil {
		stop()
		t.Fatal(err)
	}
	defer probe.Close()
	waitForLogin(t, ctx, probe, stop, "SQL Server")
	return dsn, stop
}

// SetupMSSQLTestDB starts the container of StartMSSQL and returns a *sql.DB
// opened on it, and a function that closes it and stops the container.
func SetupMSSQLTestDB(t *testing.T) (db *sql.DB, cleanup func()) {
	t.Helper()
	dsn, stop := StartMSSQL(t, context.Background())
	db, err := sql.Open("sqlserver", dsn)
	if err != nil {
		stop()
		t.Fatal(err)
	}
	return db, func() {
		_ = db.Close()
		stop()
	}
}

func SetupMSSQLTestDBWithSchema(t *testing.T, ctx context.Context, schema string) (db *sql.DB, cleanup func()) {
	db, cleanup = SetupMSSQLTestDB(t)
	_, err := db.Exec(schema)
	if err != nil {
		t.Fatal(err)
	}

	return db, cleanup
}

func SetupGormTestDB(t *testing.T) (*gorm.DB, func()) {
	dbName := fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())
	db, err := gorm.Open(sqlite.Open(dbName), &gorm.Config{})
	if err != nil {
		t.Fatal("failed to connect database")
	}

	cleanup := func() {
		if sqliteDB, err := db.DB(); err == nil {
			sqliteDB.Close()
		}
	}

	return db, cleanup
}

// SetupGORMDBWithSchema opens a GORM database and runs schema (DDL) on it.
// The tables come from the DDL, not from AutoMigrate: the adapter never
// hands GORM a struct, so the test models need no gorm tags or TableName.
func SetupGORMDBWithSchema(t *testing.T, schema string) (db *gorm.DB, cleanup func()) {
	db, cleanup = SetupGormTestDB(t)
	if err := db.Exec("PRAGMA foreign_keys = ON;").Error; err != nil {
		t.Fatalf("failed to enable foreign keys: %v", err)
	}
	if err := db.Exec(schema).Error; err != nil {
		t.Fatalf("failed to create table: %v", err)
	}

	return db, cleanup
}

func SetupBunTestDB(t *testing.T) (db *bun.DB, cleanup func()) {
	dbName := fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())

	sqldb, err := sql.Open(sqliteshim.ShimName, dbName)
	if err != nil {
		t.Fatal("failed to connect database")
	}

	cleanup = func() {
		sqldb.Close()
	}

	db = bun.NewDB(sqldb, sqlitedialect.New())

	return db, cleanup
}

// SetupBunTestDBWithSchema opens a bun database and runs schema (DDL) on it.
// The tables come from the DDL, not from NewCreateTable().Model: the adapter
// never hands bun a struct, so the test models need no bun.BaseModel or tags.
func SetupBunTestDBWithSchema(t *testing.T, schema string) (db *bun.DB, cleanup func()) {
	db, cleanup = SetupBunTestDB(t)
	if _, err := db.ExecContext(context.Background(), schema); err != nil {
		t.Fatalf("failed to create table: %v", err)
	}

	return db, cleanup
}

// StartRedis starts a Redis container with opts applied, such as
// testcontainers.WithCmdArgs("--requirepass", "secret"), and returns the URL
// of its server, without a password. stop terminates the container.
func StartRedis(t *testing.T, ctx context.Context, opts ...testcontainers.ContainerCustomizer) (c *redis.RedisContainer, url string, stop func()) {
	t.Helper()
	c, err := redis.Run(ctx, PulledImage(t, ctx, RedisImage()), opts...)
	stop = func() { _ = testcontainers.TerminateContainer(c) }
	if err != nil {
		stop()
		t.Fatal(err)
	}
	if url, err = c.ConnectionString(ctx); err != nil {
		stop()
		t.Fatal(err)
	}
	return c, url, stop
}

// SetupRedisClient starts a Redis container and returns a client of its
// server. cleanup closes the client and terminates the container.
func SetupRedisClient(t *testing.T, ctx context.Context) (client *goredis.Client, cleanup func()) {
	t.Helper()
	_, url, stop := StartRedis(t, ctx)
	opts, err := goredis.ParseURL(url)
	if err != nil {
		stop()
		t.Fatal(err)
	}
	client = goredis.NewClient(opts)
	return client, func() {
		_ = client.Close()
		stop()
	}
}

// Adapter Setups

func SetupSQLiteAdapter(t *testing.T, db *sql.DB) *sqliteAdapter.SQLiteAdapter {
	adapter := &sqliteAdapter.SQLiteAdapter{DB: db}
	return adapter
}

func SetupGormAdapter(t *testing.T, db *gorm.DB) *gormAdapter.GormAdapter {
	return gormAdapter.NewGormAdapter(db, nil)
}

func SetupBunAdapter(t *testing.T, db *bun.DB) *bunAdapter.BunAdapter {
	return bunAdapter.NewBunAdapter(db, nil)
}

func SetupMongoAdapter(t *testing.T, client *mongo.Client, dbName string) *mongoAdapter.MongoAdapter {
	return mongoAdapter.NewMongoAdapter(client, dbName, nil)
}

func SetupPostgresAdapter(db *sql.DB) *pgAdapter.PostgresAdapter {
	return pgAdapter.NewPostgresAdapter(db, nil)
}

func SetupMySQLAdapter(db *sql.DB) *mysqlAdapter.MySQLAdapter {
	return mysqlAdapter.NewMySQLAdapter(db, nil)
}

func SetupMSSQLAdapter(db *sql.DB) *sqlserverAdapter.SQLServerAdapter {
	return sqlserverAdapter.NewSQLServerAdapter(db, nil)
}
