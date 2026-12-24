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
	"github.com/go-behemoth/behemoth/plugins/webhooks"
	"github.com/go-behemoth/behemoth/storage/adapters/mysql"
	"github.com/go-behemoth/behemoth/storage/adapters/postgres"
	"github.com/go-behemoth/behemoth/storage/adapters/redis"
	"github.com/go-behemoth/behemoth/storage/database"
	"github.com/go-behemoth/behemoth/storage/keyvalue"
)

// Components are the parts that a configuration file chooses by name, for
// [Main]. A program with parts of its own adds them to the result of
// [Builtin]:
//
//	parts := service.Builtin()
//	parts.Plugins = append(parts.Plugins, crm.Factory())
//	service.Main(parts)
type Components struct {
	// Plugins are the factories of the plugins. engine.BuildPlugins builds
	// the ones that the file has a section for, and refuses two factories
	// with one name.
	Plugins []core.PluginFactory

	// Databases are the openers of the databases. The adapter key in the
	// file's database section names one of them, and database.Open opens the
	// database with it.
	Databases []database.Opener

	// KeyValueStorages are the openers of the key-value storages. The adapter
	// key in the file's key_value section names one of them, and
	// keyvalue.Open opens the storage with it. A file without the section
	// uses none.
	KeyValueStorages []keyvalue.Opener
}

// Builtin returns the parts that come with Behemoth, which are those of the
// program behemothd. Each list is sorted by name:
//
//   - Plugins: every plugin of Behemoth.
//   - Databases: "mysql", through github.com/go-sql-driver/mysql, and
//     "postgres", through github.com/jackc/pgx/v5.
//   - KeyValueStorages: "redis", through github.com/redis/go-redis/v9.
//
// Each call returns new lists, so a program can change them. A plugin option
// that only code sets, such as emailpassword.Options.ValidatePassword, needs
// a factory of its own: replace the plugin's entry with the result of its
// Factory function, called with a function that sets the option.
func Builtin() Components {
	return Components{
		Plugins: []core.PluginFactory{
			emailpassword.Factory(),
			emailverification.Factory(),
			magiclink.Factory(),
			oauth.Factory(),
			phonenumber.Factory(),
			twofactor.Factory(),
			username.Factory(),
			webhooks.Factory(),
		},
		Databases: []database.Opener{
			mysql.Opener("mysql"),
			postgres.Opener("pgx"),
		},
		KeyValueStorages: []keyvalue.Opener{
			redis.Opener(),
		},
	}
}
