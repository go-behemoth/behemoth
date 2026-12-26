# OAuth plugin

This page explains how `plugins/oauth` works: the provider contract, the options and their checks, `Begin` and `Complete`, the two flows of a sign-in, and the routes. These pages cover the rest:

- [`oauth_linking.md`](oauth_linking.md): link, unlink, and list a user's provider accounts
- [`oauth_tokens.md`](oauth_tokens.md): the stored provider tokens and `AccessToken`
- [`oauth_providers.md`](oauth_providers.md): the OpenID Connect, Google, and GitHub providers

[`../plans/oauth.md`](../plans/oauth.md) has the whole design: the components, the threats and their controls, the decisions, and the steps that remain. Read it first. These pages cover how the built part works and the choices made while building it.

The code lives in:

- `plugins/oauth/oauth.go`: the plugin, its options, its declarations, and `Init`
- `plugins/oauth/provider.go`: `Provider`, `Identity`, `Tokens`, the request types, and the optional `Refresher` and `Revoker`
- `plugins/oauth/begin.go`: `Begin` and `BeginLink`
- `plugins/oauth/complete.go`: `Complete`, the checks and the code exchange a sign-in and a link share, the lookup of the user, and the sign-up of a new one
- `plugins/oauth/link.go`: the completion of a link, the link by a verified email, `Unlink`, and `Accounts`
- `plugins/oauth/tokens.go`: `AccessToken`, the refresh, and how an account's tokens are written, kept, and revoked
- `plugins/oauth/routes.go`: the routes and the binding cookie
- `plugins/oauth/builtin.go`: `ProviderConfig`, the kinds, and the checks of a configuration
- `plugins/oauth/protocol.go`: what the built-in providers share: the HTTP client, the code exchange, the refresh, the revocation, client authentication
- `plugins/oauth/oidc.go`: the OpenID Connect provider: discovery, the key set, the ID token
- `plugins/oauth/github.go`: the GitHub provider
- `httpapi/token_carrier.go`: `TokenCarrier.Config`, which the routes read through `RequestContext.TokenCarrier`
- `store/seal.go`: `Store.Seal` and `Store.Open`, which `Begin` uses for the PKCE verifier

`examples/init` wires the plugin from its environment (`oauth.go`), serves a page that signs in, links, lists, and unlinks, and the callback page (`pages.go`), and shows `AccessToken` with its `oauth-token` command.

## What the plugin contributes

| `core.Plugin` method | Result |
| --- | --- |
| `Meta` | name `oauth`, no dependencies, no mount path |
| `Declare` | the `oauth_state` token kind, three permissions, nine hook points, and one rate-limit rule |
| `Register` | nothing |
| `Middlewares` | nothing |
| `Init` | checks `Options`, indexes the providers by id, and wraps `Complete`, its sign-up, both ways to link, and `Unlink` with their points |
| `Routes` | `POST /sign-in/oauth`, `POST /oauth/link`, `POST /oauth/complete`, `POST /oauth/unlink`, `GET /oauth/accounts` |

| Declared | Value |
| --- | --- |
| token kind | `core.TokenKindOAuthState`, single use, `Options.StateTTL` (10 minutes by default), database backend |
| permissions | `oauth_account:read` (self) for `Accounts`, `oauth_account:manage` (self) for `BeginLink`, `Unlink`, and the completion of a link, `oauth_token:read` (self) for `AccessToken` |
| hook points around a start | `auth.oauth.beforeBegin` (before), `.afterBegin` (after), `.beginFailed` (failed). None is audited. `Begin` and `BeginLink` fire them. |
| hook points around a link | `auth.oauth.beforeLink` (before), `.afterLink` (after, audited), `.linkFailed` (failed, audited) |
| hook points around an unlink | `auth.oauth.beforeUnlink` (before), `.afterUnlink` (after, audited), `.unlinkFailed` (failed, audited) |
| hook rule per address | `oauth.begin.address` on `auth.oauth.beforeBegin`: 10 a minute per client address (`core.KeyByClientIP`), for a sign-in and a link started. A completion of a sign-in is a sign-in, which core's `core.signin.address` counts per address and method; `Complete` publishes `HookValueMethod` for it, and the sign-up of a new user inherits it |

For a sign-in, `Complete` fires core's `auth.signIn.*` points, and `auth.signUp.*` for a user it creates. For a link, it fires the plugin's `auth.oauth.*Link` points instead.

Compare with the magic link plugin, which audits its request points. A link request is about an account. `Begin` needs no session and names no account, so an audit event for each call would record clicks on a button. A start of a link names an account, and is not audited either: it changes nothing, and its completion is audited. The link and unlink points are audited because each changes how a user signs in.

## The provider contract

`Provider` is the interface the flows call. It is exported, so an application can pass an implementation of its own.

| Method | Called by | Receives | Returns |
| --- | --- | --- | --- |
| `ID` | `Init`, `Begin` | | the provider's id |
| `AuthorizationURL` | `Begin` | the state, the redirect URI, the S256 challenge, the nonce | the URL to send the browser to |
| `Exchange` | `Complete` | the code, the redirect URI, the verifier, the nonce | an `ExchangeResult` with the `Identity` and the `Tokens` |

Two more interfaces are optional. The plugin asks a provider for them with a type assertion:

| Interface | Method | Called by | Receives | Returns |
| --- | --- | --- | --- | --- |
| `Refresher` | `Refresh` | `AccessToken` | the refresh token | the new `Tokens` |
| `Revoker` | `Revoke` | `Unlink` | the tokens the account held | an error |

- The id is stored. It is the `provider_id` of the accounts the provider signs in, and the last segment of its redirect URI. Changing it separates users from their accounts.
- The plugin can't check what a provider does with the challenge and the nonce. A provider that leaves the challenge out of its URL has no PKCE, and nothing reports it. The built-in providers use both. An application's own provider is responsible for itself.
- A provider tells a refusal from an outage. `Exchange` wraps `ErrExchangeRefused` when the code was refused or its own checks failed. `Complete` then refuses the sign-in. `Refresh` wraps it for a refresh token the provider refused. Any other error is a failure of the system.
- `ExchangeResult` grew a field, and the interface no method. The tokens joined the result as `Tokens`, and refresh and revocation are interfaces of their own, so a provider written before them still compiles. Its `Exchange` gives no tokens, so the plugin stores none and has nothing to refresh or revoke.

## What `Init` checks

Each failure is a configuration error from `Boot`.

| Check | Why |
| --- | --- |
| `StateTTL` is not negative | a token that expired before it was issued |
| `CallbackURL` is an absolute `http` or `https` URL without credentials, a query, or a fragment | the provider's id is appended as a path segment, and a provider refuses a redirect URI with a fragment |
| `CallbackURL` is `https`, or on `localhost` or a loopback address, unless `AllowInsecureURL` is set (`weburl.ParsePage`) | the address the browser opens there holds the code and the state. See [`../security/relaxed_settings.md`](../security/relaxed_settings.md). |
| at least one provider, and none is nil | the plugin does nothing without one |
| an id is 1 to 64 characters of `a-z`, `0-9`, `-`, and `_`, and starts with a letter or a digit | it is a path segment and a `provider_id`, a column of 64 characters |
| an id is not `credential` | `models.ProviderCredential` is the `provider_id` of the account that holds a password |
| no two providers share an id | a request names a provider by its id |

## Starting a sign-in

`Plugin.Begin` and `Plugin.BeginLink` share `begin`, which builds the operation's `HookContext` and runs these steps:

| Step | What | On failure |
| --- | --- | --- |
| 1 | `RunBefore(auth.oauth.beforeBegin)` on `provider`, `redirect_url`, `intent`, and the extra fields | `FailIfRejected`: `auth.oauth.beginFailed` with `rejected_by_hook` for a rejection |
| 2 | find the provider by its id | a validation error, code `provider_invalid_input` |
| 3 | check `RedirectURL` with `core.TrustedRedirect(ac.Origins, url)`, if one was given | a validation error, code `redirect_url_invalid_input` |
| 3a | a link only: the user has no account at the provider (`accountAt`) | a conflict, code `provider_already_linked` |
| 4 | create the PKCE verifier, the nonce, and the binding value: 32 random bytes each | a security error |
| 5 | `Store.Seal(verifier, verifierBinding(bindingHash))`: bound to the hash of the binding value | the error is returned |
| 6 | `TokenManager.Issue(oauth_state, subject, metadata)`: no subject for a sign-in, the user for a link | `FailIfRejected`, for a refusal on `token.beforeIssue` |
| 7 | `Provider.AuthorizationURL` with the state, the redirect URI, the S256 challenge, and the nonce. Then check that the URL is absolute `http` or `https`. | revoke the token, and return the error wrapped |
| 8 | `RunAfter(auth.oauth.afterBegin)` with a copy of the result that has no URL, no state, and no binding value | |

Steps 2 to 3a come before anything is written, so a refused request leaves no token.

`BeginLink` checks the caller before `begin`, as every self-service flow does: `Access.RequireFreshUser(oauth_account:manage)`, then a session on the caller. A system caller acting for a user passes the first check and has no session, and gets `session_missing`: a link is bound to the session that started it, and there would be nothing to compare at the completion. `begin` then publishes the user under `HookValueUserID`, and runs step 3a.

The token's metadata is the authorization transaction:

| Key | Value | Why in this form |
| --- | --- | --- |
| `provider` | the provider's id | |
| `intent` | `sign_in` or `link` | A token without one counts as a sign-in's: one written by the version before links existed, during a rolling upgrade. |
| `session_id` | for a link, the session that started it. Absent for a sign-in. | A session id is no credential, so it is kept as it is. |
| `redirect_url` | the checked redirect target. Absent when none was given. | |
| `nonce` | the nonce, as it is | The provider puts it into the ID token, so it is not a secret. |
| `verifier_secret` | the PKCE verifier, sealed with the purpose `oauth.pkce_verifier` and the binding hash as the owner | Handlers on the token points and readers of the database see the metadata. The verifier is sealed before the token exists, so the token's id can't be the owner. |
| `binding_hash` | the SHA-256 of the binding value, in hex | The raw value is only in `BeginResult`. Finishing the sign-in compares hashes. |

Both key names end in a word the telemetry redactor knows (`secret`, `hash`).

The plugin lists `oauth.pkce_verifier` in `SealPurposes` (`core.SealedValuesPlugin`, `key_versions.go`), so the store `Boot` builds seals it ([ADR-0016](../decisions/0016-retiring-a-version-of-the-master-secret.md)). Its `Reseal` moves nothing: a verifier lives in its state token, and expires with it after `StateTTL`. A sign-in started before the verifier's version left fails, and the user starts it again. The accounts' provider tokens are the store's own values.

Invariants:

- The raw token is the state. `Begin` hands it to the provider and returns it in `BeginResult.State`, and keeps no copy. Finishing a sign-in finds the transaction by consuming the state, which is also what makes a state single use.
- The binding value is in no URL and in no row. The authorization code and the state pass through the callback page's URL. If the binding value were there too, or in the database, whoever reads a URL or a row could finish somebody else's sign-in.
- A sign-in's token has no subject, and a link's names its user. Nobody is signed in when a sign-in starts, so `Store.DeleteUser` and `RevokeAllForSubject` never touch its token. A link's token goes with its user.
- The intent is the flow's. `Begin` starts a sign-in and `BeginLink` a link, whatever the payload says: `BeginRequest.FromMap` drops `intent`, from a body and from a rewritten payload. A handler that could turn a sign-in into a link would start a link no caller check let through, and one that turned a link into a sign-in would have it completed as whoever the provider names.
- A provider's error does not quote the URL. The URL holds the state, and the error ends up in a log line.

The limits per client address are hook rules, so they hold for `Begin` and `Complete` called from any transport whose caller has an address. Code in the process has none and is not counted.

## Completing a sign-in

`Plugin.Complete` first refuses a request without a provider, a code, or a state, as a validation error. Nothing fires for it.

It then reads the state's token without consuming it (`TokenManager.Verify`). The checks before the consume need the token's metadata, and the result needs the redirect target. A token whose intent is `link` goes to the link path ([Completing a link](oauth_linking.md#completing-a-link)). Every other state goes to the sign-in path, one that does not check out included, so its refusal fires `auth.signIn.failed` like any other. A state that is unknown or expired can't say whether it was a link's.

`completeBody`, wrapped with core's three sign-in points. Steps 1 to 3 are `check`, and steps 4 to 6 are `redeem`, which the link path shares:

| Step | What | On failure |
| --- | --- | --- |
| 1 | the state's token was found, and names a provider the plugin has | `Fail` with `invalid_oauth_state` |
| 2 | the request's provider is the token's | `Fail` with `oauth_provider_mismatch` |
| 3 | the SHA-256 of the binding value equals `binding_hash`, compared in constant time | `Fail` with `oauth_binding_mismatch` |
| 4 | `TokenManager.Consume(oauth_state, state)` | `Fail` with `invalid_oauth_state` |
| 5 | `Store.Open(verifier_secret)`, then `Provider.Exchange` with the code, the redirect URI, the verifier, and the nonce | `Fail` with `oauth_exchange_refused` for `ErrExchangeRefused`. Any other error is returned. |
| 6 | the identity has a subject | an error of the system: the provider's mistake, not the user's |
| 7 | `resolveUser`: find or create the user | see below |
| 8 | `RunBefore(auth.signIn.credentialsVerified)` with the factor `oauth`; `requireStepUp` makes the session pending | `FailIfRejected`: `Fail` with `rejected_by_hook` for a rejection |
| 9 | `SessionManager.Create` | the error is returned |
| 10 | return a `*core.SignInResult` with `Method: "oauth"` | |

Every `Fail` of steps 1 to 5 answers with one typed unauthorized error, code `invalid_oauth_callback`. The audit event of `auth.signIn.failed` has the real code, and the provider in its metadata.

The payload on `auth.signIn.before` is `method` and `provider`, and it is veto only. The code, the state, and the binding value are not in it.

### Finding the user

`resolveUser` decides what an identity means for `users` and `accounts`:

| What it finds | Outcome | Code on `auth.signIn.failed` | Error |
| --- | --- | --- | --- |
| an account for `(provider, subject)` | sign in the account's user | | |
| that account, and its user is gone | refuse | `user_not_found` | `invalid_oauth_callback` (401) |
| no account, and no usable email in the identity | refuse | `email_not_provided` | `email_not_provided` (403) |
| no account, and a user with the email that `linkByVerifiedEmail` links the subject to | sign that user in | | |
| no account, and a user with the email, not linked | refuse | `account_not_linked`, with that user as the subject | `account_not_linked` (409) |
| no account, and no user with the email | sign the user up | | |

A usable email is one that `utils.IsValidEmail` accepts and that fits the column.

`linkByVerifiedEmail` links only when the provider is in `Options.LinkByVerifiedEmail`, `Identity.EmailVerified` is true, the user's `email_verified` is true, and the user has no account at the provider. The link is an operation of its own, nested under the sign-in like the sign-up: `autoLinkBody` is wrapped with the plugin's link points, with `by` set to `verified_email`, and its `Values` start as a copy of the sign-in's with the user's id added. A handler's veto fires `auth.oauth.linkFailed` and then `auth.signIn.failed`, both with `rejected_by_hook`. A link that loses the race for the provider account is resolved once more, as a sign-up is: the second lookup finds the account the winner wrote.

The sign-up is an operation of its own, nested under the sign-in:

- It fires `auth.signUp.before`, `.after`, and `.failed`. The payload is `method`, `provider`, `email`, `email_verified`, `firstname`, `lastname`, and `image_url`, and it is veto only.
- The user and the account are one transaction. `auth.signUp.after` fires once it has committed, and before the session exists.
- `email_verified` is the provider's statement. `Identity.EmailVerified` sets it, and nothing else does.
- The profile is taken as far as it goes. A full name stands in when the provider gives no parts. A name is cut to 255 characters. A picture that is not an `http` or `https` URL is dropped.
- The account holds the provider's tokens only for a provider in `StoreTokens`. Otherwise it has the provider's id and the subject. See [Provider tokens](oauth_tokens.md).

Invariants:

- Steps 1 to 3 run before the consume. A request that fails one of them leaves the state usable. If the consume came first, whoever read a state in a URL could end the sign-in it belongs to.
- The consume runs before the exchange. Of two requests with one state, one loses before either reaches the provider. A state is not given back when a later step fails.
- A user is found by the subject. The user `FindUserByEmail` returns is signed in only once `linkByVerifiedEmail` has linked the subject to it, which needs a listed provider and the email verified on both sides. Any other path from that lookup to a session would let every provider open every account with a matching email.
- A sign-in writes nothing to an existing user. The provider's email, name, and picture are read at sign-up only.
- `oauth_provider` is in `Values` from the start, and the email once it is known. `oauth.HookValueProvider` is published before the first dispatch. `hooks.HookValueEmail` is published for a new subject, after the exchange, so a handler on `auth.signUp.before` and the failed points have it.

`account_not_linked` tells whoever signed in at the provider that an account with the email exists. When the provider verified the email, that is the mailbox's holder. When it did not, it is anyone who can claim the address at that provider. The email/password sign-up already answers `email_taken` to anyone, so this adds no new way to learn it.

## The routes

The routes that change something are JSON `POST`s, so the origin check and the refusal of form content types cover them under the cookie deliveries. Each handler decodes the body, calls one flow, and encodes the result. Every answer of a handler is sent with `Cache-Control: no-store`, by `answer` or by `WriteSignIn`.

| Route | Flow | Answer |
| --- | --- | --- |
| `POST /sign-in/oauth` (`PathBegin`) | `Begin` | `{"authorization_url": ...}`, plus `binding` for a client without cookies (`writeBegun`) |
| `POST /oauth/link` (`PathLink`) | `BeginLink` | as for `Begin` |
| `POST /oauth/complete` (`PathComplete`) | `Complete` | for a sign-in, `httpapi.WriteSignIn` with `redirect_url` as the extra key. For a link, `{"status": "linked", "account": {...}, "redirect_url": ...}` |
| `POST /oauth/unlink` (`PathUnlink`) | `Unlink` | `{"status": "unlinked"}` |
| `GET /oauth/accounts` (`PathAccounts`) | `Accounts` | `{"accounts": [...]}`, each `{"provider": ..., "created_at": ...}` |

No route has a session middleware. The flows read the caller, so they refuse the same callers however they are reached.

`Begin` and `BeginLink` are limited per client address on their before point, 10 a minute: `oauth.begin.address`. A completion of a sign-in counts on core's `core.signin.address`. The completion of a link, `Unlink`, and `Accounts` have no rule: each needs a session, and a link completes at most once for each start.

### Where the binding value goes

The handlers read `rctx.TokenCarrier.Config()`: `RouterConfig.Carrier` with its defaults applied. The binding value follows the session token:

| `RouterConfig.Carrier.Delivery` | The answer of `Begin` and `BeginLink` | Complete reads it from |
| --- | --- | --- |
| `DeliveryCookie` | a cookie only | the body, else the cookie |
| `DeliveryBoth` | a cookie and the body | the body, else the cookie |
| `DeliveryHeader`, `DeliveryBody` | the body only | the body |

Accepting a value from the body under `DeliveryCookie` costs nothing: a page there has no value to send, and a value somebody guessed does not match.

The cookie is built in `bindingCookie`:

| Attribute | Value | Why |
| --- | --- | --- |
| name | `__Host-behemoth_oauth_` and 16 hex characters of the state's SHA-256 | one cookie per sign-in, so two tabs don't overwrite each other's. The state itself stays out of the name. |
| `HttpOnly`, `Path=/`, no `Domain` | always | a script can't read it, and it goes only to Behemoth's host |
| `Secure` | unless `CookieInsecure` | |
| `SameSite` | the session cookie's | it has to reach the complete route on the requests the session cookie reaches. A front end on another site needs `SameSiteNone` for both. |
| `Max-Age` | until the sign-in expires | `Complete` sets `Max-Age=0` once the sign-in is done |

Invariants:

- The `__Host-` prefix is what keeps a sibling subdomain out. Without it, a page on `evil.example.com` could set a cookie for the parent domain with its own binding value, and send the victim's browser to the callback page with its own code and state. With `CookieInsecure` set the prefix can't be used, because a browser accepts it only on a `Secure` cookie, so that development setting loses this protection.
- The binding value is in the body only for a delivery that already puts the session token where a script reads it. Under `DeliveryCookie`, a script on the application's page can neither read the session token nor the binding value.

A refused completion leaves its cookie until the sign-in expires. Only a successful one removes it.

## Design decisions

[ADR-0031](../decisions/0031-signing-in-with-an-oauth-provider.md) holds these decisions:

- One redirect URI per provider, derived from `CallbackURL`
- One error code for a refused callback
- The binding value follows the session token
- Built-in providers are data, and the application's providers are a second list
- Discovery happens at the first sign-in, not at `Boot`
- A user has one account per provider
- The tokens are revoked after the unlink commits

The decisions below concern this page alone.

### The state token is kept in the database

**Context:** The plan notes that the key-value backend suits `oauth_state`, because an entry there expires by itself. A token kind names one backend when it is declared, before `Boot` knows whether a key-value storage exists.

**Options considered:**

- *The key-value backend.* No row outlives its sign-in. `Boot` fails for an application without a key-value storage.
- *The database backend.* The plugin works wherever core does. Used and expired rows stay, since nothing purges tokens.
- *An option.* Each application picks. One more setting, for a problem that a purge of tokens solves for every kind.

**Decision:** the database backend.

**Revisit if:** the rows become a problem although the application runs `Store.Purge`. Since the decision, `Store.PurgeExpiredTokens` removes the used and expired state tokens, and `Purge` runs it when `TokensBefore` is set.

### Handlers on the after point do not get the URL or the binding value

**Context:** `core.WithLifecycle` hands the flow's result to the after point as it is. `Begin`'s result holds the authorization URL, which holds the state, and the binding value. Hook handlers are planned to be reachable in other processes, as `service_ready_components.md` describes.

**Options considered:**

- *`WithLifecycle`, with the full result.* The shortest code, and what the sign-in points do with a session token. Every handler and every forwarder then holds what finishes the sign-in.
- *Write the three dispatches out in `Begin`, and give the after point a copy without the two fields.* About fifteen lines that repeat `WithLifecycle`. A handler learns the provider, the transaction's id, and the expiry.

**Decision:** the copy. `Begin` calls `AsOperation`, `RunBefore`, `FailIfRejected`, and `RunAfter` itself.

**Revisit if:** a second flow needs the same, and `WithLifecycle` gets a way to say what the after point receives.

### `Store.Seal` and `Store.Open` are exported

**Context:** The verifier has to be sealed before it goes into the token's metadata. The store's sealing was private, and its form (`v<key version>:<base64>`) is what a re-encryption sweep selects on.

**Options considered:**

- *Repeat the form in the plugin, over `ac.Crypto.AtRest`.* No change to the store. Two places then define what a sealed value looks like.
- *Package functions that take an `Encryptor`.* Usable without a store. A plugin has the store at hand, and would have to pass the same encryptor the store already holds.
- *Two methods on `Store`.* One form, one encryptor, and nothing new to configure.

**Decision:** `Store.Seal` and `Store.Open`. A plugin with a secret column of its own uses the same two methods.

**Revisit if:** code without a store needs to seal a value.

### The checks that need no write run before the consume

**Context:** A state has to be single use, and the consume is what makes it so. The state travels in two URLs, so more people can read it than can finish the sign-in.

**Options considered:**

- *Consume first, then check.* One read of the token. Any request with a valid state ends the sign-in, whether or not it has the binding value.
- *Read, check, then consume.* Two reads. A request without the binding value changes nothing. The checks run on a token that may be consumed a moment later, which the consume itself catches.

**Decision:** read, check, then consume. `Complete` hands the token it read to the flow, so the flow does not read it a second time.

**Revisit if:** the token's metadata can change after it is issued. The checks would then have to run on what the consume returns.

### A new user's sign-up is a nested operation with a veto-only payload

**Context:** A first sign-in creates a user. Handlers and counters for sign-ups are attached to `auth.signUp.*`, which the email/password plugin fires.

**Options considered:**

- *Create the user inside the sign-in and fire no sign-up point.* Less code. A handler that keeps a domain out, a welcome email, and the sign-up counter would all miss these users.
- *Fire `auth.signUp.*` with a payload a handler can rewrite, as for an email sign-up.* One contract for both. A handler could then change the email the provider reported.
- *Fire `auth.signUp.*` with a veto-only payload.* A handler can refuse and can read the profile. The payload has `method` and no `password`, so a handler written for email sign-up has to allow for that.

**Decision:** the veto-only payload, in an operation nested under the sign-in. A refused sign-up fires `auth.signUp.failed` and then `auth.signIn.failed`: both operations failed.

**Revisit if:** applications need to complete a new user's profile at this point. A data hook on `data.user.beforeCreate` already can.

### A sign-up that loses a race is resolved once more

**Context:** Two callbacks of one new person can both find no account and no user, for example from two tabs. The second insert fails on a unique index.

**Options considered:**

- *Return the store's error.* No code. The loser gets a `409` with the store's code for a sign-in that should have worked.
- *Look again, once.* By then the winner has committed. The loser signs in the winner's user, or is refused with `account_not_linked` when the winner was a sign-up with the same email by another way.

**Decision:** look again, once. A second duplicate is returned as it is.

**Revisit if:** the store gains a retry for writes that lose a race.

### One binding cookie per sign-in

**Context:** A user can start two sign-ins in one browser, from two tabs or with a second click.

**Options considered:**

- *One cookie for all sign-ins.* One name. The second sign-in overwrites the first one's value, and completing the first fails.
- *A cookie per sign-in, named after the state.* Each sign-in finds its own. A browser keeps a cookie for every sign-in that was started and not completed, until it expires.

**Decision:** a cookie per sign-in. The name has 16 hex characters of the state's SHA-256, which the complete route computes from the state in the body.

**Revisit if:** applications report hitting a browser's limit on cookies per host.

## Deferred

The items that remain:

- `Deferred:` one refresh per account across replicas. See [Handing out an access token](oauth_tokens.md#handing-out-an-access-token).
- `Deferred:` revoking the tokens of a user that `Store.DeleteUser` deletes. See [Revoking at an unlink](oauth_tokens.md#revoking-at-an-unlink).
- `Deferred:` renewing the tokens of a linked provider without a sign-in. A user whose tokens can't be used any more signs in with the provider again, and a link of a provider the user has an account at is refused.
