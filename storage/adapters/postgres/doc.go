// Package postgres is behemoth's PostgreSQL integration, in its own module so
// applications that don't use PostgreSQL don't depend on it:
//
//   - PostgresAdapter implements behemoth.Database (application reads/writes).
//   - PostgreSQLDriver implements the migration interfaces:
//     migration.SchemaDriver, migration.MigrationRenderer and migration.SchemaIntrospector.
//   - MigrationBackend bundles both into the migration.Backend that migration.Generate,
//     migration.Migrate and the behemoth CLI take.
//   - Opener opens the connection pool and builds both on it, for a program
//     that chooses the database by name with database.Open.
//
// The package imports no database/sql driver: open the *sql.DB with lib/pq,
// pgx/stdlib or any other PostgreSQL driver, or pass the driver's name to
// Opener. The adapter and the driver take the same behemoth.SchemaResolver,
// so application queries and migrations agree on physical table and column
// names.
package postgres
