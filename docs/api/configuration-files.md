# Configuration files

`engine.BuildPlugins` builds Behemoth's plugins from a configuration file. Your program reads the file with a YAML, TOML, or JSON library and passes the plugins' sections to `BuildPlugins`. It reads each section into its plugin's options, checks them, and returns the plugins for `engine.Prepare`.

`BuildPlugins` needs no database, so it reports a mistake in the file before your program connects to anything.

This page is for a program of your own that reads a file. [The service](service.md) describes `behemothd`, which takes one file for all of Behemoth's settings.

## Build the plugins

Each plugin has a `Factory` function, which returns a `core.PluginFactory`. List the factories of the plugins your program can build, and pass them to `BuildPlugins` with the file's sections:

```go
import (
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/plugins/magiclink"
	"github.com/go-behemoth/behemoth/plugins/username"
)

// Read the file with your YAML, TOML, or JSON library.
var file struct {
	Plugins map[string]any `yaml:"plugins"`
}
// ...

factories := []core.PluginFactory{
	emailpassword.Factory(),
	username.Factory(),
	magiclink.Factory(),
}
plugins, err := engine.BuildPlugins(factories, file.Plugins)
if err != nil {
	return err
}

app, err := engine.Prepare(plugins, engine.PrepareConfig{})
// ...
inst, err := engine.Boot(ctx, app, db, engine.BootConfig{ /* ... */ })
```

`BuildPlugins` builds a plugin for each section, with the factory of the same name. The list can hold more factories than a file uses: a plugin without a section isn't built. The plugins come back in the order `Prepare` takes them: each plugin after the plugins it needs, and otherwise by name.

`BuildPlugins` takes the sections as the library returns them: maps with string keys, lists, strings, numbers, and booleans.

## Write the file

Each plugin's section is a map under the plugin's name, and each key in it sets one option:

```yaml
plugins:
  emailpassword:
    min_password_length: 12
    reset:
      link_url: https://app.example.com/auth/reset
  username:
    reserved: [admin, support]
  magiclink:
    link_url: https://app.example.com/auth/magic
    ttl: 10m
    request_limit:
      max: 3
      window: 1h
```

Your program chooses where the sections sit in the file, here under `plugins`, and passes the map that holds them to `BuildPlugins`. The sections follow these rules:

- A section's name is its plugin's name: `emailpassword`, `username`, `phonenumber`, `magiclink`, `emailverification`, `oauth`, `twofactor`, or `webhooks`.
- A key is the option's name in snake case: `MinPasswordLength` is `min_password_length`. The options table on each plugin's page lists its keys.
- A key that the file leaves out, or sets to null, keeps the option's default.
- A section with no keys, such as `emailpassword:` on a line of its own, builds the plugin with its defaults.

### Values

Each kind of option takes one kind of value:

- Text, such as `link_url`: a string. A number or a boolean fails, so quote a value such as `0123`, which YAML reads as the number 83.
- Whole numbers, such as `min_password_length`: a whole number. A fraction fails.
- Durations, such as `ttl`: a string in Go's syntax, such as `90s`, `15m`, or `72h`. A number fails, since its unit would be a guess.
- Booleans, such as `wait_for_send`: `true` or `false`.
- Lists, such as `reserved`: a list. It replaces the option's default list.
- Limits, such as `request_limit`: a map of `max`, the attempts allowed, and `window`, a duration. Set both, or neither for the default. `BuildPlugins` refuses a limit with only one of them.
- Groups of options, such as `reset` in the `emailpassword` section: a map of the group's keys.
- Lists of groups, such as `callouts` in the `webhooks` section: a list with a map for each group.
- Groups that you name, such as `events` in the `webhooks` section: a map from each name to the group's keys.

## Options a file can't set

These options are functions or Go values, which a file can't hold:

| Option | What it holds |
| --- | --- |
| `emailpassword.Options.ValidatePassword` | a function that checks a new password |
| `emailpassword.Options.ValidateEmail` | a function that checks the email at sign-up |
| `oauth.Options.CustomProviders` | providers you implement |
| `oauth.Options.HTTPClient` | the `*http.Client` that the built-in providers call with |

Set them with functions that you pass to the plugin's `Factory`. Each function gets the options after the section is read and before the plugin checks them, so it can also replace a value from the file:

```go
factories := []core.PluginFactory{
	emailpassword.Factory(func(o *emailpassword.Options) {
		o.ValidatePassword = CHECK_PASSWORD
	}),
	oauth.Factory(func(o *oauth.Options) {
		o.CustomProviders = []oauth.Provider{YOUR_PROVIDER}
	}),
}
```

`CHECK_PASSWORD` is a `func(password string) error` of your program. `YOUR_PROVIDER` is an `oauth.Provider` that you implement; see [Write a provider](oauth.md#write-a-provider).

### The OAuth client secret

`oauth.ProviderConfig.ClientSecret` has the key `client_secret`, and holds a `crypto.SecretSource`. A file sets it when your program passes `config.With(secretsource.Decode)` to `BuildPlugins`. Without a `config.With` for `crypto.SecretSource`, a `client_secret` key fails, and the file can configure only OpenID Connect providers that are public clients.

Under `client_secret`, the file says where the secret is, with one of these keys:

- `file`: the absolute path of a file that holds the secret
- `dir`: the absolute path of a directory that holds the secret's versions
- `env`: the name of an environment variable that holds the secret. A name holds only ASCII letters, digits, and underscores, and doesn't start with a digit.

```yaml
plugins:
  oauth:
    callback_url: https://app.example.com/auth/callback
    providers:
      - kind: google
        client_id: 1234567890-abc123def456.apps.googleusercontent.com
        client_secret:
          file: /run/secrets/google-client-secret
      - kind: github
        client_id: Iv1.8a61f9b3a7aba766
        client_secret:
          env: GITHUB_CLIENT_SECRET
```

```go
import (
	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/secretsource"
)

plugins, err := engine.BuildPlugins(factories, file.Plugins, config.With(secretsource.Decode))
```

The file and the variable hold the secret and nothing else. One newline at the end of the file is removed. The file's mode must not let other users read it: set `0400`, or `0440` with a group the process is in. Windows has no such mode, and the check is skipped there. A directory is laid out as [Read a directory](secrets.md#read-a-directory) describes, with one file per version and `current`, and the plugin uses the current version. [One secret: `File` and `Variable`](secrets.md#one-secret-file-and-variable) covers the other two.

The plugin reads the secret when it starts, and again for each request to the provider's token or revocation endpoint, so a new secret in the file, or a new `current` in the directory, takes effect without a restart. A missing file, a file that other users can read, and an unset variable stop `engine.Boot` with an error that names them:

```text
plugin "oauth" Init failed: oauth.Init: Options.Providers[1].ClientSecret: client secret: secretsource.Variable: GITHUB_CLIENT_SECRET is not set
```

`BuildPlugins` refuses any other value under `client_secret`: a string, such as the secret itself written into the file, a relative path under `file` or `dir`, and a name with any other character under `env`. These checks catch most secrets written in the wrong place, and the errors don't show the value:

```text
BuildPlugins: oauth.providers[0].client_secret: want {file: <path>}, {dir: <path>} or {env: <variable>}, got a string
BuildPlugins: oauth.providers[0].client_secret: want a variable's name under env, got a string that has a character other than an ASCII letter, a digit or an underscore
```

A secret made only of letters, digits, and underscores, starting with a letter, passes as a name. Written under `env`, it shows in the error of the plugin's first load, as the name of a variable that is not set.

To read the secret from somewhere else, such as a secrets manager, pass a function of your own to `config.With`. It gets the key's value as your library read it, and returns a `crypto.SecretSource`. `BuildPlugins` reports its error with the key's path, so keep the value out of that error.

## Plugins that need another plugin

`username` and `phonenumber` sign users in through the `emailpassword` plugin. A file with either section needs an `emailpassword` section too, even one with no keys:

```yaml
plugins:
  emailpassword:
  username:
    reserved: [admin, support]
```

`BuildPlugins` builds `emailpassword` first, and gives that plugin to the others.

## Errors

`BuildPlugins` returns one error that holds every problem it finds in the file, one per line. Each problem is a configuration error (`errs.CategoryConfiguration`). A file can have these problems:

- A key that the plugin doesn't have, or a value of the wrong kind. The error names the key, such as `magiclink.ttl`. For an unknown key, it lists the keys that the section takes.
- An option that can't work, such as a `link_url` that isn't an absolute URL, or that is plain `http` on a host other than `localhost` and the loopback addresses. The plugin's `Options.Validate` finds it, and names the option's Go field, such as `Options.LinkURL`. The options table on the plugin's page gives the field's key. `Boot` runs the same check on a plugin built with `New`.
- A section that no factory builds. The error lists the plugins that your program has factories for.
- A plugin that needs a plugin the file has no section for, such as `username` without `emailpassword`.

For example:

```text
BuildPlugins: no plugin is named "magiclinks"; the plugins are: emailpassword, magiclink, username
BuildPlugins: magiclink.ttl: want a duration such as "15m" or "72h", got 10
BuildPlugins: username needs the plugin "emailpassword", and the file has no section for it
```

Some problems show only after others are fixed:

- `Validate` checks a plugin's options only once every key and value in its section can be read.
- A plugin whose needed plugin failed isn't built. Its section is checked once the needed plugin builds.

For a key or a value that can't be read, the error holds a `*config.Error`, whose `Path` is the key. `errors.As` finds the first one.

A mistake in the list of factories stops `BuildPlugins` before it builds anything, whatever the file holds. These mistakes are in your program:

- a factory without a `Name` or a `Build`
- two factories with one name
- factories whose `Needs` form a cycle

## Open the database

`database.Open`, in the `storage/database` package, opens the database that a section of the file names. It opens it through an opener, which a storage adapter module exports. The PostgreSQL and MySQL modules have one. With any other adapter, your program opens the connection and builds the adapter itself.

```yaml
database:
  adapter: postgres
  dsn:
    file: /run/secrets/database-dsn
  pool:
    max_open_conns: 20
    conn_max_lifetime: 30m
```

Read the section into a `database.Config` with `config.Decode`, and pass it to `database.Open` with the list of openers your program ships:

```go
import (
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/secretsource"
	"github.com/go-behemoth/behemoth/storage/adapters/mysql"
	"github.com/go-behemoth/behemoth/storage/adapters/postgres"
	"github.com/go-behemoth/behemoth/storage/database"
)

// file.Database is the database section, as your YAML, TOML, or JSON
// library read it.
var cfg database.Config
if err := config.Decode(file.Database, &cfg, config.With(secretsource.Decode)); err != nil {
	return err
}

app, err := engine.Prepare(plugins, engine.PrepareConfig{})
if err != nil {
	return err
}

openers := []database.Opener{postgres.Opener("pgx"), mysql.Opener("mysql")}
db, err := database.Open(ctx, openers, cfg, app.Resolver, nil)
if err != nil {
	return err
}
defer db.Close()

inst, err := engine.Boot(ctx, app, db.Database, engine.BootConfig{ /* ... */ })
if err != nil {
	return err
}
defer inst.Close(context.Background())
```

`database.Open` takes the resolver that `Prepare` built, so call it after `Prepare`. Its last argument is a logger for the text of each statement the adapter runs, at Debug, and nil means none. Go runs deferred calls in reverse order, so the instance closes before the connection pool it uses.

The section has these keys:

- `adapter`: the opener's name, `postgres` or `mysql`. Required.
- `dsn`: where the connection string is. A file names it as it names a [client secret](#the-oauth-client-secret): `file` or `dir` and an absolute path, or `env` and a variable's name. The secret is the whole DSN, password included. Required.
- `pool.max_open_conns`: the most connections the pool opens. 0, the default, means no limit.
- `pool.max_idle_conns`: the most idle connections the pool keeps. 0 keeps the default of `database/sql`, which is 2.
- `pool.conn_max_lifetime`: a duration, after which a connection is closed and replaced. 0 keeps connections for as long as they work.
- `pool.conn_max_idle_time`: a duration, after which an idle connection is closed. 0 keeps idle connections.

Each process has its own pool, so with three replicas the database sees up to three times `max_open_conns`.

`database.Open` reads the DSN once, so a new database password takes a restart. It connects once, within `ctx`, and doesn't retry: when the database doesn't answer, it returns an error, and your platform restarts the process. It returns:

- `Database`: the adapter, for `engine.Boot`
- `Migration`: the migration backend, on the same pool, for `migration.Generate`, `migration.Migrate`, and the `cli` package. Its `Close` is nil, so a migration run leaves the pool open.
- `Close`: closes the pool. Call it after `engine.Instance.Close`.

Each opener takes the name of the `database/sql` driver it connects with:

| Adapter | Opener | Driver |
| --- | --- | --- |
| `postgres` | `postgres.Opener(NAME)` | `"pgx"` after an import of `github.com/jackc/pgx/v5/stdlib`, or `"postgres"` after an import of `github.com/lib/pq` |
| `mysql` | `mysql.Opener(NAME)` | `"mysql"`. The mysql module imports `github.com/go-sql-driver/mysql`, which registers it. |

NAME is the name the driver registers. An opener refuses an empty name, and a name no imported driver registered.

### Database errors

`database.Open` returns a configuration error (`errs.CategoryConfiguration`) for a mistake in the section or in your program:

```text
database.Config.Validate: Config.Adapter is empty: name the database adapter, such as postgres
database.Open: no opener for the adapter "postgress"; the openers are: mysql, postgres
database.Open: the postgres DSN: secretsource.File: /run/secrets/database-dsn: no such file or directory
database.Open: open the postgres database: postgres.Opener: no database/sql driver is registered as "pgx": import the package that registers it, such as github.com/jackc/pgx/v5/stdlib for pgx
```

A database that refuses the login, or doesn't answer, gives the driver's error:

```text
database.Open: open the postgres database: the database didn't answer: failed to connect to `user=app database=app`: db:5432 (db): failed SASL auth: FATAL: password authentication failed for user "app" (SQLSTATE 28P01)
```

A driver's error can quote the DSN or its password, so `database.Open` replaces both with `[redacted]`. An error it changed doesn't wrap the driver's error, whose text still holds them, so `errors.As` doesn't find the driver's type in it.

When the DSN isn't well formed, a driver's error can also quote a piece of the password. If the connection fails with such a DSN, the PostgreSQL and MySQL openers return a configuration error that says how to write the DSN, and leave out the driver's error:

```text
database.Open: open the postgres database: postgres.Opener: the connection failed, and the driver's error is left out, since it can quote a piece of the password: the DSN isn't well formed. Write it as postgres://user:password@host:5432/name, with the special characters of the password percent-encoded, such as %40 for @, %2F for /, %3F for ?, %23 for #, and %25 for %. Or write it as host=... user=... password='...' dbname=..., with \' for a quote in the password and \\ for a backslash
```

Correct the DSN, and the next failure shows the driver's error again.

A DSN without its host can still look complete when the password has an unescaped `@`. In `postgres://app:one@two/name`, `two` is read as the host, and the error names it.

A mistake in the list of openers stops `database.Open` whatever the file names:

- an opener without a `Name` or an `Open`
- two openers with one name

## Open a key-value storage

`keyvalue.Open`, in the `storage/keyvalue` package, does the same for the key-value storage of `BootConfig.KV`, which holds the rate-limit counters and [the session cache](sessions.md#the-session-cache). The only opener is `redis.Opener`, in the Redis module.

```yaml
key_value:
  adapter: redis
  url:
    file: /run/secrets/redis-url
```

Both keys are required. `url` names the place of the URL, as `dsn` does for the database.

```go
import (
	"github.com/go-behemoth/behemoth/storage/adapters/redis"
	"github.com/go-behemoth/behemoth/storage/keyvalue"
)

// file.KeyValue is the key_value section, as your YAML, TOML, or JSON
// library read it.
var cfg keyvalue.Config
if err := config.Decode(file.KeyValue, &cfg, config.With(secretsource.Decode)); err != nil {
	return err
}

kv, err := keyvalue.Open(ctx, []keyvalue.Opener{redis.Opener()}, cfg)
if err != nil {
	return err
}
defer kv.Close()

inst, err := engine.Boot(ctx, app, db.Database, engine.BootConfig{
	KV: kv.Storage,
	// ...
})
if err != nil {
	return err
}
defer inst.Close(context.Background())
```

Without the section, leave `KV` nil: Behemoth then keeps everything in the database.

The URL is `redis://user:PASSWORD@host:6379/0`, or `rediss://` for TLS, and the number at the end is the database number. Percent-encode the special characters of the password, such as `%2F` for `/` and `%23` for `#`. `redis.Opener` refuses a URL whose password has an unescaped `/`, `?`, or `#`. [Keep counters and sessions in Redis](service.md#keep-counters-and-sessions-in-redis) describes the rest of the URL, and what happens while Redis is down.

`keyvalue.Open` reads the URL once, so a new password takes a restart. It pings Redis within `ctx`, and returns an error when Redis doesn't answer. As with the database, no error shows the URL or its password:

```text
keyvalue.Open: open the redis storage: ping Redis: WRONGPASS invalid username-password pair or user is disabled.
```

go-redis also writes some problems to a logger of its own, which prints to standard error. To send them to your log, call `redis.SetLogger` of `github.com/redis/go-redis/v9`, which sets the logger for the whole process.

## Set Boot's options

Most of the settings of `engine.BootConfig` are structs that a section of the file can fill. Choose the sections' names yourself, and give each struct a field in a struct of your own:

```go
var file struct {
	Secrets       secretsource.Config  `config:"secrets"`
	Session       core.SessionConfig   `config:"session"`
	Token         core.TokenConfig     `config:"token"`
	RateLimit     core.RateLimitConfig `config:"rate_limit"`
	Audit         core.AuditConfig     `config:"audit"`
	Router        httpapi.RouterConfig `config:"router"`
	JWT           crypto.JWTConfig     `config:"jwt"`
	Password      crypto.Params        `config:"password"`
	PasswordLimit crypto.PasswordLimit `config:"password_limit"`
	Outbound      outbound.Options     `config:"outbound"`
}
// sections is the file, as your YAML, TOML, or JSON library read it.
if err := config.Decode(sections, &file); err != nil {
	return err
}

source, err := file.Secrets.Source(tel)
if err != nil {
	return err
}
inst, err := engine.Boot(ctx, app, db, engine.BootConfig{
	Crypto: crypto.Config{
		Secrets:       source,
		Password:      &file.Password,
		PasswordLimit: file.PasswordLimit,
	},
	Session:   file.Session,
	Token:     file.Token,
	RateLimit: file.RateLimit,
	Audit:     file.Audit,
	Router:    file.Router,
	JWT:       file.JWT,
	Outbound:  file.Outbound,
	Telemetry: tel,
})
```

`tel` is your `*telemetry.Telemetry`, which the secret source logs a failed read through. `config.Decode` refuses a key that the struct doesn't have, so `sections` holds these sections and no others.

```yaml
secrets:
  dir: /run/secrets/behemoth
session:
  expires_in: 24h
  capture_ip_and_agent: true
token:
  ttl_overrides:
    magic_link: 10m
rate_limit:
  timeout: 250ms
  rules:
    core.signin.address:
      limit: {max: 20, window: 1m}
router:
  base_url: https://auth.example.com
  trusted_origins: [https://app.example.com]
  carrier:
    cookie_same_site: strict
jwt:
  audiences:
    external: [https://api.example.com]
password_limit:
  max_concurrent: 4
```

`secrets` is required. Any other section that the file leaves out keeps every default. The sections have these keys:

| Struct | Keys | What they mean |
| --- | --- | --- |
| `secretsource.Config` | `dir`, `interval`, `env.secrets`, `env.current` | [The master secret](#the-master-secret) |
| `core.SessionConfig` | `expires_in`, `pending_expires_in`, `update_age`, `fresh_age`, `max_concurrent`, `evict_oldest_on_limit`, `unversioned_cache_ttl`, `versioned_cache_ttl`, `cache_failure_mode`, `cache_timeout`, `capture_ip_and_agent` | [Sessions](sessions.md#configuration) |
| `core.TokenConfig` | `ttl_overrides`, a map from a token kind to a duration | [Token lifetimes](#token-lifetimes) |
| `core.RateLimitConfig` | `failure_mode`, `timeout`, and `rules`, a map from a rule's name to `limit`, `disabled`, `failure_mode`, and `timeout` | [Change or turn off a rule](hooks.md#change-a-rule-by-its-name) |
| `map[string]core.ServiceConfig` | for each service, under its name: `key` and `permissions` | [Services that call](#services-that-call) |
| `core.AuditConfig` | `omit_ip_and_agent` | [Audit](telemetry.md#audit) |
| `httpapi.RouterConfig` | `base_path`, `base_url`, `trusted_origins`, `trusted_proxies`, `client_ip_header`, `request_id_header`, `carrier` | [Router settings](#router-settings) |
| `httpapi.TokenCarrierConfig`, under `carrier` | `delivery`, `cookie_name`, `cookie_domain`, `cookie_same_site`, `cookie_insecure` | [Sessions](sessions.md#configuration) |
| `crypto.JWTConfig` | `issuer`, `audiences`, `ttl`, `jwks_path` | [Session tokens](session-tokens.md#setup) |
| `crypto.Params` | `memory_kib`, `iterations`, `parallelism`, `salt_length`, `key_length` | [Passwords](emailpassword.md#set-the-strength-of-the-password-hashes) |
| `crypto.PasswordLimit` | `max_concurrent`, `max_wait` | [Bound the password hashes that run at once](emailpassword.md#bound-the-password-hashes-that-run-at-once) |
| `outbound.Options` | `timeout`, `follow_redirects`, `user_agent` | [Outbound calls](outbound.md#setup) |

Some values have a fixed set of names:

- `failure_mode` and `cache_failure_mode`: `fail_closed` or `fail_open`
- `delivery`: `cookie`, `header`, `body`, or `both`
- `cookie_same_site`: `lax`, `strict`, or `none`
- the keys of `audiences` and `ttl` in `crypto.JWTConfig`: `external`, for session tokens, or `internal`

`config.Decode` reads these names as text. `Boot` checks them, and returns a configuration error for one it doesn't know:

```text
Boot: TokenConfig.TTLOverrides names the kind "magic_lnk", which no plugin in use declares
Boot: JWTConfig.Audiences names the kind "externl"; the kinds are "internal" and "external"
Boot: SessionConfig.CacheFailureMode is "open"; use "fail_closed" or "fail_open"
```

`memory_kib` is in KiB, so 64 MiB is `65536`.

`RouterConfig.ErrorMapper` and `outbound.Options.Transport` have no key, since only code can set them.

### The master secret

The section of `secretsource.Config` says where the [master secret](secrets.md) is. Name a directory or two environment variables:

```yaml
secrets:
  dir: /run/secrets/behemoth
  interval: 1m
```

```yaml
secrets:
  env:
    secrets: BEHEMOTH_SECRETS
    current: BEHEMOTH_SECRET_CURRENT
```

- `dir`: the absolute path of a directory with one file per version and `current`, laid out as [Read a directory](secrets.md#read-a-directory) describes.
- `interval`: how often the directory is read again, 30 seconds by default. It goes with `dir` only.
- `env.secrets` and `env.current`: the names of the variables that hold the versions and the current version's number, in the form that [Read the environment](secrets.md#read-the-environment) describes.

`Config.Source` checks the section and returns the source. It reads nothing, so a program can check a file on a machine without the secrets. `engine.Boot` makes the first read, and stops when the directory or a variable is missing.

`Source` returns a configuration error when the section names no source or both, or when a path is relative or a name can't be a variable's. The error leaves the value out, since the secret could have been written there by mistake:

```text
secretsource.Config: it names no source: set Dir, or the two names in Env
secretsource.Config: Dir is not an absolute path
secretsource.Config: Env.Secrets is not a variable's name: it has a character other than an ASCII letter, a digit or an underscore
```

### Services that call

`BootConfig.Services` is a map from a service's name to its settings. Give your struct a field for it:

```go
Services map[string]core.ServiceConfig `config:"services"`
```

`key` names a file, a directory, or an environment variable, as a [client secret](#the-oauth-client-secret) does. Pass `config.With(secretsource.Decode)` to `config.Decode` so that it can read the key:

```yaml
services:
  support:
    key: {dir: /run/secrets/support}
    permissions: ["user:reset_two_factor"]
```

[Service keys](service-keys.md) covers the keys and the permissions.

### Router settings

The section of `httpapi.RouterConfig` has these keys:

- `base_path`: the path the routes are mounted under. The default is `/api/auth`.
- `base_url`: the origin a browser reaches Behemoth at, such as `https://auth.example.com`, without the base path. Set it in production: the [origin check](sessions.md#cross-site-requests) accepts requests from it.
- `trusted_origins`: the other origins that a redirect may go to and that may send requests which change something, such as your front end's. Each is a scheme, a host, and an optional port, and is matched exactly.
- `trusted_proxies`: the CIDR blocks of the proxies that may name the client's address, such as `10.0.0.0/8`. Without any, the address is the one that connected.
- `client_ip_header`: the header those proxies put the address in. The default is `X-Forwarded-For`. Behemoth takes the last address in it that doesn't belong to one of the `trusted_proxies`, without its port. A header with several lines counts as one list. If text stands there that is no address, such as `unknown`, Behemoth takes the address of the proxy that connected. All clients that arrive this way share their rate limits.
- `request_id_header`: the header that carries a [request's ID](telemetry.md#request-ids). The default is `X-Request-ID`.
- `carrier`: how the session token travels, and the session cookie. [Sessions](sessions.md#configuration) lists its keys.

### Token lifetimes

`ttl_overrides` replaces the lifetime that a plugin gives its tokens. Its keys are the token kinds of the plugins in the file:

- `password_reset`: the link of a [password reset](emailpassword.md)
- `magic_link`: a [magic link](magiclink.md)
- `email_verification`, `email_change`, and `email_change_revert`: the links of the [email verification](emailverification.md) plugin
- `oauth_state`: a started [OAuth](oauth.md) sign-in

`Boot` refuses a kind that no plugin in use declares. `password_reset` needs a `reset.link_url` in the `emailpassword` section, and the two kinds of an email change need a `change_link_url` in the `emailverification` section. Each plugin has an option for the same lifetime, such as `ttl` in the `magiclink` section, and the override takes precedence. A lifetime of `0s` means that the tokens never expire, and `Boot` refuses a negative one.

## Post mail and SMS messages

`messaging.MailPoster` and `messaging.SMSPoster` post each message to a URL, so a program needs no code to send mail or SMS. A section for each sets its `messaging.PostOptions`:

```yaml
mail:
  url: https://messages.example.com/mail
  secret:
    file: /run/secrets/messages-webhook-secret
sms:
  url: https://messages.example.com/sms
  secret:
    file: /run/secrets/messages-webhook-secret
  timeout: 10s
```

```go
// file.Mail is the mail section, as your YAML, TOML, or JSON library read it.
var opts messaging.PostOptions
if err := config.Decode(file.Mail, &opts, config.With(secretsource.Decode)); err != nil {
	return err
}
mail, err := messaging.NewMailPoster(opts, schema.NewPublicView(app.Schemas.All()), tel)
if err != nil {
	return err
}
if err := mail.CheckSecret(ctx); err != nil {
	return err
}
```

`app` is what `engine.Prepare` returned, and `tel` is the `*telemetry.Telemetry` you pass to `engine.Boot`. Pass `mail` to `engine.Boot` as `MailConfig.Sender`. `NewSMSPoster` takes the same options, for `SMSConfig.Sender`.

A section has these keys:

- `url`: where the messages go, an `https` URL, or `http` to a loopback address. Required.
- `secret`: where the signing secret is. A file names it as it names a [client secret](#the-oauth-client-secret): `file` or `dir` and an absolute path, or `env` and a variable's name. With `dir`, the sender signs under every version in the directory, so you can [rotate the secret](message-posting.md#rotate-the-signing-secret) on one side at a time. Required.
- `timeout`: a duration, how long one request may take. The default is 15 seconds.

`PostOptions.HTTPClient` has no key, since only code can set it. [Post messages to a URL](message-posting.md) covers the secret's form, the requests, and the service that receives them.

## Purge old rows

`engine.PurgeConfig` makes an instance remove expired sessions, tokens, and other old rows on a timer. A section of the file can set it:

```yaml
purge:
  interval: 1h
  keep_sessions: 720h
  keep_tokens: 168h
  keep_audit_events: 8760h
```

```go
// file.Purge is the purge section, as your YAML, TOML, or JSON library read it.
var purge engine.PurgeConfig
if err := config.Decode(file.Purge, &purge); err != nil {
	return err
}
```

Pass `purge` to `engine.Boot` as `BootConfig.Purge`. Without an `interval`, the instance purges nothing. A duration has no unit for days: 30 days are `720h`. [Purge on a timer](core-tables.md#purge-on-a-timer) has the defaults and what each key means.

## Check a file without a database

`BuildPlugins` and `engine.Prepare` need no database. To check a file before a deployment, call both. `BuildPlugins` checks the file. `Prepare` then checks the plugins together: it collects what they declare, such as tables, hook points, and rate-limit rules, and refuses a name that two plugins declare.

`database.Config.Validate` checks the database section without connecting: an adapter and a DSN source are named, and no pool setting is negative. Whether an opener has the adapter's name, and whether the DSN can be read, show only in `database.Open`.

`messaging.PostOptions.Validate` checks a mail or SMS section without a request: the URL is one a message may go to, a secret source is named, and the timeout is not negative. `engine.PurgeConfig.Validate` checks a purge section the same way. `core.SessionConfig`, `httpapi.TokenCarrierConfig`, `crypto.JWTConfig`, and `outbound.Options` have a `Validate` too. The names of rate-limit rules and token kinds are checked only by `Boot`, against what the plugins declare.

## Write a factory for your own plugin

`BuildPlugins` can build a plugin of your own from the same file. Give each exported field of its options a `config` tag with its key, and return a `core.PluginFactory`:

```go
type Options struct {
	URL     string        `config:"url"`
	Timeout time.Duration `config:"timeout"`
	// Sign has no key, since only code can set a function.
	Sign func(body []byte) []byte `config:"-"`
}

func Factory() core.PluginFactory {
	return core.PluginFactory{
		Name: "crm",
		Build: func(in core.FactoryInput) (core.Plugin, error) {
			var opts Options
			if err := in.Decode(&opts); err != nil {
				return nil, err
			}
			// Check opts here, so that a wrong option is reported
			// without a database.
			return New(opts), nil
		},
	}
}
```

A factory has these fields:

- `Name`: the section's name in the file. It is also the `PluginMeta.Name` of the plugin that `Build` returns, and `BuildPlugins` fails when the two differ.
- `Needs`: the plugins that `Build` gets through `in.Plugin`, already built, such as `"emailpassword"`.
- `Build`: builds the plugin. It reads the section with `in.Decode`, which follows the rules in [Values](#values) and names the key in its errors.

A tag holds the key, in lowercase letters, digits, and underscores, starting with a letter. A field that only code sets has the tag `config:"-"`. `in.Decode` fails on an exported field without a tag. `config.Keys` lists the keys of an options struct. A test can compare them with a saved list, to catch a renamed key before it breaks the files that set it.
