# Configuration files

`engine.BuildPlugins` builds Behemoth's plugins from a configuration file. Your program reads the file with a YAML, TOML, or JSON library and passes the plugins' sections to `BuildPlugins`. It reads each section into its plugin's options, checks them, and returns the plugins for `engine.Prepare`.

`BuildPlugins` needs no database, so it reports a mistake in the file before your program connects to anything.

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

- A section's name is its plugin's name: `emailpassword`, `username`, `phonenumber`, `magiclink`, `emailverification`, `oauth`, or `twofactor`.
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

Under `client_secret`, the file says where the secret is: in a file, with the key `file` and the file's absolute path, or in an environment variable, with the key `env` and the variable's name. A name holds only ASCII letters, digits, and underscores, and doesn't start with a digit.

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

The file and the variable hold the secret and nothing else. One newline at the end of the file is removed. The file's mode must not let other users read it: set `0400`, or `0440` with a group the process is in. Windows has no such mode, and the check is skipped there. [One secret: `File` and `Variable`](secrets.md#one-secret-file-and-variable) covers the two sources these keys give.

The plugin reads the secret when it starts, and again for each request to the provider's token or revocation endpoint, so a new secret in the file takes effect without a restart. A missing file, a file that other users can read, and an unset variable stop `engine.Boot` with an error that names them:

```text
plugin "oauth" Init failed: oauth.Init: Options.Providers[1].ClientSecret: client secret: secretsource.Variable: GITHUB_CLIENT_SECRET is not set
```

`BuildPlugins` refuses any other value under `client_secret`: a string, such as the secret itself written into the file, a relative path under `file`, and a name with any other character under `env`. These checks catch most secrets written in the wrong place, and the errors don't show the value:

```text
BuildPlugins: oauth.providers[0].client_secret: want {file: <path>} or {env: <variable>}, got a string
BuildPlugins: oauth.providers[0].client_secret: want a variable's name under env, got a string with a character other than an ASCII letter, a digit or an underscore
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
- An option that can't work, such as a `link_url` that isn't an absolute URL. The plugin's `Options.Validate` finds it, and names the option's Go field, such as `Options.LinkURL`. The options table on the plugin's page gives the field's key. `Boot` runs the same check on a plugin built with `New`.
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

## Check a file without a database

`BuildPlugins` and `engine.Prepare` need no database. To check a file before a deployment, call both. `BuildPlugins` checks the file. `Prepare` then checks the plugins together: it collects what they declare, such as tables, hook points, and rate-limit rules, and refuses a name that two plugins declare.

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
		Name: "webhooks",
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
