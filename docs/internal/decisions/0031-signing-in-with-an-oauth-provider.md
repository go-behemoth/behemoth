# 0031. Trust an OAuth provider for the identity only, unless the application says more

- **Status:** Proposed
- **Date:** 2026-12-26. Each decision was made earlier, when its component was built.
- **Affects:** `plugins/oauth`, `accounts`

## Context and problem

A user signs in with an account at a provider such as Google or GitHub. The provider says who the user is, and sometimes an email address. The plugin has to match that identity to a user, finish the sign-in for every kind of client, and decide what to keep.

This record holds the decisions about linking, the callback, the stored tokens, and how a provider is configured. [`oauth.md`](../plugins/oauth.md) describes the plugin, and [`plans/oauth.md`](../plans/oauth.md) the plan it was built from.

## Decision drivers

In priority order:

1. No sign-in opens an account of someone else.
2. An application holds no credential it didn't ask for.
3. The flow works under every token delivery and from code.
4. A provider that is down affects only the users of that provider.

## Decisions

### Linking is explicit by default

**Context:** A user who signed up with a password later signs in with a provider that reports the same email. `Complete` has to decide whether that is the same person.

**Options considered:**

- *Auto-link on a matching email.* No extra step for the user. An unverified email on either side is an account takeover.
- *Auto-link when both emails are verified.* Closes both takeovers. Every enabled provider can then open any account with a matching address, and a reassigned address passes the check.
- *Explicit linking only.* The user proves control of the existing account by signing in to it. A user who forgot how they signed up gets a refusal first, and an application that trusts its provider has no way to skip the step.
- *Explicit by default, with auto-link as an option per provider.* The application decides which providers it trusts that far. The option needs a clear description of what it trades away.

**Decision:** Chosen - explicit by default. Auto-link is an option per provider, off unless the application turns it on, and it requires a verified email on both sides.

**Revisit if:** applications report that the `account_not_linked` refusal turns users away, and most of them turn auto-link on for the same providers.

### Provider tokens are not stored by default

**Context:** `accounts` has sealed columns for an access token, a refresh token, and an ID token. Signing in needs only the identity. An application that calls the provider's API on the user's behalf needs the tokens later.

**Options considered:**

- *Always store them.* The application can call the provider at any time. Every application then holds credentials for its users' provider accounts, including those that only wanted sign-in.
- *Never store them.* Nothing to steal, refresh, or revoke. An application that needs the provider's API has to build its own storage around the plugin.
- *An option, off by default.* An application that only wants sign-in holds nothing worth stealing. One that needs the tokens opts in, and takes on refresh and revocation with it.

**Decision:** Chosen - an option, off by default.

**Revisit if:** most applications turn the option on. The cost of the default is that tokens of earlier sign-ins are gone: users have to sign in again before the application can call the provider for them.

### The provider redirects to a page of the application

**Context:** The provider sends the browser to a redirect URI with the authorization code. Something has to receive that request and finish the sign-in. `http_contract.md` says that every flow is a JSON call, that no route redirects a browser, and that a sign-in route answers through `WriteSignIn`.

**Options considered:**

- *A callback route of Behemoth that redirects.* The application builds no page. The route is a `GET` that signs the user in, and it can deliver a session only by cookie. The header and body deliveries then need a single-use handoff code that the client redeems, with a verifier of its own. A failure reaches the application as a query parameter and not as a typed error. A wrapper for another transport still depends on this HTTP route.
- *A page of the application that posts the code and the state.* The route answers through `WriteSignIn` under every delivery, a failure is a typed error, and a gRPC wrapper can expose both flows. Each application builds the page, and the redirect URI becomes an option. The code passes through the page's scripts, and a provider that posts the callback reaches the application and not Behemoth.

**Decision:** Chosen - a page of the application that posts the code and the state. An earlier plan to support only the cookie delivery in the first version is dropped with it. That limit came from the handoff code, which this design does not need.

**Revisit if:** applications without a front end of their own need the flow. A callback route that redirects can then be added as a second HTTP wrapper over the same `Complete`.

### A provider that returns no email is refused

**Context:** Some providers return no email for some users. A GitHub user can keep every address private, for example. `users.email` is unique and not nullable, and core writes an empty email as `""`, so the unique index allows one such user at most. The magic link, email verification, and password reset flows all assume an address.

**Options considered:**

- *Refuse the sign-in with a typed error.* No change to core. A user without a public address at the provider can't sign in until they share one.
- *Create a user without an email.* Nobody is turned away. Core needs a nullable email and a rule for every flow that sends mail.

**Decision:** Chosen - refuse the sign-in, with an error code of its own.

**Revisit if:** core supports a user without an email. The phone number plugin has the same need, for a sign-up with a phone number alone.

### One redirect URI per provider, derived from `CallbackURL`

**Context:** A redirect URI per provider is the control against provider mix-up: finishing a sign-in can compare the page a code arrived at with the provider the state names. The application also needs a page for the provider to send the browser to.

**Options considered:**

- *A redirect URI in each provider's own configuration.* Any shape of URL works. The plugin can't know the URI of a provider an application implements, and nothing stops two providers from sharing one.
- *One `CallbackURL`, with the provider's id as a query parameter.* One page for the application. The id then shares the query with the `code` and the `state` the provider adds, and `CallbackURL` could no longer be required to have no query.
- *One `CallbackURL`, with the provider's id appended as a path segment.* One option, one route with a parameter in the application, and the URIs can't collide because the ids can't. The application's route has to have that shape.

**Decision:** Chosen - one `CallbackURL`, with the provider's id as a path segment. `oauth.RedirectURI` returns the URI, so an application registers the same string the plugin sends.

**Revisit if:** an application can't serve `<CallbackURL>/<id>`, for example because a provider's console accepts one fixed URI that is already in use.

### The binding value follows the session token

**Context:** A started sign-in hands the client a binding value that it shows again at completion. A browser client of the cookie deliveries should not be able to read it from a script, and a client without cookies has nowhere else to keep it.

**Options considered:**

- *Always a cookie.* One behavior. A native application, whose callback runs in the system browser, does not have the cookie when it completes the sign-in.
- *Always the body.* One behavior. A script on the page can read a value that an `HttpOnly` cookie would keep from it, which the cookie deliveries exist to avoid.
- *The way the session token travels.* A client that already handles the session token one way handles the binding value the same way. The plugin needs to know the delivery.

**Decision:** Chosen - the way the session token travels. `Boot` puts the session settings on `AuthContext` as `SessionConfig`. The settings and not only the transport, because the cookie also needs the session cookie's `SameSite` and `Secure`.

The settings have since moved with the HTTP side of the session manager to the token carrier, as this decision expected. The handlers read them from `rctx.TokenCarrier.Config()`, and the transport is now called the delivery. See [ADR-0028](0028-delivering-the-session-token.md).

### One error code for a refused callback

**Context:** A callback can be wrong in several ways: the state, the binding value, the provider, or the code. A client does the same thing for all of them: it starts the sign-in again.

**Options considered:**

- *A code per cause.* A developer sees at once what failed. The answer also tells a caller without the binding value that the state it tried is valid.
- *One code.* The response says nothing about which part was wrong. The cause is in the audit event and the log.

**Decision:** Chosen - one code, `invalid_oauth_callback`, as the magic link plugin answers every refused link with `invalid_magic_link`. `account_not_linked` and `email_not_provided` have their own, because the user has to do something different for each.

**Revisit if:** client developers can't find the cause of a refusal in practice.

### Built-in providers are data, and the application's providers are a second list

**Context:** `service_ready_components.md` asks for a data form next to an option that is an interface. `Options.Providers` was a list of `Provider` values, which a configuration file can't hold.

**Options considered:**

- *Constructors, such as `oauth.Google(cfg)`, that return a `Provider`.* Short in Go. A configuration file still can't name a provider, and a service would have to map each kind to a constructor itself.
- *A second option for the data, next to `Providers`.* No rename. The common case gets the longer name.
- *`Providers` for the data, and `CustomProviders` for the application's own.* The common case reads naturally. The plugin's earlier `Options.Providers` changes type, which a `v0.x` release can still do.

**Decision:** Chosen - `Providers []ProviderConfig` and `CustomProviders []Provider`.

**Revisit if:** a kind needs a setting that is code, such as a function. It would get a data form of its own.

### Discovery happens at the first sign-in, not at `Boot`

**Context:** An OpenID Connect provider is described by its issuer, and its endpoints come from a document on the network.

**Options considered:**

- *Fetch at `Init`.* A wrong issuer fails the boot, where `service_ready_components.md` wants a wrong value to fail. A provider that is down also fails the boot, and with it every other way to sign in.
- *Fetch at the first use, and keep it.* The boot does not depend on the provider. A wrong issuer shows up at the first sign-in, as a failure of the system.

**Decision:** Chosen - fetch at the first use, and keep the document. `Init` checks everything it can without the network: the issuer's form, the client id, the secret.

**Revisit if:** applications ask for a check at start. A method that fetches every provider's document could be called by the application after `Boot`.

### A user has one account per provider

**Context:** `accounts` is unique on `(provider_id, account_id)`, so two users can't share a provider account. Nothing stopped one user from having two accounts at one provider, such as a personal and a work GitHub account.

**Options considered:**

- *Several per provider.* A user links every account they have. An account row has no email or name of the provider's, so a list can't tell two of them apart, and an unlink has to name the account by an id the client has no use for. A flow that returns a valid access token for a provider would have to pick one.
- *One per provider.* An unlink and an access token name the provider. A user who wants the other account unlinks the first.

**Decision:** Chosen - one per provider, refused with `provider_already_linked` when a link starts and when it completes. The rule is the plugin's and not a unique index, so two links of different subjects at one provider, completed at the same moment, can both pass.

**Revisit if:** applications need several accounts at one provider. A unique index on `(user_id, provider_id)` for the provider accounts would also close the race.

### The tokens are revoked after the unlink commits

**Context:** An unlink removes the account and its tokens. The grant at the provider stays unless the tokens are revoked there.

**Options considered:**

- *Revoke before the delete, and refuse the unlink when the revocation fails.* The grant never outlives the account. A provider that is down keeps users from unlinking, and a delete that is then refused, as the last way to sign in, leaves an account whose tokens are revoked.
- *Revoke after the commit, best effort.* The unlink works whatever the provider does. A failed revocation leaves the grant at the provider, with nothing left in the database to revoke it with later.

**Decision:** Chosen - revoke after the commit, with a failure logged as a warning.

**Revisit if:** applications need to know that a revocation failed, to send the user to the provider's settings. The result could say so.

## Consequences

Gains:

- A matching email address alone never opens an account.
- An application that only wants sign-in stores no provider token.
- Every failure is a typed error.
- A configuration file can name a provider.

Costs and risks:

- A user with a password signs in once before the provider can be linked.
- Each application builds the page that posts the code and the state.
- A user whose provider shares no email address can't sign in.
- A wrong issuer shows at the first sign-in, and not at `Boot`.

## Invariants

- Automatic linking requires a verified email address on both sides. Without that, an unverified address takes over an account.
- Each provider has a redirect URI of its own. The plugin compares the page a code arrived at with the provider the state names, and a shared URI would let one provider's code pass for another's.
- A refused callback answers with one code. A code per cause would tell a caller without the binding value that its state is valid.

## References

- [ADR-0028](0028-delivering-the-session-token.md): the deliveries of the session token
- [`service_ready_components.md`](../guidelines/service_ready_components.md)
