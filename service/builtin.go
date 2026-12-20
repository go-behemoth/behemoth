package service

import (
	// Registers the driver "pgx", which the PostgreSQL opener connects with.
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/plugins/emailverification"
	"github.com/go-behemoth/behemoth/plugins/magiclink"
	"github.com/go-behemoth/behemoth/plugins/oauth"
	"github.com/go-behemoth/behemoth/plugins/phonenumber"
	"github.com/go-behemoth/behemoth/plugins/twofactor"
	"github.com/go-behemoth/behemoth/plugins/username"
	"github.com/go-behemoth/behemoth/storage/adapters/mysql"
	"github.com/go-behemoth/behemoth/storage/adapters/postgres"
	"github.com/go-behemoth/behemoth/storage/database"
)

// Factories returns the factories of the plugins that come with Behemoth,
// sorted by name. engine.BuildPlugins builds the ones that the configuration
// file has a section for.
//
// Each call returns a new slice, so a program can add the factory of its own
// plugin with append. A plugin option that only code sets, such as
// emailpassword.Options.ValidatePassword, needs a factory of its own: replace
// the plugin's entry with the result of its Factory function, called with a
// function that sets the option. Two factories with one name fail
// engine.BuildPlugins.
func Factories() []core.PluginFactory {
	return []core.PluginFactory{
		emailpassword.Factory(),
		emailverification.Factory(),
		magiclink.Factory(),
		oauth.Factory(),
		phonenumber.Factory(),
		twofactor.Factory(),
		username.Factory(),
	}
}

// Openers returns the openers of the databases that the service supports:
//
//   - "mysql": MySQL, through github.com/go-sql-driver/mysql
//   - "postgres": PostgreSQL, through github.com/jackc/pgx/v5
//
// The adapter key in the configuration file's database section names one of
// them, and database.Open opens the database with it. Each call returns a new
// slice, so a program can add an opener of its own with append.
func Openers() []database.Opener {
	return []database.Opener{
		mysql.Opener("mysql"),
		postgres.Opener("pgx"),
	}
}
