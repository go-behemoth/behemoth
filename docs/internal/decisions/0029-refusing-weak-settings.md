# 0029. Refuse a weak setting at start, and name each exception

- **Status:** Proposed
- **Date:** 2026-12-26. Each decision was made earlier, when its component was built.
- **Affects:** `engine`, `crypto`, `httpapi`, `auth`, the plugins that send links

## Context and problem

Some settings make Behemoth weaker: a cookie without `Secure`, a page over plain HTTP, a short master secret, fast password hashes. Developers need some of them on their own machine, and they are dangerous when they reach production unnoticed.

This record holds the decisions about which settings `Boot` refuses, which it warns about, and how an exception is written. It also covers a key version whose secret changed or is missing. [`relaxed_settings.md`](../security/relaxed_settings.md) lists the settings.

## Decision drivers

In priority order:

1. A wrong setting fails at start, where someone sees it.
2. A relaxed setting names what it relaxes, and turns off nothing else.
3. A configuration copied from development says so at every start.
4. A refusal needs a way out for a setup that is legitimate.

## Decisions

### No development mode

**Context:** `behemoth.Environment` named the kind of deployment, production or development. Only the key manager read it: in production, an empty secret got an error of its own. Elsewhere the length check refused an empty secret too, with an error about its length. Each relaxed setting, such as `CookieInsecure`, already was an option of its own, and none of them read `Environment`.

**Options considered:**

- *Keep `Environment`, with production as its zero value, and have each relaxed setting require the development value.* `Boot` would fail on a relaxed setting left on in production. A configuration copied from development brings its `Environment` along, so the check would only catch a setting turned on by hand in production. Each relaxation would also take two changes.
- *Let `Environment` turn the relaxations on.* A developer changes one value. A production configuration with the wrong value turns several protections off at once, and nothing in it names them.
- *Remove it.* Each relaxation stays a setting of its own: off by default, named for what it relaxes, refused where it can't be safe, and logged at every start.

**Decision:** Chosen - remove it. The check of the first option misses a development configuration copied to production, and with the second option, that copy turns several protections off at once. The key manager now gives an empty secret its own error in every deployment. The standalone service could offer a development preset in its configuration file: a set of these settings, each still logged at every start.

**Revisit if:** an operator needs `Boot` to fail on every relaxed setting. A setting that turns these warnings into errors would do that, and relaxes nothing itself.

### A plain-HTTP page needs a setting of the plugin

**Context:** The pages of the link plugins and of the OAuth plugin could be `http` on any host. A wrong scheme in a production configuration would send every link's token over the network in clear text, and nothing would say so. A redirect to `https` at that address does not help, because the first request already carries the token.

**Options considered:**

- *Log a warning at every start.* No configuration breaks, but the links go out in clear text until someone reads the log.
- *Refuse it, with a setting that allows it.* The check is in `Options.Validate`, so a file is refused without a database. Four plugins get one more option.
- *Allow it when `RouterConfig.BaseURL` is `http`.* It needs no new option. But the base URL can be empty, the page can be on another origin than Behemoth, and `Options.Validate` doesn't see the base URL.

**Decision:** Chosen - refuse it, with a setting that allows it. `outbound.CheckURL` has the same rule for the URLs that Behemoth calls, without a setting. A page needs one because people open it on other devices, such as a developer's phone, or on an internal network without TLS.

**Revisit if:** more plugins get such a page. One setting of `RouterConfig` could then replace the option in each.

### Weak password hashes get a warning

**Context:** `crypto.Params` accepts everything Argon2id can run, down to 8 KiB and one pass. A configuration copied from a test that keeps hashing fast would start in production, and nothing would say that its hashes are weak.

**Options considered:**

- *Refuse weak parameters, with a setting that allows them.* Every test that keeps hashing fast would need the setting. It would be in the same struct as the weak values, so whoever copies them copies it too.
- *Compare each field with OWASP's minimum of 19 MiB and 2 passes.* It is the simplest check, but it warns about 12 MiB and 3 passes, which OWASP counts as equally strong.
- *Compare the memory with OWASP's minimum for the number of passes, and warn.* It accepts all five of OWASP's settings, and refuses nothing.

**Decision:** Chosen - compare the memory with OWASP's minimum for the number of passes, and warn. The warning gives the minimum memory for the configured passes, so the reader knows what to change.

**Revisit if:** OWASP changes its list. `leastHashMemory` in `engine/init.go` names the date it was read.

### The base URL is optional

**Context:** Behemoth does not own the server, and learns its public origin only if the application says it. Requiring the setting would fail `Boot` for every application on a cookie delivery.

**Options considered:**

- *Require `BaseURL` under the cookie deliveries.* Exact, scheme included. Every existing application and test has to set it before it boots again.
- *List the own origin in `TrustedOrigins`.* No new field. The list would then mix where a browser may be sent with where Behemoth lives, and later uses of the base URL, such as an OAuth callback, would need the field anyway.
- *Optional, with the `Host` header as the fallback.* Works unconfigured for an application reached directly. The scheme is not compared, because behind a proxy that ends TLS the request arrives over plain HTTP. A proxy that rewrites `Host` makes every browser request fail, which is visible at once.

**Decision:** Chosen - optional, with the `Host` header as the fallback and a Warn line at `Boot`. The fallback fails closed.

**Revisit if:** the Warn line is ignored in practice and applications run in production on the fallback. `BaseURL` would then become required under the cookie deliveries.

### `CookieInsecure` has to match the base URL's scheme

**Context:** Nothing compared `CookieInsecure` with the base URL. With an `https` base URL it only took protections away, and a proxy that terminates TLS invites the mistake, since Behemoth itself then receives plain HTTP. With an `http` base URL and the default `Secure`, every sign-in seemed to work and left no session.

**Options considered:**

- *Warn only.* The behavior before. A production deployment could keep the weakened cookie, with a line in its log at each start.
- *Refuse each mismatch.* Two settings have to agree before the cookie loses `Secure`. One setup can't be configured: Behemoth at an `https` base URL and also at a second, plain-HTTP address listed in `TrustedOrigins`. That setup takes `Secure` off the cookie of every user, the users of the `https` address too. TLS on the second address fixes it.
- *Set `Secure` from the base URL's scheme, and remove `CookieInsecure`.* One setting less, and nothing to mismatch. One wrong value in `BaseURL`, such as the address a proxy forwards to, would then turn `Secure` off in production, with only a warning.

**Decision:** Chosen - refuse each mismatch, `localhost` included. An exception for `localhost` would let a setup start that Safari can't sign in with.

**Revisit if:** applications need Behemoth at a plain-HTTP and an HTTPS address at once, or every major browser keeps a `Secure` cookie on `http://localhost`.

### A master secret has at least 32 bytes

**Context:** `KeyManagerConfig.MinSecretBytes` set the floor of a secret's length, 32 by default. A lower value was accepted, and a negative one turned the check off. A configuration could then run on a secret weaker than the 256-bit keys derived from it, and nothing at start said so.

**Options considered:**

- *Keep the floor configurable both ways.* A test could run on a published vector's short key. Every derived key would be as weak as the secret.
- *Let `MinSecretBytes` only raise the floor,* for every version.
- *Check the floor on the current version only,* so that an older, shorter version still verifies what it signed during a migration. A forged signature under that version would verify until the version was removed.

**Decision:** Chosen - let `MinSecretBytes` only raise the floor, for every version. An application that lowered it has to remove its shorter versions before it upgrades, and what was hashed, signed, or sealed under them stops verifying or opening. Only an application that set `MinSecretBytes` under 32 can hold such a version, since the default was always 32. The RFC 5869 test builds its key manager without the constructor's checks (`crypto/export_test.go`).

**Revisit if:** an application needs to keep a shorter version while it moves off it.

### A version's secret never changes

**Context:** An update could give a version the key manager holds another secret. The manager replaced the secret and kept the keys it had derived from the old one, so it signed with old keys for some purposes and new ones for others until it restarted, and replicas that started later disagreed with it.

**Options considered:**

- *Apply it, and remove the version's derived keys from the cache.* Every replica that gets the update agrees. But a new secret for a version in use makes everything under it unusable: sealed two-factor secrets and OAuth tokens can't be decrypted, token, session, and code hashes stop verifying, and passwords hashed with the old pepper fail.
- *Refuse it.* A key version names one secret, as in key management systems (Vault's transit engine, Google Tink, AWS KMS), and as a JWK `kid` names one key. Behemoth publishes its external keys under the version, so a changed secret would also change a published key under the same `kid`.

**Decision:** Chosen - refuse it, and the whole update with it. A changed secret for a version in use is almost always a mistake: a secret edited in place, or a store that returns its latest value under a fixed version. Refusing keeps the process serving with the keys it has, and the Error line tells the operator.

**Revisit if:** a deployment needs to replace a compromised secret without a new version. Then the data under it is lost anyway, and a forced apply that clears the cache would fit.

### A secret hashed under a version the key manager doesn't hold is refused

**Context:** For a version the key manager doesn't hold, `SecretHasher.Verify` returns the key manager's security error, `unknown_key_version`. The session, token, and code managers, and two-factor's recovery codes, returned it as it was, so a route answered `500`, and a session's cookie stayed: the client sent it with every request. Such rows outlive their version. Under ADR-0016, a retirement leaves the version's revoked and expired sessions, its used and expired tokens, its expired codes, and the sessions it ends itself, until `Store.Purge` removes them.

**Options considered:**

- *`Verify` returns false with no error,* as for a hash that doesn't match. Every caller refuses the secret, and nothing records why.
- *Each caller refuses the secret with a code of its own,* as the internal JWT verifier does with `unknown_signing_key`. Operators see the code in logs and metrics, and so do clients. It adds codes to the HTTP contract, `sessionIsGone` has to know the session one, and a one-time code would no longer answer `code_invalid` to every refusal.
- *Each caller refuses the secret as one that doesn't match, with the key manager's error as the cause.* The client gets the answer it gets for a wrong secret. A cause in `Original` reaches no log line or metric by itself, since `DomainError.Error()` is the outer message and `telemetry.ErrorFields` reads the outer code, so each caller writes the reason where an operator reads it.

**Decision:** Chosen - each caller refuses the secret as one that doesn't match, with the key manager's error as the cause. A session is refused as not found, which `Authenticate` turns into `session_invalid`, and `behemoth.session.validated` counts it with the reason `unknown_key_version`. A token is refused with `token_not_found` and a code with `code_invalid`, and the message of each names the version. A recovery code under such a version is passed over. When no code matches, the key manager's error is the cause of the `verifyFailed` event, whose `causeCode` is then `unknown_key_version`.

A password hash or a sealed value under such a version still fails with the key manager's error, which a route answers with `500`. Under ADR-0016, a retirement refuses while one is left under the version, unless it drops the hashes, so only a lost secret leaves one behind. For a password, a refusal would also tell the user that a right password was wrong, and count toward the lockout.

**Revisit if:** a client needs to treat a credential under a retired version differently from a wrong one. A code of its own, the second option, would then fit.

## Consequences

Gains:

- No single value turns several protections off.
- A setup that could never sign a user in fails `Boot`.
- A changed secret under a known version is found before anything is signed with it.

Costs and risks:

- Development needs several settings.
- A setup with a plain-HTTP and an HTTPS address at once can't be configured.
- A warning can go unread.

## Invariants

- A version of the master secret names one secret forever. Under another secret, what was hashed or signed with the version no longer verifies, and what was sealed no longer opens.
- Every relaxed setting is off by default and logged at every start. An operator would otherwise not know that a protection is off.
- No version of the master secret is shorter than 32 bytes. The keys derived from it are no stronger than it is.

## References

- [ADR-0015](0015-reading-secrets-from-files-or-the-environment.md): where secrets come from
- [ADR-0016](0016-retiring-a-version-of-the-master-secret.md): retiring a version
- [`origin_check.md`](../http/origin_check.md) and [`keys.md`](../crypto/keys.md)
