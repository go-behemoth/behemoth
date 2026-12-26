# OAuth plugin: linking

This page explains how a user links a provider account to an existing one, how a link is completed, and how `Unlink` and `Accounts` work. [`oauth.md`](oauth.md) covers the sign-in, whose steps a link shares.

## Completing a link

`finishLink` runs for a state whose intent is `link`. It checks the caller first, before any point fires, as every self-service flow does: `Access.RequireUser(oauth_account:manage)`. A caller who is not signed in gets the session error of its credential, and a link's points don't fire for it. It then publishes the state's user under `HookValueUserID`, and calls `completeLinkBody`, wrapped with the plugin's three link points:

| Step | What | On failure |
| --- | --- | --- |
| 1 to 3 | `check`, as for a sign-in | `Fail(auth.oauth.linkFailed)` with the sign-in's codes |
| 4 | the caller's session is the token's `session_id`, and the caller is the token's subject | `Fail` with `oauth_session_mismatch` |
| 5 to 7 | `redeem`: the consume, the exchange, and the subject, as for a sign-in | `Fail` with `invalid_oauth_state` or `oauth_exchange_refused`. A failure of the system is returned. |
| 8 | `attach`: refuse a provider account that has a user, and a provider the user has an account at; then create the account | `Fail` with `provider_account_taken` or `provider_already_linked`, and a conflict with that code |
| 9 | return a `*LinkResult` with `By: "user"` | |

Every `Fail` of steps 1 to 7 answers with `invalid_oauth_callback`, and names the state's user as the subject. The payload on `auth.oauth.beforeLink` is `userID`, `provider`, and `by`, and it is veto only.

`attach` creates the account after its two lookups. A duplicate key on `(provider_id, account_id)` means a concurrent link or sign-in wrote the provider account between them. `attach` then runs once more, and its lookups say which conflict it lost to.

Invariants:

- The link attaches to the state's user, never to the caller. The caller has to be that user, in the session that started the link. If a link attached to whoever completes it, a callback forged with the attacker's state and code would attach the attacker's provider account to a victim who is signed in.
- Steps 1 to 4 come before the consume. A request from another session leaves the state usable, as a wrong binding value does.
- Revoking a session stops the links started in it. The caller check and step 4 need that session to be valid at the completion. Somebody who held a stolen fresh session long enough to start a link loses it when the user signs out everywhere.
- Freshness is checked when a link starts, not when it completes. The user may spend longer at the provider than `SessionConfig.FreshAge` leaves, and the state ties the completion to the fresh session that started it.
- A link creates no session and writes nothing to the user. The provider's email and profile are not read.

## Unlinking

`Plugin.Unlink` checks the caller (`Access.RequireFreshUser(oauth_account:manage)`) and the provider's id, publishes the user and the provider in `Values`, and calls `unlinkBody`, wrapped with the three unlink points:

| Step | What | On failure |
| --- | --- | --- |
| 1 | find the user's account at the provider (`accountAt`) | `Fail(auth.oauth.unlinkFailed)` with `provider_not_linked`, and a conflict with that code |
| 2 | `Store.DeleteAccountIf`: in one transaction, lock the user's accounts, delete this one, and list the others | a `NotFound` is `provider_not_linked`: a concurrent unlink removed the account |
| 3 | in the same transaction, `canSignInWith` on what is left: a credential account with a password hash, or an account at a configured provider | roll back, and `Fail` with `last_sign_in_method` |
| 4 | return an `*UnlinkResult` | |

Two unlinks of one user at the same moment run one after the other, so they can't remove the user's last two accounts together. [`../models/accounts.md`](../models/accounts.md#what-each-store-operation-does) explains the lock.

`canSignInWith` sees accounts only. A magic link signs in any user by email, and the phone number plugin signs in by a code to a verified number, without an account row, so a user who can sign in that way is still refused the unlink of their last provider account.

## Listing

`Plugin.Accounts` checks the caller (`Access.RequireUser(oauth_account:read)`) and returns the user's accounts at the configured providers, oldest first, as `ProviderAccount` values: the provider's id and `created_at`. The subject stays out of the result and of the route's answer. A client has no use for the provider's id of its user, and a field added later breaks nothing.

## Design decisions

### A link completes through `Complete`

**Context:** The provider sends the browser to the same redirect URI for a sign-in and for a link, and the callback page posts what it got. Nothing in the URL tells the page which one it is.

**Options considered:**

- *A complete route and flow for each.* Each answers in one shape. The callback page has to remember which one it started, in storage of its own, and a state posted to the wrong route needs a refusal of its own.
- *One flow that reads the intent from the state.* The callback page stays as it is, and the answer says which it was. `CompleteResult` carries a sign-in or a link, and a caller in code checks which.

**Decision:** one flow. The route answers a link with `{"status": "linked", ...}`, the shape of an action, and a sign-in with `WriteSignIn`. `CompleteResult` keeps its embedded `*core.SignInResult`, nil for a link, so the callers that only sign in did not change.

**Revisit if:** callers in code trip over the nil `SignInResult`. A result with two named fields and no embedding makes the choice explicit.

### A link is bound to the session that started it

**Context:** The plan's third rule says that a link carries the session. The binding value already ties the completion to the client that started the link, and the state names the user.

**Options considered:**

- *The user only.* Any session of the user completes the link. A stolen session that started a link keeps it after the user signs out everywhere, for as long as the state lives.
- *The session.* Only the session that started the link completes it, and only while it is valid. A user who signs in again in another tab starts the link again.
- *The session, and fresh at the completion too.* A link that takes longer at the provider than `FreshAge` leaves fails, although the session was fresh when the user asked for it.

**Decision:** the session, fresh at the start only.

**Revisit if:** links completed in another session than the one that started them are refused in practice.

### Unlink counts the accounts it can see

**Context:** The plan says that an unlink keeps the user's last way to sign in. A password and a provider account are rows in `accounts`. A magic link and a code to a phone number sign a user in through other plugins, without a row.

**Options considered:**

- *Count the accounts.* No new contract. A user who signs in by magic link is refused the unlink of their last provider account, although they would not be locked out.
- *Ask each sign-in plugin, through a new core contract* that says whether a user can sign in with it. Exact. A contract between plugins for one check, and a sign-in plugin written later has to implement it or count as no way in.
- *An option that says every user has another way,* for an application with the magic link plugin. Data, and simple. It is right only when the other way is open to every user, which a phone number is not.

**Decision:** count the accounts. The refusal errs on the safe side: it never leaves a user locked out.

**Revisit if:** users who sign in by magic link or phone number ask to unlink their last provider. `docs/ongoing.md` has the entry.

### A link by a verified email fires the link points

**Context:** A sign-in that links by a verified email attaches a provider account to an existing user, the same change as a link the user makes.

**Options considered:**

- *Write the account inside the sign-in, and fire only the sign-in points.* Less code. The audit log has a sign-in and no link, and a handler that watches links misses these.
- *A nested link operation with the link points.* The audit log records the link, and a handler can refuse it, for an administrator's account for example.

**Decision:** the nested operation, like the sign-up of a new user. A refused link fails the sign-in with the handler's error.

**Revisit if:** applications want a refused link to fall back to `account_not_linked`.
