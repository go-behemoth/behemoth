// Package database opens a database chosen by name, as a configuration
// file names it. A storage adapter module that supports this exports an
// [Opener], and a program that reads the file passes a list of openers to
// [Open]. An application that opens its own connection doesn't need this
// package: it builds the adapter of the module it imports.
package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/migration"
	"github.com/go-behemoth/behemoth/telemetry"
)

// Opener opens one kind of database from a DSN. A storage adapter module
// that supports it exports a function that returns its Opener, such as
// postgres.Opener. A program that chooses the database from a
// configuration file builds a list of openers and passes it to [Open],
// which picks one by the file's adapter key.
type Opener struct {
	// Name is the value of the adapter key that selects this opener, such
	// as "postgres". Required.
	Name string

	// Open connects to the database that in.DSN names and checks that it
	// answers within ctx. It returns the adapter and the migration backend,
	// both on one connection pool, and a Close that closes the pool.
	// Required.
	//
	// On an error, Open closes what it opened. [Open] removes the DSN and
	// its password from the text of the error, so an implementation may
	// return a driver's error as it is.
	Open func(ctx context.Context, in OpenInput) (*Opened, error)
}

// OpenInput is what an [Opener] gets from [Open], which sets every field
// from its arguments. A new input is added as a field, so an opener written
// in another module keeps compiling.
type OpenInput struct {
	// DSN is the connection string, read from Config.DSN. It holds the
	// database password, so the opener must not log it.
	DSN string

	// Resolver maps the canonical table and column names to physical ones.
	// It is the resolver Prepare built (PreparedApp.Resolver), so that
	// queries and migrations agree on the names. Nil maps every name to
	// itself.
	Resolver behemoth.SchemaResolver

	// Logger receives the text of every statement the adapter runs, at
	// Debug. Nil = none.
	Logger telemetry.Logger

	// Pool holds the settings of the connection pool. The opener applies
	// them with [Pool.Apply].
	Pool Pool
}

// Opened is a database that an [Opener] opened: an adapter and a migration
// backend that share one connection pool.
type Opened struct {
	// Database is the adapter. Pass it to engine.Boot.
	Database behemoth.Database

	// Migration is the backend for migration.Generate, migration.Migrate,
	// and the cli package. [Open] sets its Close to nil, so that a
	// migration run leaves open the pool that Database uses.
	Migration migration.Backend

	// Close closes the connection pool. Call it once, after
	// engine.Instance.Close has returned, since the instance uses Database
	// until then.
	Close func() error
}

// Config is the section of a configuration file that chooses the
// database. config.Decode fills it, and decodes its DSN with
// config.With(secretsource.Decode):
//
//	adapter: postgres
//	dsn: {file: /run/secrets/database-dsn}
//	pool:
//	  max_open_conns: 20
type Config struct {
	// Adapter names the [Opener] to use, such as "postgres". Required.
	Adapter string `config:"adapter"`

	// DSN is the source of the connection string. [Open] reads its current
	// secret once. A DSN holds the database password, so a file names it
	// by reference, such as a mounted file or an environment variable, and
	// doesn't write it out. Required.
	DSN crypto.SecretSource `config:"dsn"`

	// Pool holds the settings of the connection pool. The zero value keeps
	// the defaults of database/sql.
	Pool Pool `config:"pool"`
}

// Validate reports the first problem with c that it can find without I/O:
// a missing adapter name, a missing DSN source, or a negative pool
// setting. It doesn't check that an opener has the adapter's name: [Open]
// does, against its list.
func (c Config) Validate() error {
	const op = "database.Config.Validate"
	if c.Adapter == "" {
		return errs.NewConfigurationError(op, "Config.Adapter is empty: name the database adapter, such as postgres", nil)
	}
	if c.DSN == nil {
		return errs.NewConfigurationError(op, "Config.DSN is nil: name the source of the connection string", nil)
	}
	return c.Pool.Validate()
}

// Pool holds the settings of a connection pool. A zero field keeps the
// default of database/sql. Each process has its own pool, so with several
// replicas the database sees up to MaxOpenConns connections from each.
type Pool struct {
	// MaxOpenConns limits the open connections. Zero = no limit.
	MaxOpenConns int `config:"max_open_conns"`

	// MaxIdleConns limits the idle connections the pool keeps. Zero = the
	// default of database/sql, which is 2.
	MaxIdleConns int `config:"max_idle_conns"`

	// ConnMaxLifetime closes a connection this long after it was opened.
	// Zero = connections are kept for as long as they work.
	ConnMaxLifetime time.Duration `config:"conn_max_lifetime"`

	// ConnMaxIdleTime closes a connection that has been idle this long.
	// Zero = idle connections are kept.
	ConnMaxIdleTime time.Duration `config:"conn_max_idle_time"`
}

// Validate returns a configuration error when a setting of p is negative.
func (p Pool) Validate() error {
	const op = "database.Pool.Validate"
	for _, s := range []struct {
		key      string
		negative bool
		value    any
	}{
		{"max_open_conns", p.MaxOpenConns < 0, p.MaxOpenConns},
		{"max_idle_conns", p.MaxIdleConns < 0, p.MaxIdleConns},
		{"conn_max_lifetime", p.ConnMaxLifetime < 0, p.ConnMaxLifetime},
		{"conn_max_idle_time", p.ConnMaxIdleTime < 0, p.ConnMaxIdleTime},
	} {
		if s.negative {
			return errs.NewConfigurationError(op, fmt.Sprintf("pool.%s is negative: %v", s.key, s.value), nil)
		}
	}
	return nil
}

// Apply sets the non-zero settings of p on db. It leaves the others at
// the defaults of database/sql. A zero MaxIdleConns isn't passed on:
// db.SetMaxIdleConns(0) would keep no idle connection.
func (p Pool) Apply(db *sql.DB) {
	if p.MaxOpenConns > 0 {
		db.SetMaxOpenConns(p.MaxOpenConns)
	}
	if p.MaxIdleConns > 0 {
		db.SetMaxIdleConns(p.MaxIdleConns)
	}
	if p.ConnMaxLifetime > 0 {
		db.SetConnMaxLifetime(p.ConnMaxLifetime)
	}
	if p.ConnMaxIdleTime > 0 {
		db.SetConnMaxIdleTime(p.ConnMaxIdleTime)
	}
}

// Open opens the database that cfg chooses, with the opener in openers
// whose Name is cfg.Adapter:
//
//  1. It checks cfg with [Config.Validate], and checks that every
//     opener in openers has a Name, an Open, and a Name no other has.
//  2. It reads the current secret of cfg.DSN once.
//  3. It calls the opener with the DSN, resolver, logger, and cfg.Pool.
//
// resolver is the resolver Prepare built (PreparedApp.Resolver). logger
// receives the text of every statement the adapter runs, at Debug, and nil
// means none.
//
// The result's Migration.Close is nil, whatever the opener set. The caller
// closes the pool with the result's Close, after engine.Instance.Close.
//
// Open returns a configuration error for a problem with cfg or openers, an
// adapter no opener has, or a DSN that can't be read or is empty. An
// adapter it doesn't know is reported with the names it knows. It makes
// one attempt to connect: when the database doesn't answer within ctx, it
// returns the opener's error. No error of Open holds the DSN or its
// password. When the opener's error text holds either, Open returns an
// error with the text replaced, which doesn't wrap the opener's error.
func Open(ctx context.Context, openers []Opener, cfg Config, resolver behemoth.SchemaResolver, logger telemetry.Logger) (*Opened, error) {
	const op = "database.Open"
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	opener, err := find(op, openers, cfg.Adapter)
	if err != nil {
		return nil, err
	}
	dsn, err := currentDSN(ctx, cfg.DSN)
	if err != nil {
		return nil, errs.NewConfigurationError(op, fmt.Sprintf("the %s DSN: %v", cfg.Adapter, err), err)
	}

	opened, err := opener.Open(ctx, OpenInput{DSN: dsn, Resolver: resolver, Logger: logger, Pool: cfg.Pool})
	if err != nil {
		return nil, fmt.Errorf("%s: open the %s database: %w", op, cfg.Adapter, redact(err, dsn))
	}
	if opened == nil || opened.Database == nil || opened.Close == nil {
		if opened != nil && opened.Close != nil {
			_ = opened.Close()
		}
		return nil, errs.NewConfigurationError(op,
			fmt.Sprintf("the %s opener returned no Database or no Close", cfg.Adapter), nil)
	}
	opened.Migration.Close = nil
	return opened, nil
}

// find returns the opener in openers named name, after it checks the whole
// list: a list with an opener that has no Name or no Open, or two openers
// with one Name, is a mistake in the program whatever the file names.
func find(op string, openers []Opener, name string) (Opener, error) {
	var found *Opener
	names := make([]string, 0, len(openers))
	for i, o := range openers {
		if o.Name == "" || o.Open == nil {
			return Opener{}, errs.NewConfigurationError(op,
				fmt.Sprintf("opener %d of the list has no Name or no Open", i), nil)
		}
		if slices.Contains(names, o.Name) {
			return Opener{}, errs.NewConfigurationError(op,
				fmt.Sprintf("two openers in the list are named %q", o.Name), nil)
		}
		names = append(names, o.Name)
		if o.Name == name {
			found = &openers[i]
		}
	}
	if found == nil {
		slices.Sort(names)
		return Opener{}, errs.NewConfigurationError(op,
			fmt.Sprintf("no opener for the adapter %q; the openers are: %s", name, strings.Join(names, ", ")), nil)
	}
	return *found, nil
}

// currentDSN returns the current secret of source, the connection string.
func currentDSN(ctx context.Context, source crypto.SecretSource) (string, error) {
	secrets, current, err := source.Load(ctx)
	if err != nil {
		return "", err
	}
	if dsn := secrets[current]; dsn != "" {
		return dsn, nil
	}
	return "", errors.New("the source has no current secret, or an empty one")
}

// redactedText replaces a DSN or a password in the text of an error.
const redactedText = "[redacted]"

// redactedError is an error whose text had a DSN or a password in it. It
// doesn't wrap the original error, whose text still holds them.
type redactedError struct{ text string }

func (e *redactedError) Error() string { return e.text }

// redact returns err when its text holds neither dsn nor a password found
// in dsn, so that errors.Is and errors.As still see through it. Otherwise
// it returns a [redactedError] with each of them replaced.
func redact(err error, dsn string) error {
	text := err.Error()
	secrets := append([]string{dsn}, passwordsIn(dsn)...)
	// The longest first, so that a password inside the DSN doesn't break
	// up the DSN before it is replaced whole.
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	replaced := text
	for _, s := range secrets {
		if s != "" {
			replaced = strings.ReplaceAll(replaced, s, redactedText)
		}
	}
	if replaced == text {
		return err
	}
	return &redactedError{text: replaced}
}

// passwordsIn returns the password that dsn holds, in each form an error
// might quote it, for the three forms of DSN the SQL drivers take:
//
//   - a URL, such as postgres://user:PASSWORD@host/db: the password as
//     written, and percent-decoded
//   - key-value pairs, such as "host=h password=PASSWORD", SQL Server's
//     "password=PASSWORD;", or a URL's query "?password=PASSWORD": the
//     value of the keys password and pwd, in any letter case, with and
//     without its quotes
//   - MySQL's user:PASSWORD@tcp(host)/db: the text between the first colon
//     and the last @ before the last slash, which is how the MySQL driver
//     reads it
//
// It returns nothing for a DSN that holds no password. It may return text
// that isn't a password, which only means that more of an error is
// replaced.
func passwordsIn(dsn string) []string {
	var found []string
	if scheme := strings.Index(dsn, "://"); scheme >= 0 {
		for _, raw := range urlPasswords(dsn[scheme+3:]) {
			found = append(found, raw)
			if decoded, err := url.PathUnescape(raw); err == nil && decoded != raw {
				found = append(found, decoded)
			}
		}
	} else if slash := strings.LastIndex(dsn, "/"); slash >= 0 {
		head := dsn[:slash]
		if at := strings.LastIndex(head, "@"); at >= 0 {
			if colon := strings.Index(head[:at], ":"); colon >= 0 {
				found = append(found, head[colon+1:at])
			}
		}
	}
	return append(found, keyValuePasswords(dsn)...)
}

// urlPasswords returns the password of a URL as written, from rest, the
// URL after its "://". A password with an unescaped slash or @ makes the
// end of the user information unclear, so it returns the reading of both
// rules that find one: the user information ends at the last @ before the
// first slash, question mark, or hash, or at the last @ of rest.
func urlPasswords(rest string) []string {
	var found []string
	authority := rest
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		authority = rest[:end]
	}
	for _, s := range []string{authority, rest} {
		at := strings.LastIndex(s, "@")
		if at < 0 {
			continue
		}
		if colon := strings.Index(s[:at], ":"); colon >= 0 {
			if p := s[colon+1 : at]; !slices.Contains(found, p) {
				found = append(found, p)
			}
		}
	}
	return found
}

// keyValuePasswords returns the values of the keys password and pwd in
// dsn, in any letter case. A value ends at a space or a semicolon, or, when
// it starts with a quote, at the matching quote. A quoted value is returned
// with and without its quotes.
func keyValuePasswords(dsn string) []string {
	var found []string
	lower := strings.ToLower(dsn)
	for _, key := range []string{"password", "pwd"} {
		for from := 0; ; {
			i := strings.Index(lower[from:], key)
			if i < 0 {
				break
			}
			i += from
			from = i + len(key)
			// The key starts the DSN or follows a separator, so that a key
			// such as "sslpassword" isn't read as "password".
			if i > 0 && !strings.ContainsRune(" \t;?&", rune(dsn[i-1])) {
				continue
			}
			j := from
			for j < len(dsn) && dsn[j] == ' ' {
				j++
			}
			if j >= len(dsn) || dsn[j] != '=' {
				continue
			}
			j++
			for j < len(dsn) && dsn[j] == ' ' {
				j++
			}
			if value := valueAt(dsn, j); value != "" {
				found = append(found, value)
				if quote := dsn[j]; quote == '\'' || quote == '"' {
					found = append(found, value[1:len(value)-1])
				}
			}
		}
	}
	return found
}

// valueAt returns the value that starts at index i of dsn: up to the
// matching quote when it starts with one, quotes included, and up to a
// space, a semicolon, or an ampersand otherwise.
func valueAt(dsn string, i int) string {
	if i >= len(dsn) {
		return ""
	}
	if quote := dsn[i]; quote == '\'' || quote == '"' {
		for j := i + 1; j < len(dsn); j++ {
			if dsn[j] == '\\' {
				j++
				continue
			}
			if dsn[j] == quote {
				return dsn[i : j+1]
			}
		}
		return dsn[i:]
	}
	end := i
	for end < len(dsn) && !strings.ContainsRune(" \t;&", rune(dsn[end])) {
		end++
	}
	return dsn[i:end]
}
