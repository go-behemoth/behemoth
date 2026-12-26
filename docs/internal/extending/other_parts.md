# Add a smaller part

This page covers the parts that take one interface or one declaration.

## Add a telemetry backend

A backend is a module in `telemetry/adapters/`, like `telemetry/adapters/otel`. It implements one or more of these interfaces in `telemetry`:

| Interface | Receives |
| --- | --- |
| `Logger` | log lines, with secrets already redacted |
| `Metrics` | counters and histograms |
| `Tracer`, `Span` | spans |
| `AuditRecorder` | audit events |

`TxAuditRecorder` is for a recorder that writes to the same database, in the transaction of the change it records. `AuditReader` is for one that can also return the events.

The methods of `Logger`, `Metrics`, and `Tracer` return no error. A backend that is down must not slow a request, so send in the background. [`telemetry.md`](../telemetry/telemetry.md) lists the names and the field keys. Test the backend in `tests/telemetry/NAME`, where `NAME` is the module's folder.

## Add a secret source

A secret source returns the master secret with its versions. It implements `crypto.SecretSource`, which has `Load`. Two interfaces are optional:

- `crypto.WatchableSecretSource` reports a new version while the process runs. A source without it needs a restart after a rotation.
- `crypto.LoggingSecretSource` takes the telemetry that `Boot` built.

`Load` returns every valid version, because older values are still sealed under the earlier ones. `secretsource.Dir` is the model. To name the source in a configuration file, add a form to `secretsource.Decode` and to `secretsource.Config`. [`secret_sources.md`](../crypto/secret_sources.md) explains the design.

## Add a key source

A key source returns the public keys that verify another service's tokens. It implements `crypto.KeySource`, which has `Keys`. `keysource` has the one that fetches a JWK set. Send the request with the client from `outbound`, which has the timeout and the size limit. See [`key_sets.md`](../crypto/key_sets.md).

## Add an OAuth provider

An application passes its own provider in `CustomProviders`, and [Write a provider](../../api/oauth.md#write-a-provider) explains the interface. To build one in:

1. Add a kind to `plugins/oauth/builtin.go`: the constant, its scopes, its checks, and its case in `newBuiltinProvider`. A provider with OpenID Connect needs only its issuer, as Google does.
2. Add `Refresher` or `Revoker` if the provider can refresh or revoke a token.
3. Test it against a server that answers like the provider, in `tests/plugins/oauth_providers_test.go`.
4. Add it to `docs/api/oauth.md` and to [`oauth_providers.md`](../plugins/oauth_providers.md).

## Add a mail or SMS sender

A sender implements `core.MailSender` or `core.SMSSender`, which have one method, `Send`. An application usually writes its own. `messaging.MailPoster` and `messaging.SMSPoster` are the two in this repository, and post each message to a URL. A sender returns when its context ends, and never puts the link or the code of a message in an error or a log line. See [`mailer.md`](../mail/mailer.md).

## Add a hook point

A plugin declares its points in `Declare`, as [`plugin.md`](plugin.md#declare-what-the-plugin-adds) shows. A point of core needs these steps:

1. Add the name to `core/hooks/hooks.go`.
2. Declare it in `CoreDeclareHookPoints` in `engine/init.go`, with its phase and its audit settings.
3. Fire it, with `core.WithLifecycle` or the dispatcher.
4. Update `TestCoreDeclaresTheHookPointsItFires`.
5. Add an after point to `eventResults` in `tests/plugins/webhook_events_test.go`.
6. Add it to the tables in `docs/api/hooks.md` and [2. Hook Taxonomy](<../hooks/2. Hook Taxonomy.md>).

For the points around the writes to a table, follow [Adding data hooks to a table](<../hooks/6. Data Hooks.md#adding-data-hooks-to-a-table>).

## Add a rate-limit rule

A rule limits a hook point or a route:

- A hook rule (`core.HookRateLimitRule`) also counts calls that don't come through HTTP. Use it to protect a flow. A plugin declares it with `ic.RateLimits.DeclareHookRateLimitRule`, and core in `CoreDeclareRateLimitRules`.
- A route rule (`httpapi.RouteRateLimitRule`) counts requests before the handler runs. A plugin returns it from `RouteRateLimitRules`.

A rule's name is part of the API, because an application changes a rule by its name. [`rate_limiter.md`](../ratelimit/rate_limiter.md) explains what a rule can count, and what happens when the count fails.

## Add a permission

Declare it with `ic.Permissions.Declare`, and check it in the flow with one of the `Require` methods of `core.Access`. Core's own permissions are in `CoreDeclarePermissions`. A permission has one of two kinds: `core.PermissionSelf` for the caller's own account, and `core.PermissionAdmin` for an account named in the input. ADR-0006 explains the model.

## Add a token kind

Declare a `core.TokenKindDef` with `ic.Tokens.Declare`: its kind, its lifetime, whether it works once, and where it is kept. A single-use kind must be kept in the database, which can mark a token as used in one step. Add the kind to the page of the plugin that issues it.

## Add a core table

A plugin declares its tables with `ic.Schemas.Declare`. A table of core changes the first migration of every application:

1. Write the model in `models/`. [`models.md`](../models/models.md) explains the parts of one.
2. Declare the table in `CoreDeclareSchema` in `engine/init.go`.
3. Update the name of the first migration in every place that [Declaration](../models/models.md#declaration) lists.
4. Add the store's methods in `store/`, and test them in `TestStoreContract`, which runs on every database.
5. Add the table to `docs/api/core-tables.md`, and describe the upgrade in the changelog.
