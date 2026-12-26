# Architecture

Behemoth is a Go authentication library. An application adds plugins, such as sign-in by email and password, and Behemoth runs them on the application's own database and HTTP router. This page shows how the parts of the system fit together, and [Read more](#read-more) lists the pages that describe them.

## System diagram

An arrow shows the direction of a call.

```text
      HTTP clients                  Your Go code, or behemothd (service/)
                 |                         |                       |
                 v                         |                       v
+----------------------------------+       |        +------------------------------+
| Router adapter                   |       |        | engine                       |
| net/http, Gin, Echo, chi, Fiber  |       |        |                              |
+----------------------------------+       |        | Prepare and Boot build the   |
| httpapi                          |       |        | boxes of this diagram and    |
| tracing, metrics, errors, origin |       |        | connect them                 |
| check, rate limit, caller, and   |       |        |                              |
| the session and key set routes   |       |        |                              |
+----------------+-----------------+       |        +------------------------------+
                 v                         v
+----------------------------------------------------------------------------------+
| Plugins                                                                          |
| sign-in:  emailpassword, username, phonenumber, magiclink, oauth                 |
| account:  emailverification, twofactor                                           |
| events:   webhooks                                                               |
| and your own                                                                     |
+------------------------------------------+---------------------------------------+
                                           | core.AuthContext
                                           v
+----------------------------------------------------------------------------------+
| Services on the AuthContext                                                      |
|                                                                                  |
| +--------------------------+ +-----------------------+ +-----------------------+ |
| | auth                     | | dispatch              | | ratelimit             | |
| | sessions, tokens, codes, | | hooks, audit events   | | limits on routes and  | |
| | callers, permissions     | |                       | | hook points           | |
| +--------------------------+ +-----------------------+ +-----------------------+ |
| +--------------------------+ +-----------------------+ +-----------------------+ |
| | crypto                   | | messaging             | | outbound              | |
| | keys from the secret     | | mail and SMS, sent    | | HTTP calls to other   | |
| | source, hashes, JWTs     | | now or from a queue   | | services              | |
| +--------------------------+ +-----------------------+ +-----------------------+ |
| +------------------------------------------------------------------------------+ |
| | store: Behemoth's tables, data hooks, sealed values, transactions            | |
| +------------------------------------------------------------------------------+ |
| +------------------------------------------------------------------------------+ |
| | telemetry: logs, audit events, metrics, traces                               | |
| +------------------------------------------------------------------------------+ |
+----------+---------------------+--------------------+-------------------+--------+
           v                     v                    v                   v
+--------------------+ +------------------+ +------------------+ +-----------------+
| behemoth.Database  | | behemoth.        | | Your application | | Other services  |
|                    | | KeyValueStorage  | |                  | |                 |
| PostgreSQL, MySQL, | | (optional)       | | secret source    | | OAuth providers |
| SQLite, SQL        | |                  | | mail and SMS     | | webhook         |
| Server, with or    | | Redis            | | senders          | | receivers       |
| without GORM or    | | session cache,   | | logger, metrics, | | JWK sets        |
| Bun; MongoDB       | | tokens, counters | | tracer           | |                 |
+--------------------+ +------------------+ +------------------+ +-----------------+
           ^
+----------+----------+
| migration           |
| plans and applies   |
| the schema; run by  |
| behemoth and        |
| behemothd           |
+---------------------+
```

The application owns the HTTP server, the database connection, and the process. Behemoth adds its routes to the application's router. Go code can also call a plugin's flows without HTTP.

The four boxes under the services are outside Behemoth. The application, or the configuration file of `behemothd`, chooses them. `migration` has drivers for the four SQL databases. MongoDB has no migrations: its adapter creates the indexes with `EnsureIndexes`.

## Layers

| Layer | Packages | What it does |
| --- | --- | --- |
| Composition | `engine`, `service`, `cli`, `cmd/*` | Builds the system from its plugins and settings |
| Transport | `httpapi`, `plugins/adapters/*` | Turns HTTP requests into flow calls |
| Features | `plugins/*` | Adds flows, routes, tables, hook points, and rate-limit rules |
| Contracts | `core`, `core/hooks` | The `Plugin` interface, `AuthContext`, hook types, and the interfaces of the managers |
| Services | `auth`, `dispatch`, `ratelimit`, `messaging` | Implements the contracts |
| Data | `store`, `models`, `schema`, `migration`, `storage/*` | Declares tables, reads and writes rows, and changes the schema |
| Foundations | `crypto`, `secretsource`, `keysource`, `outbound`, `webhook`, `identity`, `telemetry`, `errs`, `clause`, `config`, `utils` | What the layers above share |

A package imports only packages below it in a fixed order, and `layout_test.go` fails when an import breaks the order. [`plans/package_layout.md`](plans/package_layout.md) has the full table.

Plugins and `httpapi` don't import `auth`, `dispatch`, `ratelimit`, or `messaging`. They use the interfaces in `core`, so an application can replace an implementation without breaking a plugin.

The router adapters, the database and key-value adapters, the OpenTelemetry adapter, and the service are separate Go modules. An application downloads only the dependencies of the ones it uses.

## Startup and shutdown

Setup takes two calls, so that tools can read an application's tables without a database:

1. `engine.Prepare` orders the plugins by their dependencies. Core and each plugin (`Declare`) declare tables, hook points, token kinds, permissions, and rate-limit rules, and the application adds its own tables. `Prepare` then freezes the catalogs and the schema.
2. `engine.Boot` checks the database and collects each plugin's hook handlers (`Register`). It builds the services and passes them to each plugin in the `AuthContext` (`Init`). Last, it mounts the routes, starts the background work, and returns an `Instance`.

`Instance.Ready` reports whether the instance can serve requests, for a readiness check. `Instance.Close` stops what `Boot` started: the watch for new secrets, the watches of the services' keys, the purges of old rows, the background work of plugins (`core.BackgroundPlugin`), and the mail and SMS queues.

The `behemoth` command line calls the application's `Prepare` to generate and apply migrations. `behemothd`, the standalone service, builds the arguments of `Prepare` and `Boot` from a configuration file.

## A request

A request to one of Behemoth's routes passes these stages:

1. The router adapter builds a `RequestContext` from the framework's request.
2. `httpapi` sets the request ID, starts a span, records metrics, and maps a returned error to a response.
3. When the session token travels in a cookie, `httpapi` checks the request's origin and refuses the content types that an HTML form can send.
4. The plugins' middlewares run.
5. The route's rate limit counts the request.
6. `httpapi` authenticates the session token and puts the caller on the context.
7. The route's own middlewares run.
8. The handler decodes the request, calls one flow of its plugin, and encodes the result.

The flow holds the rules: it checks the caller's permissions, fires its hook points, and reads and writes through `store` and the managers. Code that calls the flow from Go gets these checks too, without the HTTP stages above. [`guidelines/transport_neutral_flows.md`](guidelines/transport_neutral_flows.md) explains this split.

## Where state lives

- The database holds users, accounts, sessions, tokens, and the other tables that core and the plugins declare.
- The key-value storage is optional. With one, Behemoth caches sessions in it, and counts rate limits there if the storage can increment a counter in one step. Without one, sessions and counters use the database alone.
- A token kind can ask to be kept in the key-value storage, and then needs one. The plugins that ship with Behemoth keep their tokens in the database.
- The master secret comes from a secret source. Behemoth derives its keys from the secret and doesn't store them.
- Behemoth keeps this state outside the process, so several replicas of an application can share one database.

## Read more

| Part | Pages |
| --- | --- |
| Adding a part | [`extending/overview.md`](extending/overview.md) |
| Requests and HTTP | [`http/request_routing.md`](http/request_routing.md), [`http/adapters.md`](http/adapters.md), [`http/origin_check.md`](http/origin_check.md), [`http/outbound.md`](http/outbound.md) |
| Plugins | [`plugins/emailpassword.md`](plugins/emailpassword.md), [`plugins/username.md`](plugins/username.md), [`plugins/phonenumber.md`](plugins/phonenumber.md), [`plugins/magiclink.md`](plugins/magiclink.md), [`plugins/emailverification.md`](plugins/emailverification.md), [`plugins/oauth.md`](plugins/oauth.md), [`plugins/twofactor.md`](plugins/twofactor.md), [`plugins/webhooks.md`](plugins/webhooks.md) |
| Hooks | [`hooks/hooks.md`](hooks/hooks.md) |
| Sessions, tokens, and codes | [`sessions/token_delivery.md`](sessions/token_delivery.md), [`sessions/caller_sessions.md`](sessions/caller_sessions.md), [`sessions/introspection.md`](sessions/introspection.md), [`codes/codes.md`](codes/codes.md) |
| Cryptography | [`crypto/keys.md`](crypto/keys.md), [`crypto/passwords.md`](crypto/passwords.md), [`crypto/key_sets.md`](crypto/key_sets.md), [`crypto/secret_sources.md`](crypto/secret_sources.md) |
| Data | [`models/models.md`](models/models.md), [`database/adapters/transactions.md`](database/adapters/transactions.md), [`database/adapters/opening.md`](database/adapters/opening.md), [`migrations/overview.md`](migrations/overview.md) |
| Rate limiting | [`ratelimit/rate_limiter.md`](ratelimit/rate_limiter.md), [`ratelimit/counters.md`](ratelimit/counters.md) |
| Mail and SMS | [`mail/mailer.md`](mail/mailer.md) |
| Telemetry | [`telemetry/telemetry.md`](telemetry/telemetry.md) |
| Standalone service | [`service/service.md`](service/service.md) |
| Tests | [`testing/testing.md`](testing/testing.md), [`testing/scenario_tests.md`](testing/scenario_tests.md) |
| Design guidelines | [`guidelines/http_contract.md`](guidelines/http_contract.md), [`guidelines/transport_neutral_flows.md`](guidelines/transport_neutral_flows.md), [`guidelines/service_ready_components.md`](guidelines/service_ready_components.md) |
| Decisions | [`decisions/README.md`](decisions/README.md) |
