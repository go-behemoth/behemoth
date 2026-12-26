# OAuth plugin: provider tokens

This page explains how the plugin stores a provider's tokens, when it writes them, how `AccessToken` hands out a valid one, and when they are revoked. The tokens are sealed, as [`sealed_columns.md`](../models/sealed_columns.md) explains.

For a provider in `Options.StoreTokens`, the tokens of an exchange go into the account's columns: `access_token`, `refresh_token`, and `id_token`, which the store seals, `access_token_expires_at`, `refresh_token_expires_at`, and `scope`. For any other provider they are dropped. `p.storeTokens` holds the set.

## When they are written

| Moment | Write | Function |
| --- | --- | --- |
| sign-up of a new subject | the new account, with the tokens | `signUpBody` (`newAccount`) |
| sign-in of a known subject | the account's tokens become the new ones (`issuedChanges`) | `keepTokens` |
| sign-in with a provider that is not in the set | the account's tokens are removed, when it holds any (`noTokens`) | `keepTokens` |
| link, and link by a verified email | the new account, with the tokens | `attach`, `autoLinkBody` (`newAccount`) |
| refresh | the refreshed tokens (`issuedChanges`) | `refresh` |
| refresh token the provider refused | every token removed (`noTokens`) | `forgetTokens` |

`issuedChanges` replaces the access token and its expiry, and keeps what the provider did not issue again:

- A refresh token, with its expiry: Google issues one at the first consent only, and most providers keep the refresh token at a refresh.
- The ID token: a refresh issues none that the plugin checked, and the built-in providers drop the one a refresh answers with.
- The scope: an answer without one leaves the granted scope as it was (RFC 6749, section 5.1). The built-in providers fill in the requested scope when the answer to a code exchange names none.

A provider whose `Exchange` gives no access token leaves the stored tokens as they are at a sign-in. Expiries are stored in UTC.

## Handing out an access token

`Plugin.AccessToken` runs these steps:

| Step | What | On failure |
| --- | --- | --- |
| 1 | `Access.RequireUser(oauth_token:read)`. A system caller acting for the user passes. | the error of `Access` |
| 2 | the provider is configured, and in the set | a validation error, or a configuration error |
| 3 | `accountAt`: the user's account at the provider | `provider_not_linked` |
| 4 | the access token is usable: it is there, and expires more than `accessTokenLeeway` (a minute) from now, or has no expiry | |
| 5 | otherwise, `refresh`, through `p.refreshes`, a `singleflight.Group` keyed by the account's id | see below |

`refresh` reads the account again first, since a refresh may have finished while the call waited. It then needs a refresh token that has not expired and a provider that implements `Refresher`, or it answers `provider_token_unavailable`. A refusal of the provider (`ErrExchangeRefused`) goes to `forgetTokens`, which reads the account once more: another replica may have refreshed it with a refresh token the provider rotated. When the account still has no usable access token, its tokens are removed, so the next call answers at once without asking the provider. A failure of the system changes nothing.

Invariants:

- One refresh per account at a time, within a process. A provider that rotates refresh tokens refuses the second of two refreshes that use the same one. The shared call runs with `context.WithoutCancel`, so a caller that gives up does not fail the others. The HTTP client's timeout bounds it.
- A token is never in a hook payload, an audit event, or a log line. The account rows that data hooks see are sealed by the store, and no result the plugin hands to a point carries a token.
- No route hands out a token. `AccessToken` is a flow for the application's server.

Two replicas can refresh one account at the same moment. With a provider that rotates refresh tokens, one of them is refused, and `forgetTokens` finds the other's tokens. A provider that also revokes the token family when a refresh token is used twice ends both. `docs/ongoing.md` has the entry.

## Revoking at an unlink

`unlinkBody` calls `revokeTokens` with the account it removed, once the transaction has committed. `revokeTokens` does nothing for an account without tokens, or a provider that is not a `Revoker`. It calls `Revoke` with `context.WithoutCancel`, so a client that disconnects does not leave the grant behind, and logs a failure as a warning: the account is gone, and the unlink stands.

`Store.DeleteUser` deletes the user's accounts in its transaction, and revokes nothing at the providers.

## Design decisions

### Tokens are stored per provider

**Context:** The plan makes storing the provider's tokens an option, off by default. An application that calls one provider's API often signs users in with others too.

**Options considered:**

- *One switch for every provider.* Simple. An application that needs GitHub's API also holds its users' Google tokens, which the default exists to avoid.
- *A field of `ProviderConfig`.* Next to the provider's other settings. A provider in `CustomProviders` has no config to carry it.
- *A list of provider ids in `Options`, like `LinkByVerifiedEmail`.* One form for both kinds of provider, and data.

**Decision:** the list, `StoreTokens`.

**Revisit if:** a provider needs settings of its own about its tokens. Both lists would then move into one per-provider form.

### `AccessToken` has no route

**Context:** The plan asks for a flow that hands the application a valid access token. A route would hand it to the application's pages.

**Options considered:**

- *A route for the signed-in user.* A page can call the provider from the browser. A script on the page then holds a credential of the user's provider account, the way the cookie deliveries keep the session token from scripts.
- *A flow only.* The application's server calls the provider, and a page asks that server. A later standalone service exposes the flow to other servers, not to browsers.

**Decision:** a flow only.

**Revisit if:** applications need to call a provider from the browser with the user's token.

### An access token is refreshed when it is asked for

**Context:** An access token expires, an hour after it was issued at many providers.

**Options considered:**

- *A job that refreshes tokens before they expire.* A token is always valid when asked for. It refreshes tokens nobody uses, needs a schedule, and runs on every replica, which `service_ready_components.md` asks a component to leave to its owner.
- *A refresh inside `AccessToken`.* Only tokens in use are refreshed, and nothing runs in the background. The first call after an expiry waits for the provider.

**Decision:** inside `AccessToken`, a minute before the expiry.

**Revisit if:** the wait for the provider shows in the application's requests.

### One refresh per account within a process, and a second look across replicas

**Context:** Calls that find one account's token expired at the same moment would each refresh it. A provider that rotates refresh tokens accepts the first refresh and refuses the others.

**Options considered:**

- *No coordination.* Every caller but one fails when the provider rotates.
- *`singleflight` in the process, and a second read after a refusal.* Calls in one replica share a refresh. A call refused across replicas finds the tokens the other replica stored. A provider that revokes the token family when a refresh token is used twice still ends both.
- *A lock in the database.* One refresh across replicas. It needs a lease on the account, a column or a table core does not have, and a wait for its holder.

**Decision:** the second.

**Revisit if:** applications run several replicas with a provider that detects a reused refresh token. `docs/ongoing.md` has the entry.

### Refresh and revocation are optional interfaces

**Context:** The built-in providers can refresh and revoke tokens. An application's provider may or may not.

**Options considered:**

- *Methods of `Provider`.* Every provider has them. A provider written before them stops compiling, and one that can't revoke writes an empty method.
- *Optional interfaces, found with a type assertion.* Nothing breaks. A provider without them is neither refreshed nor revoked, and `AccessToken` answers `provider_token_unavailable` once its token expires.

**Decision:** optional interfaces, `Refresher` and `Revoker`.

**Revisit if:** a provider's author misses them, because a method with the wrong signature compiles and is never called.
