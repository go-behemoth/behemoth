# The service

Package `service` sets Behemoth up from one configuration file, without Go code of your own. `behemothd` is its program. It includes every Behemoth plugin, and the PostgreSQL and MySQL adapters.

**Experimental:** `behemothd` checks a configuration file. It can't run the service yet, and the file's keys can still change.

## Write the file

The file is one YAML document. JSON works too. This one runs email and password sign-in with magic links, on PostgreSQL:

```yaml
version: 1

secrets:
  dir: /run/secrets/behemoth

database:
  adapter: postgres
  dsn:
    file: /run/secrets/database-dsn

router:
  base_url: https://auth.example.com
  trusted_origins: [https://app.example.com]

mail:
  url: https://messages.example.com/mail
  secret:
    file: /run/secrets/messages-webhook-secret

plugins:
  emailpassword:
    min_password_length: 12
    reset:
      link_url: https://app.example.com/auth/reset
  magiclink:
    link_url: https://app.example.com/auth/magic
```

These keys are required:

- `version`: the version of the file's format, which is `1`
- `secrets`: where the master secret is
- `database.adapter` and `database.dsn`: which database, and where its connection string is
- `router.base_url`: the address that browsers reach the service at

Every other key keeps its default when you leave it out. The sections are:

| Section | What it sets |
| --- | --- |
| `secrets` | [The master secret](configuration-files.md#the-master-secret) |
| `database` | [The database and its connection pool](configuration-files.md#open-the-database). `adapter` is `postgres` or `mysql`. |
| `migration` | [How the database gets its tables](#choose-a-migration-path) |
| `router` | [Router settings](configuration-files.md#router-settings), and how the session token travels |
| `session`, `token`, `jwt`, `rate_limit`, `password`, `password_limit`, `audit`, `outbound` | [Boot's options](configuration-files.md#set-boots-options) |
| `purge` | [The removal of old rows](configuration-files.md#purge-old-rows). The service purges every hour unless you set `interval`, and `interval: 0s` turns the purges off. |
| `mail`, `sms` | [Where messages are posted](configuration-files.md#post-mail-and-sms-messages). A plugin that sends messages needs the section for them. |
| `plugins` | [A section for each plugin](configuration-files.md#write-the-file) that the service runs |

Two more keys sit at the top level:

- `allow_missing_secret_versions`: a list of the versions of the master secret that the service may start without. It sets `engine.BootConfig.AllowMissingSecretVersions`, which [The check at start](secrets.md#the-check-at-start) explains.
- `skip_secret_versions`: `true` leaves out the table that records the versions, and with it the check. It sets `engine.PrepareConfig.SkipSecretVersions`. A file can't set both keys.

Connection strings and secrets stay out of the file. A key such as `dsn` names a file, a directory, or an environment variable that holds the value, as it does for a [client secret](configuration-files.md#the-oauth-client-secret).

### Choose a migration path

`migration.path` has two values:

- `managed`, the default: Behemoth plans the migrations and applies them. Their history is in the database, and there are no migration files.
- `generate_only`: Behemoth writes each migration to `migration.folder` as a script and applies none. You run the scripts with a tool of your own. `folder` is required.

## Override a key with a variable

An environment variable can set any key of the file except `version`. Its name is `BEHEMOTH_CONFIG__` and the key's path in uppercase, with two underscores between the parts:

```bash
BEHEMOTH_CONFIG__DATABASE__ADAPTER=mysql
BEHEMOTH_CONFIG__ROUTER__TRUSTED_ORIGINS='[https://app.example.com, https://admin.example.com]'
BEHEMOTH_CONFIG__PLUGINS__MAGICLINK__TTL=10m
```

These rules apply:

- The value is YAML, so it can be a list or a map. It replaces the file's value whole.
- An empty value is an empty key: an option keeps its default, and `BEHEMOTH_CONFIG__PLUGINS__TWOFACTOR=` turns the `twofactor` plugin on.
- A variable for an option of a plugin needs the plugin's section, in the file or in another variable.
- When one variable sets a section and another sets a key in it, the key's variable wins.
- A key whose name has a character other than a letter, a digit, or an underscore, such as the rate-limit rule `core.signin.address`, has no variable of its own. Set the map that holds it, here `rate_limit.rules`.

## Check the file

`behemothd config validate` reads the file and the variables, and checks them without a database and without the secrets. Run it before a deployment, for example in CI:

```bash
behemothd config validate -config config.yaml
```

Without `-config`, it reads `/etc/behemoth/config.yaml`. When the file has no problem, it lists the plugins and what it left unchecked:

```text
config.yaml: no problem found. Plugins: emailpassword, magiclink.
Not checked: the secrets, the database, and what the service checks when it starts, such as whether a plugin has the mail sender it needs.
```

Otherwise it prints every problem it finds, one per line. Each line starts with the file or the variable to correct, and then names the key:

```text
BEHEMOTH_CONFIG__DATABASE__ADAPTER: database.adapter: no database is named "oracle" (known: mysql, postgres)
config.yaml: session: SessionConfig.FreshAge is negative: -1s
config.yaml: plugins.magiclink.ttl: want a duration such as "15m" or "72h", got 5
```

Some messages use the name of the Go field, as the second line does: `SessionConfig.FreshAge` is the key `fresh_age` in the `session` section.

Some problems show only after others are fixed:

- The sections are checked once the file is valid YAML, its version is right, and every key and value in it can be read.
- The token kinds in `token.ttl_overrides` and the rule names in `rate_limit.rules` are checked once the plugins have no problem, since the plugins declare them.

A file without a problem can still be refused when the service starts, which also checks these points:

- whether the secrets and the database can be read
- whether a plugin that sends mail or SMS has the `mail` or `sms` section it needs
- whether the session cookie's settings fit `router.base_url`: an `http` address needs `router.carrier.cookie_insecure`, and an `https` address refuses it

The exit code is 0 when there is no problem, 1 when there is one, and 2 for an unknown command or flag.

## Add a plugin or a database of your own

`service.Main` is the whole program. It takes the plugins and the databases that a file can name, so a program of your own can add to the lists:

```go
package main

import (
	"github.com/go-behemoth/behemoth/service"

	"example.com/myservice/webhooks"
)

func main() {
	factories := append(service.Factories(), webhooks.Factory())
	service.Main(factories, service.Openers())
}
```

`webhooks.Factory` returns the `core.PluginFactory` of your plugin. [Write a factory for your own plugin](configuration-files.md#write-a-factory-for-your-own-plugin) shows how to write one. A plugin of your own can't have the name `app`, which Behemoth keeps for the application.

To set an option that only code can set, replace the plugin's entry in the list with a factory that sets it. [Options a file can't set](configuration-files.md#options-a-file-cant-set) lists these options.
