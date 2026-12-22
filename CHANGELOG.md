# Changelog

All notable changes to Behemoth are listed here. Each release has one section, and the section at the top, "Unreleased", collects the changes that are not released yet.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/). Under each version, changes are grouped as Added, Changed, Deprecated, Removed, Fixed, and Security. A version heading has the form `## [0.2.0] - 2026-11-01`.

## Versioning policy

Behemoth uses [semantic versioning](https://semver.org/) with the `v` prefix that Go modules require, such as `v0.2.0`.

### Before v1.0.0

- A `v0.x` release can change the API between minor versions. For example, `v0.3.0` can remove or rename something that exists in `v0.2.0`.
- Each such change is listed in this file under "Changed" or "Removed", so that you can read it before you upgrade.
- A patch release, such as `v0.2.1`, fixes bugs and doesn't change the API.
- Pin the version in your `go.mod` and read this file before you raise it.

### From v1.0.0

`v1.0.0` starts the compatibility promise. From then on, a change that breaks the API needs a new major version.

### Modules and lockstep versions

Behemoth is one repository with several Go modules. These modules are published, and each has its own `go get` path:

| Module | Path |
| --- | --- |
| Core | `github.com/go-behemoth/behemoth` |
| Storage adapters | `github.com/go-behemoth/behemoth/storage/adapters/NAME` |
| Router adapters | `github.com/go-behemoth/behemoth/plugins/adapters/NAME` |
| Telemetry adapters | `github.com/go-behemoth/behemoth/telemetry/adapters/NAME` |
| Service | `github.com/go-behemoth/behemoth/service` |

NAME is the adapter's directory name, such as `postgres`, `gin`, or `otel`.

Every release gives all published modules the same version. If you use the `postgres` storage adapter at `v0.2.0`, the matching core module is also `v0.2.0`. An adapter that has no change in a release still gets the new version number. Use one version for every Behemoth module in your `go.mod`.

The `tests/` and `examples/` modules in the repository are not published. They have no versions, and you can't install them.

### Tags

Releases are tagged on the `dev` branch until `v1.0.0`, and on `main` after it. Go resolves a tag on any branch, so you don't need to select a branch to install a version.

A tag names a version of one module:

- The core module is tagged `v0.2.0`.
- Every other module is tagged with its directory in front of the version, such as `storage/adapters/postgres/v0.2.0`.

Tags are never moved or deleted after they are pushed.

## Unreleased

### Added

- The `service` module, and its program `behemothd`, for running Behemoth from one configuration file instead of Go code. It is experimental. `behemothd config validate` checks a file without a database and without the secrets, and prints every problem it finds. With `-database`, it also checks whether the service can start with the file's secrets and database, and writes nothing. See [The service](docs/api/service.md).
  - `service.Config` is the file. Its sections are the settings of `engine.PrepareConfig` and `engine.BootConfig` that a file can hold, the database, the mail and SMS senders, and the plugins.
  - An environment variable overrides a key of the file, such as `BEHEMOTH_CONFIG__DATABASE__ADAPTER`.
  - `behemothd migrate` shows the next migration of the file's database, and applies it with `-confirm`. `behemothd generate` writes it to a folder instead, for a file whose `migration.path` is `generate_only`. Both need the database's connection string and no other secret. `migration.leave` in the file lists the questions that every run settles without losing data.
  - `behemothd secret generate` prints a new master secret, and with `-webhook` a secret for the mail and SMS senders.
  - `behemothd serve` runs the service, and writes its log to standard output as JSON lines. The `server` section sets its address, its timeouts, and `shutdown_timeout`. On `SIGTERM`, the service finishes the requests in progress and sends the queued messages before it closes the database.
  - `log.level` sets the lowest level of the lines in the log of `behemothd serve`: `debug`, `info` (the default), `warn`, or `error`.
  - `behemothd serve` sends its traces and metrics over OTLP, `http/protobuf` or `grpc`, when the standard variables of OpenTelemetry ask for them, such as `OTEL_EXPORTER_OTLP_ENDPOINT`. The metrics include those of the Go runtime. A log line written in a span has `trace_id` and `span_id`. `behemothd config validate` reports a variable whose value the service can't use.
  - `service/Dockerfile` builds the image of `behemothd`: a static binary on a distroless base, run as user 65532, with `serve` as its default command. The image isn't published yet. CI builds it, and runs it on PostgreSQL and MySQL.
  - `examples/service` runs the image with PostgreSQL under Docker Compose, from a configuration file and secrets in files, with no Go code. It also has manifests for Kubernetes: the migration as a Job that runs before the rollout, a Deployment with its probes, and the file as a ConfigMap that rolls the pods when it changes.
  - `examples/custom-service` builds `behemothd` with a plugin that the image doesn't ship, `emaildomains`, which lets users sign up only with an email address at the domains that its section of the file lists. Copy it to build the service with a plugin of your own.
  - `behemothd serve` continues the trace of a request's `traceparent` header (W3C Trace Context). The request's span is a child of the caller's span, and the log lines of the request carry the caller's trace ID also when the service sends no traces.
  - `behemothd serve` answers `GET /healthz` and `GET /readyz` for a platform's probes. `/readyz` answers 503 while the service can't read its database, and from the start of a stop. `server.shutdown_delay` keeps the service taking requests for a while after `SIGTERM`, so that the load balancers in front stop sending them first.
  - `server.max_body_bytes`, 1 MiB by default, limits a request's body. A request whose `Content-Length` is over it gets `413` with the code `request_too_large`, and a body sent in chunks is cut off at it.
  - `behemothd serve` answers CORS for the origins in `router.trusted_origins`, the ones the origin check trusts. A preflight from one of them gets `204`, and the answers to it expose `Set-Auth-Token`, `Retry-After` and the request ID header, and allow credentials under the `cookie` and `both` deliveries. A preflight from another origin gets `403` with `untrusted_origin`.
  - `server.tls` serves TLS 1.2 and later, and HTTP/2, with a certificate and its key from two files, `cert_file` and `key_file`. The service reads them again every `interval`, 30 seconds by default, and serves a new pair without a restart. A new pair that can't be used leaves the served one in place. The key file is refused when other users can read it, as a file of the master secret is.
  - `behemothd serve` reads its container's memory limit from cgroup v2. When the file leaves `password_limit.max_concurrent` out, the running password hashes hold at most half of the limit, and when `GOMEMLIMIT` isn't set, Go's memory limit is 90% of the container's.
  - `service.Main` is the program, for a build with plugins or databases of your own. `service.Factories` and `service.Openers` list the ones that `behemothd` has.
- `migration.MigrationConfig.NoFolder`, for a deployment where nobody can generate and commit migration files. `migration.Migrate` and `behemoth migrate` then plan the next migration and apply it in one run, and keep the history in the database alone. On PostgreSQL and MySQL, several runs can start at once. It is experimental, and needs `migration.PathManaged`. See [Migrate without a migrations folder](docs/api/cli.md#migrate-without-a-migrations-folder).
  - `migration.RunOptions.Answers` answers the questions of one run, and `behemoth migrate` takes them with `-answer`. `RunOptions.Leave` lists the questions that every run settles without losing data.
  - `migration.RunResult` has these fields, which `behemoth migrate` prints:
    - `Script`: the SQL of the migration
    - `Questions`: the questions that stopped the run
    - `Undeclared`: the columns that stay although nothing declares them anymore
    - `Left`: the columns that differ from their declaration because an answer or `RunOptions.Leave` left them as they are
  - `migration.MigrationWaiter`, an optional interface of a schema driver, waits for a migration that another process is applying. The PostgreSQL, MySQL, and SQL Server drivers implement it.
- `migration.MissingTables`, which lists the declared tables and columns that a database lacks. Call it before `engine.Boot`, so that an application doesn't start on a database that still needs a migration. It changes nothing, and works on both migration paths. See [Check the database before your application starts](docs/api/cli.md#check-the-database-before-your-application-starts).
- `secretsource.Config`, a section of a configuration file that names the master secret's source: a directory (`dir`, with an optional `interval`), or two environment variables (`env.secrets` and `env.current`). Its `Source` method returns the source for `crypto.Config.Secrets`. See [The master secret](docs/api/configuration-files.md#the-master-secret).
- `secretsource.Decode` takes `{dir: <path>}`, a directory with versions, for a secret such as an OAuth `client_secret`, a `dsn`, or the signing secret of posted messages. The senders of posted messages sign under every version in the directory, so a configuration file can now set up a rotation in which the sender and the receiver change secrets at different times.
- A configuration file can hold the settings of `BootConfig`. `core.SessionConfig`, `core.TokenConfig`, `core.RateLimitConfig`, `core.AuditConfig`, `httpapi.RouterConfig`, `crypto.JWTConfig`, `crypto.Params`, `crypto.PasswordLimit`, and `outbound.Options` have `config` tags, so `config.Decode` fills each from a section. See [Set Boot's options](docs/api/configuration-files.md#set-boots-options).
- `BootConfig.Purge`, which makes an instance remove old rows on a timer until `Instance.Close`. `engine.PurgeConfig` sets the interval and how long ended sessions, ended tokens, and audit events are kept, and can be a section of a configuration file. Without an interval, nothing changes: the application calls `Store.Purge`. The `behemoth booted` log line has a new field, `purge_interval`. See [Purge on a timer](docs/api/core-tables.md#purge-on-a-timer).
- `errs.IsDeadlock`, which reports whether the database ended a statement to break a deadlock, and `errs.NewDeadlock` for an adapter of your own. The PostgreSQL, MySQL, SQL Server, GORM, and Bun adapters report a deadlock this way. A client still gets the code `database_error`. `adapters.Deadlock` and `adapters.SentinelDeadlock` classify one in an adapter.
- `messaging.MailPoster` and `messaging.SMSPoster`, a `core.MailSender` and a `core.SMSSender` that need no code of yours. They post each message as JSON to a URL, where a service of yours writes and delivers it. The requests are signed in the Standard Webhooks format, so a receiver in another language can check them with that project's libraries. `messaging.PostOptions` can be a section of a configuration file, with the keys `url`, `secret`, and `timeout`. See [Post messages to a URL](docs/api/message-posting.md).
- `webhook`, a package that signs requests in the Standard Webhooks format and checks them. `webhook.Poster` posts a signed JSON body, under every version its secret source holds. `webhook.Verify` checks a request in a receiver written in Go.
- `behemoth secret generate -webhook`, which prints a secret that signs webhooks: `whsec_` and 32 random bytes in base64.
- `storage/database`, a package that opens a database chosen by name. `database.Open` takes a `database.Config`, which `config.Decode` reads from a section of a configuration file, and a list of `database.Opener` values. It reads the DSN once from a secret source, such as a mounted file, and opens the database with the opener the section's `adapter` key names. It returns the adapter for `engine.Boot`, a migration backend on the same connection pool, and a `Close` for the pool. `database.Pool` holds the pool's settings. No error of `database.Open` shows the DSN or its password. See [Open the database](docs/api/configuration-files.md#open-the-database).
- `postgres.Opener` and `mysql.Opener`, the openers of the PostgreSQL and MySQL modules, named `postgres` and `mysql`. Each takes the name of the `database/sql` driver it connects with, such as `pgx`. The postgres and mysql modules now require `github.com/golang-jwt/jwt/v5`, `golang.org/x/crypto`, `golang.org/x/sync`, and `golang.org/x/sys` indirectly, through `storage/database`.
- The README has a quick start that you can run from an empty directory to a first sign-up and sign-in against PostgreSQL. `examples/quickstart` holds the same code, and a test fails when the README's code differs from it.
- The [Hooks](docs/api/hooks.md#choose-what-happens-when-counting-fails) page documents what happens to a request when the storage of a rate limit can't count an attempt, or takes too long, and how to choose it for each rule.
- The [Callers](docs/api/callers.md) page lists the permissions of the two-factor plugin: `two_factor:read`, `two_factor:manage`, and `user:reset_two_factor`.
- `errs.CodeJWTTooLarge` (`token_too_large`). `crypto.VerifyJWT` and `JWTProvider.Verify` refuse a token over 64 KiB, or with a header over 8 KiB, with it, before any of the token is decoded.
- `errs.CodeUnknownKeyVersion`, the code of the error the key manager returns for a key version it does not hold. A `crypto.KeyManager` of your own returns it too, so that an internal JWT naming such a version is a refused token.
- `crypto.DefaultKeyManager.Watch` and `crypto.Services.Watch` follow a `WatchableSecretSource` until their context is done, and apply each new secret it reports. `Watchable`, on both, reports whether there is such a source to follow. `engine.Boot` starts the watch only then, and runs it until `engine.Instance.Close`. Its `behemoth booted` line has a `secret_watch` field that says whether it did. The field replaces the Info line `secret source does not support hot rotation; rotation requires a restart`.
- `engine.Instance`, the result of `engine.Boot`. Its `Auth` field holds the `AuthContext`, and its `Close` method stops what `Boot` started: it ends the secret watch, stops the mail and SMS queues from taking messages, and waits for the messages still queued. Its error names each part that did not finish, and no part that had nothing left to do, even when the context has already ended. See [Shut down](docs/api/routers.md#shut-down).
- `RateLimitConfig.Timeout`: how long a rate-limit check waits for its count before the rule's failure mode applies. Zero means `core.DefaultRateLimitTimeout`, 500 ms, and a negative timeout fails `engine.Boot`. The check stops waiting at the timeout even when the counter storage ignores its context, as a go-redis client does unless `ContextTimeoutEnabled` is set.
- `RateLimitConfig.Rules`, which changes a rule by its name with a `core.RuleConfig`: its limit, whether it is off, and a failure mode and a timeout of its own.
- `errs.CodeRequestTooLarge`, the code `request_too_large` of a `413` for a request body over a size limit. `behemothd serve` answers with it. The library sets no limit of its own.
- `errs.NewServerBusy`, the unavailable error with code `server_busy`. The password hasher and the rate limiter refuse with it, so both refusals have the same message.
- Two results of the `behemoth.ratelimit.checks` metric: `timeout`, for a count that took longer than the rule's timeout, and `canceled`, for a check whose caller's context ended first. A canceled check returns the context's error and applies no failure mode.
- `engine.Boot` logs a warning while `RateLimitConfig.Timeout` is not set, and another that names the rules that are turned off or fail open.
- `engine.Boot` logs a warning while `RouterConfig.Carrier.CookieInsecure` is set, at each start that serves routes under a cookie delivery. Without `Secure`, the session cookie travels over plain HTTP, where anyone on the network path can read it.
- `engine.Boot` logs a warning that lists the `http` origins in `RouterConfig.TrustedOrigins` while `RouterConfig.BaseURL` is `https`, at each start that serves routes under a cookie delivery. It leaves out `localhost` and the loopback addresses. Anyone on the network path can change a page served over plain HTTP, and the origin check accepts the changed page's requests.
- `config.Decode`, which fills an options struct from one section of a configuration file, as a YAML, TOML, or JSON library reads it. It sets each field from the key in the field's `config` tag and reads a duration written as `15m` or `72h`. It reports each wrong value and unknown key as a `*config.Error` with its path, such as `magiclink.ttl`. The package also has:
  - `config.Keys`, which lists the keys that a struct takes
  - `config.Prefix`, an option of `Decode` that sets the path written in front of each key in an error
  - `config.With`, an option of `Decode` that fills each field of an interface type, such as `crypto.SecretSource`, with the value that a function of the program returns
- `config` tags on the options of each Behemoth plugin, on `emailpassword.ResetOptions` and `oauth.ProviderConfig`, and on `core.Limit`. Each tag is the key a configuration file sets the option with, such as `link_url`, or `request_limit` with `max` and `window` below it. `ValidatePassword`, `ValidateEmail`, `CustomProviders`, and `HTTPClient` have no key, since only code can set them. `ProviderConfig.ClientSecret` has the key `client_secret`. A file can set it only when `config.Decode` gets a `config.With` option for `crypto.SecretSource`, such as `config.With(secretsource.Decode)` passed to `engine.BuildPlugins`.
- `Options.Validate` on each Behemoth plugin: `emailpassword`, `username`, `phonenumber`, `magiclink`, `emailverification`, `oauth`, and `twofactor`. It checks the options on their own, reading a zero option as its default, and returns the configuration error that `Init` returns for them. It needs no `AuthContext`, so a program can check options read from a file before it opens a database. A limit option, such as `magiclink.Options.RequestLimit`, needs both `Max` and `Window` above zero, or neither for the default.
- `core.PluginFactory`, `core.FactoryInput`, and a `Factory` function in each Behemoth plugin. A factory builds its plugin from the plugin's section of a configuration file. Its `Build` decodes the section into the plugin's options, passes them to the functions given to `Factory`, checks them with `Options.Validate`, and calls `New`. Those functions set options in code, such as `ValidatePassword` and `ValidateEmail`, and override the file. The factories of `username` and `phonenumber` name `emailpassword` in `Needs` and get that plugin by name.
- `engine.BuildPlugins`, which builds the plugins that a configuration file names, each with its factory, and returns them for `engine.Prepare`. It needs no database, and builds each plugin after the plugins it needs. It reports every problem with the file in one error, and each problem is a configuration error:
  - a section that no factory builds, with the list of plugins that the factories build
  - a plugin that needs a plugin the file has no section for
  - each error of a factory's `Build`, such as a wrong key, a bad duration, or an option that `Validate` refuses

  A mistake in the list of factories, such as two factories with one name, fails before any plugin is built.
- The [Configuration files](docs/api/configuration-files.md) page shows how to build the plugins from a YAML, TOML, or JSON file. The options tables on the plugin pages give the file key of each option.
- `SessionConfig.CacheFailureMode` says what a revoke does when it can't write the session cache. `core.FailClosed`, the default, returns an unavailable error with the code `server_busy` after it revokes the rows. `core.FailOpen` succeeds, and `engine.Boot` logs a warning at each start while it is set with a key-value storage. See [When the session cache is down](docs/api/sessions.md#when-the-session-cache-is-down).
- Package `secretsource`, with secret sources that read what a platform mounts or sets:
  - `Dir` reads a directory with one file per version, named by its number, and a file named `current` that holds the current version's number, as Kubernetes mounts a Secret. Its `Watch` loads the directory again every `Interval`, 30 seconds by default, so a key manager over it picks up a rotation without a restart.
  - `Env` reads the versions from one environment variable, as `1:<hex>,2:<hex>`, and the current version from another.
  - `File` and `Variable` each hold one secret, as version 1, such as an OAuth client secret.
  - `Decode`, for `config.With`, reads a key such as an OAuth provider's `client_secret` from a configuration file. `{file: <path>}` gives a `File`, and `{env: <variable>}` a `Variable`. With `config.With(secretsource.Decode)` passed to `engine.BuildPlugins`, a file can configure Google and GitHub. See [The OAuth client secret](docs/api/configuration-files.md#the-oauth-client-secret).

  `Dir` and `File` refuse a file that other users can read. An error of a source names the file or the variable, and never holds any part of a secret. `Decode` refuses a string, which could be the secret itself written into the file. It also refuses a relative path under `file`, and a name under `env` that starts with a digit or holds a character other than an ASCII letter, a digit, or an underscore, which catches most secrets written there by mistake. Its errors show no value from the file.
- `behemoth secret generate`, which prints a new master secret: 32 random bytes as 64 hex characters, for a version's file of `secretsource.Dir` or an entry of `secretsource.Env`. The launcher runs it in any directory, without the Go toolchain or your setup. `cli.Run` and `cli.Main` run it without calling the application's two functions, which may be nil. See [`secret generate`](docs/api/cli.md#secret-generate).
- The [Secrets](docs/api/secrets.md) page shows how to choose a source for the master secret, mount it on Kubernetes or Docker Compose, and rotate it, why every version stays in the source until it is retired, how to retire a version after a rotation or when it is compromised, and what `Instance.Reseal`, `VersionUsage`, and `RetireVersion` do.
- [Keep secrets in a plugin](docs/api/plugin-secrets.md) shows a plugin author how to seal a value or hash it with a key, and how to implement `core.SealedValuesPlugin` and `core.HashedValuesPlugin` so that the values move or are dropped when a version of the master secret retires.
- `SessionConfig.VersionedCacheTTL`, five minutes by default (`core.DefaultVersionedCacheTTL`): how long a session that is not revoked stays in a session cache whose storage implements `core.VersionedCache`, such as the Redis adapter.
- A sign-in with `emailpassword` stores a new hash of the password when the stored one was made under another version of the master secret, or with weaker `crypto.Params` than the current ones. After a rotation, the hashes of users who sign in move to the new version. The password is the same, so no session ends and no notice is sent. If the new hash can't be stored, the sign-in still succeeds and logs a warning. See [Stored hashes move at sign-in](docs/api/emailpassword.md#stored-hashes-move-at-sign-in).
- `Store.ReplacePasswordHash`, which replaces the password hash of an account while the account still holds the old one. It fires no data hooks and leaves `updated_at` as it is.
- `Store.ResealColumn`, which moves the values of a sealed column from one version of the master secret to the current one, and `Store.Reseal`, which does it for the OAuth tokens of the accounts. They take `store.ResealOptions` and return a `store.ResealReport`: the values moved, those another write replaced during the run, those that didn't open, and those still under the version. Running one again, or in two processes at once, is safe. Nothing in Behemoth calls them yet: they are the first part of retiring a version.
- `core.SealedValuesPlugin`, for a plugin that seals values with `Store.Seal`: `SealPurposes` lists the purposes it seals, and `Reseal` moves its values to the current version of the master secret. The two-factor plugin implements it for its TOTP secrets, and the OAuth plugin lists the purpose of its PKCE verifiers.
- `core.HashedValuesPlugin`, for a plugin that keeps hashes made with the key of a version: `CountHashed` counts them, and `DropHashed` removes them. The two-factor plugin implements it for the recovery codes that aren't used, and the email and password plugin for the password hashes, which it drops with their credential accounts.
- `store.WithSealPurposes` and `store.OwnSealPurposes`, `store.VersionCount`, and `Store.CountCredentialAccountsWithHash` and `Store.DeleteCredentialAccountsWithHash`.
- `crypto.KeyVersionMarker`, which `crypto.Argon2idHasher` implements: `KeyVersionMark` returns the text that names a key version in a hash.
- `crypto.KeyManager.OnRotation`, which `crypto.DefaultKeyManager` implements: it registers a function the key manager calls after each rotation it applies, with the versions the rotation added and the current version.
- A core table, `secret_versions` (`models.SecretVersion`), which records each version of the master secret the application held, and when it retired. `engine.CoreDeclareSecretVersions` declares it, and `PrepareConfig.SkipSecretVersions` leaves it out of the schema. `Store.RecordSecretVersions`, `ListSecretVersions`, `MarkSecretVersionRetired`, and `ClearSecretVersionRetired` read and write it. `engine.Boot` records the versions its key manager holds at every start and after each rotation, and removes the retired mark of the current version, with a Warn line.
- `adapters.MissingTable`, which tells a missing table from a driver's error without knowing the driver, for adapters in their own modules.
- `Store.CountKeyVersionRows`, which counts the sessions, tokens, and one-time codes made under a version of the master secret that can still be used, with the latest expiry among them and the number of tokens that have no expiry (`store.KeyVersionRows`). `Store.ListSessionIDsWithKeyVersion` lists those sessions by page, and `Store.DeleteTokensWithKeyVersion` and `Store.DeleteVerificationCodesWithKeyVersion` delete those tokens and codes. Nothing in Behemoth calls them yet: they are part of retiring a version.
- `Instance.Reseal`, which moves the values sealed under a version of the master secret to the current one: the store's provider tokens, then the values of each plugin that implements `core.SealedValuesPlugin`, such as the two-factor plugin's TOTP secrets. It returns the sum of their reports, refuses the current version and one the key manager doesn't hold, stops at the first owner's error, and records the audit event `crypto.secret.resealed` (`telemetry.AuditSecretResealed`), except for a dry run. Running it again is safe.
- `Instance.VersionUsage`, which counts what depends on a version of the master secret (`engine.VersionUsage`): the values sealed under it by each owner, the hashes made under it by each plugin that implements `core.HashedValuesPlugin`, and the sessions, tokens, and one-time codes made under it that can still be used. It changes nothing.
- `Instance.RetireVersion`, which retires a version of the master secret once no value is sealed under it. With `RetireOptions.Drop` it first drops what can't move: it ends the version's sessions through the session manager, deletes its tokens and one-time codes, and runs each `core.HashedValuesPlugin`'s `DropHashed`. Without it, it refuses while any of them is left. It then marks the version retired in `secret_versions`, and records the audit event `crypto.secret.retired` (`telemetry.AuditSecretRetired`).
- `Instance.Ready`, which reports whether the instance can serve requests: whether the database answers, and the key-value storage when `Boot` was given one. It returns `engine.ErrInstanceClosed` from the start of `Close`. Wire it to a readiness route of your own: see [Check readiness](docs/api/routers.md#check-readiness).
- `engine.BootConfig.AllowMissingSecretVersions`, which lists versions of the master secret that `Boot` may start without although `secret_versions` records them and they aren't retired, such as a version whose secret is lost. `Boot` logs a warning at every start while the list isn't empty. See [The check at start](docs/api/secrets.md#the-check-at-start).
- `engine.BootConfig.CheckOnly`, which makes `Boot` run every check of a start and write nothing to the database. It records no version of the master secret, and starts neither the secret watch nor the purges. Use it in a command that tells whether your application can start. See [The check at start](docs/api/secrets.md#the-check-at-start).

### Changed

- The tracer of the OpenTelemetry adapter (`behemothotel.NewTracer`) starts `behemoth.request` as a server span when no span of your process encloses it, such as without tracing middleware, or under a caller's trace that middleware only read from the headers. It was internal, as every other span of Behemoth still is, and stays so under your middleware's span.
- `Boot` returns a configuration error for a token kind in `TokenConfig.TTLOverrides` that no plugin in use declares, and for a negative lifetime. An unknown kind used to be ignored, and a negative lifetime gave tokens that never expired. It also refuses a kind other than `internal` and `external` in `JWTConfig.Audiences` and `JWTConfig.TTL`, which used to be ignored.
- A plugin's `Init` calls its `Options.Validate` first, so it reports a wrong option before a missing service, such as a mail sender. The message of such an error now starts with the plugin's name and `Options.Validate`, as in `magiclink.Options.Validate`. The rest of its text is the same.
- The [OAuth plugin](docs/api/oauth.md) is no longer experimental. Sign-in, linking and unlinking provider accounts, listing them, and stored provider tokens with refresh and revocation are all built. As in the rest of Behemoth, its API can change until `v1.0.0`.
- `VerifyOptions.Leeway` over five minutes is a configuration error.
- `VerifyJWT` and `JWTProvider.Verify` check the signature before they decode the claims. A token whose signature does not match is refused with `invalid_signature`, also when its claims are not a JSON object, which was `malformed_token`.
- A header without `alg`, or with an `alg` or a `kid` that is not a string, is refused with `malformed_token`. A missing `alg` was `algorithm_mismatch`, and a `kid` that was not a string was read as no `kid`.
- An internal JWT whose `kid` is not its key version as Behemoth writes it, such as `01`, `+1`, or a word, is refused with `unknown_signing_key`. A `kid` that was not a number was `malformed_token`, and `01` or `+1` was read as version 1.
- `crypto.WatchableSecretSource.Watch` blocks until its context is done, and then returns nil. It calls `onUpdate` one call at a time, and never after it returns. It used to start a goroutine and return at once. A source of your own that still does that keeps working, but nothing can wait for its goroutine to end. `crypto.PollingWatcher.Watch` now blocks the same way.
- `crypto.New` and `crypto.NewDefaultKeyManager` load the secrets once and start no watch. They used to start it, bound to the context they were given. A key manager you build yourself follows its source only while its `Watch` runs.
- When the first load of the secrets fails, the error of `crypto.New` and `crypto.NewDefaultKeyManager` ends with the source's own error, such as the file that could not be read. It used to say only `initial secret load failed`.
- `crypto.NewPollingWatcher` takes a `*telemetry.Telemetry`, and `PollingWatcher.Watch` logs each load that fails at Warn, with its error. It used to skip a failed load without a line, so a source that stayed unreachable stopped every rotation and nothing said so. Pass nil to log nothing, as before.
- `engine.Boot` returns an `*engine.Instance` instead of the `*core.AuthContext`. Use its `Auth` field where you used the `AuthContext`. When your application stops, call its `Close` method after your HTTP server has stopped, and before you flush your telemetry and close your database. `Close` closes the mail and SMS queues, and replaces your calls to `Mailer.Close` and `SMS.Close`.
- `core.Mailer` and `core.SMS` no longer have a `Close` method, so the `AuthContext` that every plugin gets no longer offers a way to stop the queues that all plugins send through. `engine.Instance.Close` closes them.
- The context you give `engine.Boot` bounds `Boot` alone: the database checks and the first load of the secrets. The secret watch keeps the context's values, and runs until `Instance.Close`. It used to run until the context ended, so a `Boot` given a context with a timeout stopped following the secret source when the timeout passed.
- A rate-limit rule fails closed by default. When the storage of its counter fails, or takes longer than the timeout, the request is refused with `503`, the code `server_busy`, and `Retry-After: 1`. Such a request used to go through. Set `RateLimitConfig.FailureMode` to `core.FailOpen` to keep that. A deployment with neither Redis nor the `rate_limits` table can't count, so it now refuses every request a rule covers, such as each sign-in and sign-up.
- `core.FailClosed` refuses with an unavailable error of code `server_busy`, which a route answers with `503`. It used to refuse with `rate_limited` and `429`, the answer for a client over its limit, and the flow's failed point fired, so an outage of the counter storage was audited as failed sign-ins. The new refusal fires no failed point.
- `RateLimitConfig.Rules` replaces `Limits` and `Disabled`. Write `Limits: map[string]core.Limit{name: limit}` as `Rules: map[string]core.RuleConfig{name: {Limit: limit}}`, and a name in `Disabled` as `name: {Disabled: true}` in `Rules`.
- `engine.Boot` refuses an `http` `RouterConfig.BaseURL` under a cookie delivery unless `RouterConfig.Carrier.CookieInsecure` is set, `localhost` included. A browser drops a `Secure` cookie that arrives over plain HTTP, and Safari does on `localhost` too. A sign-in then seemed to work and left no session. For development over plain HTTP, set `CookieInsecure`.
- Without a logger, `engine.Boot` writes its warnings to standard error, one text line each. They used to be dropped, so an application without a logger never saw, for example, that a rate-limit rule was set to fail open. `Boot` has no logger when `BootConfig.Telemetry` is nil, when its `Logger` is nil, and when its logger is `telemetry.NoOpLogger`. The other lines, `Boot`'s summary included, are still dropped. Set a logger to send the warnings somewhere else.
- `SessionManager.Revoke` and `RevokeAllForUser` return an unavailable error with the code `server_busy` when they revoked the rows but couldn't write the session cache. A route answers it with `503` and `Retry-After: 1`. They used to log a warning and return nil. During an outage of the key-value storage, `POST /sign-out`, `POST /password-reset/confirm`, `POST /two-factor/confirm` with the user's first method, and `POST /email/change/revert` now answer `503`, although each made its change. Set `SessionConfig.CacheFailureMode` to `core.FailOpen` to keep the old behavior.
- A `Revoke` of a session that is already revoked writes the revoked copy to the session cache again, so a retry finishes a revoke whose cache write failed. It fires no hook point, as before. `RevokeAllForUser` does the same for each revoked session of the user that has not expired.
- With a key-value storage that implements `core.VersionedCache`, such as the Redis adapter, a session that is not revoked stays in the session cache for `SessionConfig.VersionedCacheTTL` at most, instead of until it expires. A session in use is then read from the database about every five minutes.
- A password reset and `emailpassword.SetPassword` send the password changed notice also when ending the user's sessions failed. The password is set either way.
- `crypto.Argon2idHasher.NeedsRehash` reports a hash made under a newer version of the master secret than the current one, as it does an older one. After a rotation is rolled back, a sign-in moves such a hash back to the current version.
- `Store.Seal` on the store that `engine.Boot` builds, `Instance.Auth.Store`, refuses a purpose that no plugin lists in `SealPurposes` (`core.SealedValuesPlugin`), with a configuration error. A plugin of your own that seals a value lists its purposes there. A store you build with `store.New` takes any purpose, as before.
- `engine.Boot` refuses to start when a plugin lists a seal purpose that doesn't start with its name and a dot, or one that another plugin or the store lists too.
- The key manager refuses a version of the master secret under 1, at the first load and in every update, as the file and environment sources already did. A `crypto.StaticSecretSource` with version 0 or a negative one now fails `crypto.New`.
- `crypto.KeyManager` has a new method, `OnRotation`. A `KeyManager` of your own, such as a test fake, needs it. One whose versions never change can do nothing in it.
- The next migration you generate creates the core table `secret_versions`, unless you set `PrepareConfig.SkipSecretVersions`. Apply it before you deploy this version: `engine.Boot` writes the table at every start, and fails with a configuration error that names it when it is missing. The first migration of a new application now counts one more table in its name, such as `0001_create_accounts_and_9_more` for an application with one table of its own.
- The match operators `clause.OpContains`, `OpStartsWith`, and `OpEndsWith` take their value literally on every database. On the SQL databases a `%` or `_` in the value was a wildcard, and a `[` on SQL Server started a set of characters. MongoDB read the value as a regular expression, so user input in it ran as one. `OpEndsWith` on MongoDB also matched a value followed by a newline at the end, and no longer does. Whether letter case counts still depends on the database.
- The two keys of `MailMessage.Data` on the email change messages are `old_email` and `new_email`. They were `oldEmail` and `newEmail`. A mail sender that reads them through `emailverification.DataOldEmail` and `DataNewEmail` needs no change.

### Removed

- `behemoth.Environment`, `behemoth.EnvProduction`, `behemoth.EnvDev`, and `crypto.KeyManagerConfig.Environment`. Only the key manager read the field, and it changed nothing but an error message: the key manager refused an empty secret in every environment. Remove the field from your `KeyManagerConfig`. The error for an empty secret now says that it is empty, as in `version 1 is empty`.

### Fixed

- A migration that renames a column renames the existing column to the declared one. It had the two names the wrong way round, so it failed when it was applied.
- A migration that changes an index or a foreign key together with its columns runs in an order that works: it drops the index or the key before its columns change, and adds it after them.
- On MySQL and SQL Server, a purge no longer fails when it deadlocks with a purge in another process. `Store.Purge` and the purges of one table run a delete that lost a deadlock again, up to three times.
- On MySQL and SQL Server, a request that deadlocks with a purge no longer fails when it counts against a rate limit, asks for a new one-time code, or reserves a value. The store runs the statement that lost again. Inside `Store.Transaction`, these operations and the purges still return the error.
- The GORM and bun adapters report a missing table as `undefined_table` (`errs.IsUndefinedTable`), as the other SQL adapters do. They reported it as a plain database error.
- The error for a circular dependency, among plugins, hook handlers, migrations, or schema operations, names the nodes of one cycle. Before, it could name a node that only depended on the cycle and stop at a node outside it, and the path could change from one run to the next.
- The code samples for a route in the Sessions, Routers, Email verification, and Telemetry pages are complete and compile. Before, they were fragments, such as a route literal outside a function, and one ended in `...`.
- An internal JWT whose `kid` names a key version the key manager does not hold is refused with `unknown_signing_key`. It returned the key manager's security error, which a route answers with `500`.
- A session, token, one-time code, or recovery code made under a key version the key manager does not hold is refused as one that does not match. A session gets `session_invalid`, and a cookie delivery removes its cookie. They returned the key manager's security error, which a route answers with `500`, and a session's cookie stayed. A revoked session, for example, stays in the database after its version leaves the secret source. The key manager's error is kept as the cause: `behemoth.session.validated` counts such a session with the reason `unknown_key_version`, and the `auth.twoFactor.verifyFailed` audit event of a recovery code has it as `causeCode`.
- A `Boot` that fails stops what it started before it returns: it starts no secret watch, and closes the mail and SMS queues once the messages queued during `Boot` are sent. It used to leave the secret watch running until its context ended, and the queues open.
- `messaging.DefaultMailer.Close` and `messaging.DefaultSMS.Close` return nil when no message is queued or being sent, even when their context has already ended. With such a context they almost always returned its error, even for a queue that never held a message. These are the methods that `Mailer.Close` and `SMS.Close` ran, and that `engine.Instance.Close` calls now.
- `engine.Boot` fails on a `RateLimitConfig.FailureMode` it does not know, such as `"fail-closed"`. A check with such a mode used to let the request through when its count failed, as `core.FailOpen` does.
- The error of a call that fails in `outbound.Do`, `GetJSON`, or `PostForm` names the URL without its query, as their other errors do. It quoted the whole URL, and a query can hold a secret.

### Security

- `crypto.KeyManagerConfig.MinSecretBytes` can only raise the 32 bytes a master secret needs. Zero still means 32. A value from 1 to 31 is a configuration error, and so is a negative one, which turned the length check off. `NewDefaultKeyManager`, `crypto.New`, and `engine.Boot` return it before they load the secrets. If you lowered it, every version in your secret source needs 32 bytes or more before you upgrade, so a shorter version has to go. What was hashed, signed, or sealed with it, password hashes included, then no longer verifies or opens.
- `engine.Boot` refuses `RouterConfig.Carrier.CookieInsecure` under a cookie delivery unless `RouterConfig.BaseURL` is an `http` address. With an `https` base URL, a browser keeps a `Secure` cookie, behind a proxy that terminates TLS too. There the setting only let the cookie travel over plain HTTP as well, and let a plain-HTTP response replace it. Without a base URL, `Boot` can't tell the scheme. If you set `CookieInsecure` for development, set `BaseURL` to the `http` address too, such as `http://localhost:8080`.
- `TokenCatalog.Declare` returns a configuration error for a single-use token kind with `core.TokenBackendKV`, and `TokenManager.Consume` refuses one. `Consume` returned such a token as consumed but left it in the key-value storage, where it worked again until it expired. No plugin of Behemoth declares such a kind. If yours does, declare it with `core.TokenBackendDB`.
- A revoke that couldn't write the session cache succeeded, and left the session's active copy in the cache. With the Redis adapter, a replica that could reach the cache accepted the session until it expired, seven days by default. The revoke now reports the failure, and a copy of a session that is not revoked lives for five minutes at most. See [When the session cache is down](docs/api/sessions.md#when-the-session-cache-is-down).
- A token's segments have to be base64url in their one encoding. A signature whose last character had its unused bits set, or with a line break in it, verified, so one token could be written as several strings that all verified. Such a token is refused with `malformed_token`.
- `engine.Boot` refuses to start while a version of the master secret that `secret_versions` records, and that isn't retired, is missing from the secret source, with a configuration error that names every such version. Values sealed, hashed, or signed under such a version can't be opened or checked, so a start without it lost them and reported nothing. Put the version back and retire it with `Instance.RetireVersion` before you remove it, or list it in `BootConfig.AllowMissingSecretVersions`. With `PrepareConfig.SkipSecretVersions` set, `Boot` checks nothing, and now logs a warning at every start.

## [0.2.0] - 2026-10-28

### Added

- [Supported databases](docs/api/supported-databases.md) lists the minimum release of each database and the releases the tests run on: PostgreSQL 15, MySQL 8.4, SQL Server 2019, MongoDB 7.0, Redis 6.2 and SQLite 3.53.
- `core.VersionedCache`, a capability of a key-value storage that keeps the latest version of a value whatever order the writes arrive in. The session cache uses it when `BootConfig.KV` has it, and the Redis adapter does. See [The session cache](docs/api/sessions.md#the-session-cache).
- `SessionConfig.UnversionedCacheTTL`, one minute by default: how long a session stays in a session cache whose storage doesn't implement `core.VersionedCache`.

### Security

- Every module requires dependency releases that have no known vulnerabilities. The Gin, chi, GORM and Echo adapters needed newer releases of `golang.org/x/net`, `github.com/quic-go/quic-go`, `github.com/go-chi/chi/v5`, `golang.org/x/text` and `github.com/labstack/echo/v5`.
- The SQLite adapter requires `github.com/mattn/go-sqlite3` v1.14.52, which compiles in SQLite 3.53.4. The earlier requirement, v1.14.22, compiled in SQLite 3.45.1, which lacks the fixes for several memory-corruption vulnerabilities reported in 2025 and 2026.

### Changed

- `Boot` fails on a SQLite database that does not enforce foreign keys, which includes the Bun and GORM adapters on SQLite. Open the database with `_foreign_keys=on` in the DSN of `github.com/mattn/go-sqlite3`, or set `BootConfig.AllowUnenforcedForeignKeys` to start anyway, with a warning. Without foreign keys, a sign-in that races a user's deletion can leave a session for a user that no longer exists.
- The Bun adapter requires Bun v1.3.0. Use v1.3.0 of Bun's dialect modules (`pgdialect`, `mysqldialect`, `mssqldialect` and `sqlitedialect`) as well, because Bun stops at startup when a dialect module has another version.
- The Echo adapter checks for a route that the Echo instance already has with the same method and path, and returns an error for it. Echo v5.4 lets `echo.New` overwrite a duplicate route without an error, so the adapter no longer relies on Echo for this.
- The module path changes from `github.com/MastewalB/behemoth` to `github.com/go-behemoth/behemoth`, and so does the path of every adapter module. Replace the old path with the new one in your imports and in your `go.mod`.
- The OpenTelemetry instrumentation scope of the `otel` adapter is now `github.com/go-behemoth/behemoth`. Update a dashboard or a filter that selects spans or metrics by the old scope name.
- The `go` line of every module is `1.26.0`, the oldest Go release Behemoth supports. Earlier versions named a patch release, which made `go` fetch that exact toolchain. Behemoth supports the two newest Go releases, and CI tests with the newest patch of each. Build your application with the newest patch release of your Go version, because the standard library receives security fixes in patch releases.
- Each adapter module requires the matching release of the core module, so `go get` installs an adapter on its own. Earlier adapter modules required a version that doesn't exist.
- The `sessions` table has a new column, `version`, which every update of a session raises by one. Generate and apply a migration before you deploy this version. Existing sessions get version 0. On MongoDB, sessions stored without the field read as version 0 and need nothing.
- With a key-value storage that doesn't implement `core.VersionedCache`, a session stays in the session cache for `SessionConfig.UnversionedCacheTTL` at most, instead of until it expires. A session in use is then read from the database about once a minute.

### Removed

- `Store.UpdateSession` and `Store.UpdateSessionIn`. Use `Store.UpdateSessionAt`, which writes a change only if the session is still at the version you read, and raises the version.

### Fixed

- The command line saves each answer by replacing the draft file whole. It used to empty the file before writing it, so an interrupt during a save could leave an empty draft: the answers given were lost, and the next run failed to read the file. A program that read the draft during a save could also find it empty.
- A session revoked while another request was writing it to the session cache could stay valid from the cache until it expired. This happened when the revoke landed between a lookup's read of the session and its cache write, or between an extension's write and its cache write. With the Redis adapter, a revoked session now stays revoked in the cache.

## Earlier versions

`v0.1.0` to `v0.1.3` were published under `github.com/MastewalB/behemoth`. That path is deprecated, and `v0.1.3` carries the deprecation notice. They have no changelog entries.

These versions are also listed under `github.com/go-behemoth/behemoth`, but their `go.mod` declares the old path, so they don't build at the new one. `v0.2.0` retracts them, so `go get` and `go list -m -versions` skip them.
