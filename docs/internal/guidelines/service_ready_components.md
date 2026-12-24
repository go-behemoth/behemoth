# Components that run without application code

This document explains what a component needs so that behemoth can also run as a standalone service, and what follows for anyone who adds an option, a constructor, an extension point, background work or a schema change. Behemoth is a library first: the application's code sets it up, schedules its upkeep and shuts it down. For stacks that can't import a Go library, the `service` module runs it from a YAML file, in Docker or Kubernetes, and is experimental. [`../service/service.md`](../service/service.md) explains how it is built.

The guidelines are suggestions for new code and for changes. They do not describe a finished state: *Where the code differs today* lists the places that do not follow them yet. Nearly all of them also make a library application easier to run, so none waits for the service.

The code it refers to lives in:

- `engine/init.go`: `Prepare`, `Boot`, `BootConfig`, `PrepareConfig`
- `engine/instance.go`: `Instance`, which stops what `Boot` started
- `engine/background.go`: starts the background work of plugins (`core.BackgroundPlugin`)
- `engine/build_plugins.go`: `BuildPlugins`, which builds plugins from the sections of a configuration file
- `config/`: `Decode`, which fills an options struct from one section, and `Keys`, which lists the struct's keys
- `core/auth-options.go`, `core/token.go`, `core/ratelimit.go`, `core/plugins.go`, `httpapi/router.go`, `httpapi/token_carrier.go`, `crypto/`, `outbound/`: the settings structs of `BootConfig`, whose fields have `config` tags
- `core/factory.go`: `PluginFactory` and `FactoryInput`
- `plugins/*`: each plugin's `Options`, `Options.Validate`, `New`, `Factory`, and `Init`
- `core/mail.go`: `MailSender`, `MailMessage`
- `crypto/`: `SecretSource`, `WatchableSecretSource`, `PollingWatcher`
- `secretsource/`: `Dir`, `Env`, `File`, and `Variable`, the sources that read mounted files and the environment, `Config`, the section of a configuration file that names the master secret's source, and `Decode`, which builds the source of a single secret from a key
- `messaging/post.go`: `MailPoster` and `SMSPoster`, the senders that post each message to a URL, and `PostOptions`, their section of a configuration file
- `webhook/`: the signature of those posts. `Poster` makes it, and `Verify` checks it
- `storage/database/`: `Open`, which opens the database that a section of a configuration file names, through the `Opener` of a storage adapter module, such as `postgres.Opener`
- `storage/keyvalue/`: `Open`, which opens the key-value storage that a section of a configuration file names
- `messaging/`: `DefaultMailer` and `DefaultSMS`, whose shared send queue (`sendqueue.go`) runs background workers
- `store/purge.go`: `Store.Purge`, which runs every purge once
- `engine/purge.go`: `PurgeConfig` and the timer that runs `Store.Purge` in an instance
- `service/config.go`: `Config`, the configuration file of the service

The other guideline documents are [`http_contract.md`](http_contract.md), about what a client of the routes depends on, and [`transport_neutral_flows.md`](transport_neutral_flows.md), about flows and their wrappers.

## What a service takes away

In library mode the application is in the same process, and it does several jobs in code. A service has a file and a network, and no application code:

| The application's code does this today | A service has only |
| --- | --- |
| builds plugins and options as Go values | values a file can carry |
| registers hook handlers, writes and sends mail | calls to another process |
| holds the secrets and hands them over | files and variables mounted by the platform |
| closes the instance `Boot` returns, and may schedule the purges | its own start and stop, which the platform triggers |
| is one process | several replicas, replaced one at a time during an upgrade |

Two questions cover most small decisions. Could this be set up from a file? Would it still be right with three replicas, one of them killed at any moment?

## Guidelines

### An option is data, and code is the exception

A file carries text, numbers, booleans, durations, lists, and maps. An option of one of those types works in both modes. `magiclink.Options` is all data, and each field's `config` tag is its key in a file:

```go
type Options struct {
	WaitForSend          bool          `config:"wait_for_send"`
	LinkURL              string        `config:"link_url"`
	TTL                  time.Duration `config:"ttl"`
	RequestLimit         core.Limit    `config:"request_limit"`
	LeaveEmailUnverified bool          `config:"leave_email_unverified"`
}
```

`emailpassword.Options.ValidatePassword` is a function, for a check such as a breached-password lookup. A file can't carry it, so its tag is `config:"-"`. A program that builds the plugin from a file sets it through `emailpassword.Factory`. When an option has to be a function or an interface, the common cases get a data form next to it (the length limits exist as `MinPasswordLength` and `MaxPasswordLength`), and the function stays for what data can't express.

A new option of a plugin follows these rules:

- Its tag is its key: the field's name in snake case, as in `config:"link_url"`. A field that only code can set gets `config:"-"`, and the plugin's API page says how a program sets it.
- A duration is a `time.Duration`, which a file writes as `15m`. A rate limit is a `core.Limit`, with the keys `max` and `window`. `Options.Validate` checks that both are above zero once the defaults are in, so `BuildPlugins` reports the option by name.
- Its zero value is its default. The plugin's `withDefaults` fills it in, for both `New` and `Options.Validate`.
- A check that needs neither the `AuthContext` nor I/O goes in `Options.Validate`. The plugin's factory calls it, so `engine.BuildPlugins` reports a wrong value in a file without a database. A check of a service, such as the mail sender, or of something loaded, such as a client secret, stays in `Init`.
- The plugin's saved list of keys, in `options_keys_test.go`, gets the new key. The test fails until it does. apidiff doesn't see tags, so this test is what shows a changed key in review.
- The options table on the plugin's page in `docs/api/` gives the key in its *File key* column.
- A settings struct of `BootConfig`, such as `core.SessionConfig`, follows the same rules. Its package's `config_keys_test.go` holds the saved list, and `docs/api/configuration-files.md` lists the keys.
- A new field of `BootConfig` or `PrepareConfig` gets a section in `service.Config`, or a reason for having none in `service/config_keys_test.go`. The test there fails until it has one of the two.
- A number whose unit isn't clear from its name has the unit in its key. `crypto.Params.Memory` is in KiB and its key is `memory_kib`, since `memory: 64`, meant as MiB, would give a weak hash and no error.
- The keys of a map are names that `config.Decode` can't check, such as a token kind or a rate-limit rule. `Boot` or `Validate` refuses a name that nothing has, so that a typo in a file doesn't turn into a setting that does nothing.
- A key that has shipped keeps its name. Renaming it breaks every file that sets it, as renaming a body key breaks a client ([`http_contract.md`](http_contract.md)).

[ADR-0013](../decisions/0013-building-plugins-from-a-configuration-file.md) has the reasoning.

### The zero value is the default, and a wrong value fails at start

A file leaves most settings out, so the zero value of every option means its documented default. `New` or `WithDefaults` fills it in, as `SessionConfig.WithDefaults` does.

A value that can't work is reported at start as a configuration error, not by the first request that reaches it. A plugin reports a wrong option from `Options.Validate`, which needs no database. `Init` calls it first, then reports a missing service, such as the mail sender. `NewTrustedOrigins` refuses a malformed origin "so a typo is found at Boot and not by a refused redirect". For a service this is the difference between a deployment that fails where the platform shows it and one that looks healthy and refuses its users.

### A secret is not an option

A password, an API key or a signing key is mounted by the platform separately from the configuration, and it may change while the process runs. `crypto.Config.Secrets` is a `SecretSource` for this reason, and a `WatchableSecretSource` reports a rotation.

A component that needs a secret takes it as a value of its own or through a source. A `Password string` field among the options ends up written in a file and printed with it.

### An extension point passes data

`MailSender.Send` gets a `MailMessage`: a kind, an address, a URL, an expiry, the user and two maps. Nothing in it is a live object, so the sender can be a function in the application or a process somewhere else.

An interface the application implements is easiest to carry over a network when it takes data and returns data or an error. Handing over the store, a transaction or the request ties the implementation to this process. Some points need that and are in-process by nature: a data hook gets `HookContext.Tx` so that its writes commit with the row.

### A hook payload can leave the process

The `webhooks` plugin sends hook points to other services: a before point as a callout, and an after or a failed point as an event. [Its page](../plugins/webhooks.md) describes both. Any point can be named in its options, so the payload or the result of a new point can reach another system.

A payload and a result follow these rules:

- A payload is a `behemoth.M` of plain values, and a result is a model or a small struct. Avoid a payload that holds a function, a channel or a handle.
- A credential sits under a key the telemetry redactor knows: `password`, `token`, `secret`, `hash`, `cookie`, `authorization`, or a key that ends in one of them. The sign-in payload holds the password under `password`. A key such as `pw` would reach the receiver.
- A before handler answers with data: a changed payload, or a typed error with a code. A point whose handler is expected to change a shared object in place can't be answered from another process.
- A new point's payload keys are listed in `docs/api/hooks.md`.
- The type of a result is one that the plugin knows (a user, a session, a token, a sign-in), or implements `core.AuditSubject`. The event of any other result says only which user it is about.
- `TestNoEventHoldsACredential` fires every after and failed point that is declared, and fails for a new one until its result is in the test's list.

### State lives on a value, not in the package

Core has no `init()` function and no registry in a package variable. Plugins are passed to `Prepare`, and a router adapter is passed in `BootConfig.HTTP`; `docs/internal/http/request_routing.md` has the reasoning for adapters. The list of plugin factories is a value too: a `main` builds it and passes it to `engine.BuildPlugins`, and no plugin registers its own factory.

A component keeps its state on the value its constructor returns. Two of them can then exist in one process: in parallel tests today, and for two tenants if that is ever wanted.

### Background work is a method first

`Store.Purge(ctx, opts)` runs each of the store's purges once and returns. It can be run by a ticker, by an application's scheduler or by a Kubernetes CronJob, and from several replicas at once, since a second pass finds nothing to delete.

`BootConfig.Purge` adds a timer over that method for a process with nothing else to schedule it, such as a service. It starts only when an interval is set, every replica may run it, and `Instance.Close` stops it.

A component that needs periodic work offers it this way: a method that runs once, and a timer in `Boot` that is off by default. The schedule stays with whoever owns the process. A constructor that starts its own ticker runs once per replica, can't be turned off, and keeps running in tests.

### What is started can be stopped

A goroutine a component does start ends with a context or has a `Close`. `PollingWatcher.Watch` starts none: it blocks until its context is done, so its caller runs it in a goroutine and can wait for it. `DefaultMailer` and `DefaultSMS` start their workers with the first background send, and their `Close` waits for the queued messages.

`Boot` owns the work it starts and returns it as an `engine.Instance`, whose `Close` stops all of it: the secret watch, the purges, the plugins' background work, and the mail and SMS queues. That work follows these rules:

- It runs on a context of its own. The context given to `Boot` bounds `Boot` alone, so a deadline meant for the start does not stop the watch an hour later.
- Only the instance stops it. Every plugin gets the `AuthContext`, so it has no `Close`, and neither have `core.Mailer` and `core.SMS`. One plugin could otherwise stop a queue that all of them send through.
- Nothing starts that has nothing to do. `Boot` starts the secret watch only when the source can report new secrets (`crypto.Services.Watchable`), and the purges only when `BootConfig.Purge` has an interval.
- A `Boot` that fails stops what it started before it returns.

New background work that `Boot` starts joins the instance, so that one `Close` still stops everything.

A plugin starts no goroutine that outlives a call. One with work of its own implements `core.BackgroundPlugin`: `RunBackground` runs until its context ends, and `Boot` starts it last, next to the watch and the purges (`engine/background.go`). The plugin has no `Close`, and doesn't start the work in `Init`, which also runs under `BootConfig.CheckOnly`. [ADR-0021](../decisions/0021-calling-hook-handlers-over-http.md) has the reasons. Use it for work that has to go on for as long as the process does. Work that only has to run now and then, such as deleting old rows, is still a method first. [`plugin-background-work.md`](../../api/plugin-background-work.md) is the guide for plugin authors. Work that polls a table has rules for its spans: see [Background work](../telemetry/tracing.md#background-work).

`Close` waits until the work has stopped, or until its context ends. Its error names each part that did not finish, such as `mail queue: context deadline exceeded`, and nothing that had already stopped or had nothing to do, even when the context has already ended. An error from `Close` then means something was still running when it stopped waiting. For this, each part keeps a sign of being done that `Close` can check without blocking: the queue's count of pending messages, the `watchDone` and `purgeDone` channels of the watch and the purges, and a channel for the work of each plugin. A `select` alone is not enough. Given a context that has ended and a goroutine that has not run yet, it almost always picks the context.

`Instance.Ready` reports whether the instance can serve: whether the database answers, and the key-value storage when there is one. It reads through `behemoth.Database` and `KeyValueStorage`, so an adapter needs no method of its own for it. It fails from the start of `Close`, so a load balancer stops sending requests while the work drains. Core gets no health route: the application, or the service, wires `Ready` to one ([Check readiness](../../api/routers.md#check-readiness)).

A platform stops a process with `SIGTERM` and kills it some seconds later. Work that has no stop is cut off there. The service's `serve` command stops its listener and then calls `Instance.Close` within `server.shutdown_timeout`, as [Shut down](../../api/routers.md#shut-down) shows a library application doing.

### Nothing that matters lives only in memory

With several replicas, a request reaches any of them, and a replica can disappear between two requests. Rate-limit counters are in Redis or in the `rate_limits` table for this reason, and sessions and tokens are rows.

Memory is fine for what may be lost or may differ between replicas, such as a cache with a short life. It does not suit a count that a limit depends on, or work that was accepted and not yet done.

A bound on the process's own resources is the exception, and belongs in memory. The password hasher's bound on hashes in flight (`crypto.PasswordLimit`) protects the memory of one replica, which no other replica shares. A count in Redis could not tell which replica holds the memory, and would add a round trip to every sign-in. See [ADR-0010](../decisions/0010-bounding-concurrent-password-hashes.md).

### Core reads no environment, file, or flag

Settings arrive as values. `Boot` and the plugins read no environment variable. The composition root does: the application's `main`, or `service.Main`. The migration code reads the migration folder, whose path it was given, and the sources of `secretsource` read the files and variables they were given.

A component that reads `os.Getenv` itself has a setting that the file does not show and a test can't set per case.

### Report through the logger and the telemetry interfaces

Core writes nothing to standard output and calls no `log.Printf`. A plugin takes its logger from the `AuthContext` (`telemetry.Named(ac.Telemetry.Logger, PluginName)`). A service's logs are structured lines that the platform collects, and one stray print breaks the format.

The one exception is `Boot` without a logger. It then writes its warnings to standard error, so that a setting that weakens a protection is seen at each start. With a logger set, as a service always has, nothing goes there. See [`../telemetry/logging.md`](../telemetry/logging.md).

### A schema change keeps the previous version working

During a rolling upgrade the old and the new version run against one database for a while. A column a plugin adds is nullable or has a default, so the old version's inserts still succeed. A column or a table that a version stops using is removed in a later version.

### What the application does in code needs a flow

An application manages users and sessions by calling `Store.DeleteUser` or `SessionManager.RevokeAllForUser`. A service's callers are other processes, so the same operations will be exposed to them. An operation meant for the application is an exported method with a context and typed input, as [`transport_neutral_flows.md`](transport_neutral_flows.md) describes for flows, so that a wrapper for other services is a few lines.

### A new dependency gets a module of its own

The framework and storage adapters are modules of their own, and the root `go.mod` stays small. A package that needs a YAML decoder, an SMTP client or a cloud SDK is packaged the same way. The service is such a module: it wires what the library offers, and holds the YAML library and the database drivers.

## Where the code differs today

Not models to copy. Each has an entry in `docs/ongoing.md` under the quoted title, unless noted:

- `emailpassword.Options.ValidatePassword` and `ValidateEmail` are functions, and their common uses have no data form yet. "A configuration file can't turn on a breached-password check" and "A configuration file can't limit sign-up to some email domains".
- `BootConfig.Hooks` and `PrepareConfig.Schema` are functions, so a file can't carry them. The service has no tables but the plugins', and its operator handles hook points with the `webhooks` plugin (noted here, with no entry).
- `outbound.Options.Transport` is an interface with no plain-value form for a proxy or a CA bundle, and the default transport takes the proxy from the environment. "A proxy and certificate authorities of their own need a Go transport".
- The mail and SMS queues are in memory and do not retry. `Instance.Close` sends what is queued at shutdown, but the messages queued in a replica that is killed are lost. "The background mail queue is in memory and does not retry".

## Design decisions

### The service is a second composition root, not a second code base

**Context:** A standalone service needs things a library application writes itself: reading a file, choosing a database by name, sending mail, calling out for hooks, scheduling upkeep.

**Options considered:**

- *A separate server with its own logic.* It could be shaped for a service from the start. Two code bases would then implement sign-in, and a fix in one would have to be repeated in the other.
- *Service-only code inside the library, switched on by a mode.* One code base. Every component would carry a second path, and the library would pull in the service's dependencies.
- *A `main` in a module of its own that builds `Prepare` and `Boot` from a file.* What the service needs (a file secret source, a posting mail sender, callouts for hooks) is added to the library as ordinary packages, which a library application can use too. The service module only wires them.

**Decision:** the third. The guidelines above are what keep it possible: a component that takes data, holds its state on a value and can be stopped needs no second path.

**Revisit if:** the service needs behavior a library application should not have, such as tenants sharing one process.
