# Relaxed settings

Behemoth has no development mode. When development needs a protection relaxed, the application turns on a setting named for what it relaxes. `Boot` then logs a Warn line about it at every start. This document lists those settings, their warnings, the combinations `Boot` refuses, and the relaxations that have no warning yet. It is current as of 2026-12-17.

`Boot` writes the warnings to the application's logger, with the component `boot`. When the application set no logger, it writes them to standard error. [`../telemetry/logging.md`](../telemetry/logging.md) gives the text of each line and its fields.

## The settings

Each setting is off by default, so a configuration that leaves them all out keeps every protection:

| Setting | What it relaxes | Warn line starts with | When `Boot` warns | What `Boot` refuses |
| --- | --- | --- | --- | --- |
| `RouterConfig.Carrier.CookieInsecure` | The session cookie has no `Secure` attribute and travels over plain HTTP. The OAuth plugin's binding cookie loses `Secure` and the `__Host-` prefix. Meant for development over plain HTTP. | `RouterConfig.Carrier.CookieInsecure is set` | at a start that serves routes under a cookie delivery | Under a cookie delivery, the setting with an `https` base URL or without a base URL, and an `http` base URL without the setting. Under any delivery, the setting with `CookieSameSite` set to `None`. |
| `RateLimitConfig.FailureMode` set to `core.FailOpen` | Every rule without a mode of its own lets a request through, uncounted, when its count fails or takes longer than the timeout. | `rate limits are off or fail open`, with the field `failure_mode` | at every start | a mode `Boot` does not know, such as `"fail-closed"` |
| The `FailureMode` of an entry in `RateLimitConfig.Rules`, set to `core.FailOpen` | The same, for that rule alone. | the same line, with the rule's name in `fail_open` | at every start | a mode `Boot` does not know, and a name no rule has |
| The `Disabled` field of an entry in `RateLimitConfig.Rules` | The rule counts nothing. A disabled route rule leaves its routes without a limit. | the same line, with the rule's name in `disabled` | at every start | a name no rule has |
| `SessionConfig.CacheFailureMode` set to `core.FailOpen` | A revoke whose session cache write fails succeeds. The cached copy keeps the session valid until it expires: after `VersionedCacheTTL` (5 minutes by default) with a storage that has versions, and after `UnversionedCacheTTL` (1 minute by default) with one that has none. | `SessionConfig.CacheFailureMode is fail_open`, with the field `cache_ttl` | at a start with a key-value storage in `BootConfig.KV` | a mode `Boot` does not know |
| `BootConfig.AllowUnenforcedForeignKeys` | `Boot` starts on a database that does not enforce foreign keys, such as SQLite opened without `_foreign_keys=on`. A session can then outlive a user deleted while signing in. | `foreign keys are not enforced` | at a start where the database's foreign key check fails | Without the setting, `Boot` fails on such a database. |
| `PrepareConfig.SkipSecretVersions` | `Boot` records no version of the master secret, and a start without a version that values still depend on goes unnoticed. Meant for a deployment that never retires a version. See ADR-0016. | `PrepareConfig.SkipSecretVersions is set` | at every start | nothing |
| `BootConfig.AllowMissingSecretVersions` | `Boot` starts without the versions it lists, although `secret_versions` records them and they aren't retired. Meant for a version whose secret is lost, until `Instance.RetireVersion` retires it. See ADR-0016. | `BootConfig.AllowMissingSecretVersions is set`, with the fields `versions` and `missing` | at every start while the list isn't empty and the table is on | a version under 1 |
| An `http` origin in `RouterConfig.TrustedOrigins` | The origin check accepts requests from a page served over plain HTTP, which anyone on the network path can change. Meant for an internal host without TLS. | `RouterConfig.TrustedOrigins has plain-HTTP origins` | at a start that serves routes under a cookie delivery, with an `https` base URL. `localhost` and the loopback addresses get no warning. | nothing |

## Relaxed without a setting

Plain HTTP to `localhost` and the loopback addresses (127.0.0.0/8 and `::1`) needs no setting and gets no warning. Such a request stays on the machine that sends it. Two checks make this exception:

- `outbound.CheckURL` refuses plain HTTP on every other host, for the URLs Behemoth fetches keys from or sends credentials to: a JWK set (`keysource.NewJWKSet`), the receiver of a signed webhook (`webhook.NewPoster`), and the issuer and endpoints of an OpenID Connect provider.
- The warning about plain-HTTP trusted origins leaves out the origins on these hosts.

## Relaxed without a warning yet

Two settings relax a protection and get no warning. `docs/ongoing.md` has an entry for each, under the quoted title:

- `crypto.Params` accepts password hash parameters down to Argon2id's own floor, 8 KiB of memory per lane and one iteration. The defaults are 64 MiB, 3 iterations, and 4 lanes. "Weak password hash parameters start without a warning".
- The link URLs of the magic link, password reset, and email verification plugins, and the OAuth plugin's callback URL, may be `http` on any host. The token in a link, or the authorization code at the callback, then travels in clear text. "A link or callback URL can be plain HTTP on any host".

## Not in this list

Three things look like relaxed settings and are left out:

- `crypto.VerifyOptions.AllowMissingKID` checks a JWT that names no key against every key of the set that fits its algorithm. The code that verifies sets it on each call, for an issuer that leaves `kid` out, so no deployment setting turns it on.
- A rate-limit rule declared with `Disabled` (`core.RateLimitRule`, `httpapi.RouteRateLimitRule`) exempts some calls from a broader rule, such as one path under a rule for a whole prefix. The code that declares the rule sets it, and the application can't.
- `Boot`'s other warnings relax nothing. They are about configurations that are probably a mistake: an empty `RouterConfig.BaseURL`, `ClientIPHeader` without `TrustedProxies`, an unset `RateLimitConfig.Timeout`, and a missing index on MongoDB. [`../telemetry/logging.md`](../telemetry/logging.md) lists them.

## Adding a relaxed setting

A new setting that relaxes a protection follows the settings above:

- Its zero value keeps the protection, so a configuration that leaves it out is safe.
- Its name says what it relaxes, as `CookieInsecure` and `AllowUnenforcedForeignKeys` do.
- `logBootSummary` logs a Warn line at every start while it is on. The line says what can then happen, as the `CookieInsecure` line says that anyone on the network path can read the session cookie.
- `Boot` fails on a combination that can't be safe, as it does for `CookieInsecure` with an `https` base URL.
- A test in `tests/engine/boot_warnings_test.go` checks the warning, and this document gets a row for the setting.

## Design decisions

### No development mode

**Context:** `behemoth.Environment` named the kind of deployment, production or development. Only the key manager read it: in production, an empty secret got an error of its own. Elsewhere the length check refused an empty secret too, with an error about its length. Each relaxation in the table already had a setting of its own, and none of them read `Environment`.

**Options considered:**

- *Keep `Environment`, with production as its zero value, and have each relaxed setting require the development value.* `Boot` would fail on a relaxed setting left on in production. A configuration copied from development brings its `Environment` along, so the check would only catch a setting turned on by hand in production. Each relaxation would also take two changes.
- *Let `Environment` turn the relaxations on.* A developer changes one value. A production configuration with the wrong value turns several protections off at once, and nothing in it names them.
- *Remove it.* Each relaxation stays a setting of its own: off by default, named for what it relaxes, refused where it can't be safe, and logged at every start.

**Decision:** Remove it. The check of the first option misses a development configuration copied to production, and with the second option, that copy turns several protections off at once. The key manager now gives an empty secret its own error in every deployment. The planned standalone service can offer a development preset in its configuration file: a set of these settings, each still logged at every start.

**Revisit if:** an operator needs `Boot` to fail on every relaxed setting. A setting that turns these warnings into errors would do that, and relaxes nothing itself.
