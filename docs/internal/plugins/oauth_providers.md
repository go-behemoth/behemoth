# OAuth plugin: the built-in providers

`Options.Providers` is a list of `ProviderConfig`, which is data. `Init` turns each into a `Provider` with `newBuiltinProvider`, and checks the result like an application's provider in `Options.CustomProviders`: the ids of both lists share one namespace.

| Kind | Type | Protocol | User from |
| --- | --- | --- | --- |
| `oidc` | `oidcProvider` | OpenID Connect, endpoints from discovery | the ID token, then the userinfo endpoint when the token has no email |
| `google` | `oidcProvider` with Google's issuer | OpenID Connect | the ID token. `iss` may be `https://accounts.google.com` or `accounts.google.com`. |
| `github` | `githubProvider` | OAuth 2.0, fixed endpoints | `GET /user` and `GET /user/emails` |

What `newBuiltinProvider` refuses, each as a configuration error from `Boot`:

- a kind it does not know, a missing client id, and a `KindOIDC` provider without an id or an issuer
- a missing client secret for Google and GitHub, and a source whose current secret can't be read
- an issuer that is not `https` (or `http` on a loopback address), or has a query, and an issuer set for Google or GitHub
- scopes without `openid` for an OpenID Connect kind

`Init` calls no provider. Discovery and the key set are fetched at the first sign-in, so a provider that is down fails sign-ins and not the boot.

## The calls to a provider

`providerHTTP` makes every call, with `Options.HTTPClient`, or else `AuthContext.HTTPClient`, the client `Boot` builds from `BootConfig.Outbound`. The rules are the ones `outbound` gives every outbound call (ADR-0003, [`../http/outbound.md`](../http/outbound.md)):

| Rule | Where | Why |
| --- | --- | --- |
| 10-second timeout, by default | `outbound.NewClient` | a provider that hangs holds a sign-in request |
| no redirect followed, by default | `outbound.NewClient` | the code exchange sends the code, the verifier, and the client secret, and they go only to the configured endpoint |
| at most 1 MiB read of an answer | `outbound.GetJSON`, `outbound.PostForm` | a hostile or broken endpoint can't make the plugin read without end |
| `User-Agent: behemoth`, unless configured | `outbound.NewClient` | GitHub's API refuses a request without one |
| a span per call, `behemoth.outbound.request` | `outbound.NewClient` | a slow provider shows in the trace of the sign-in |
| the request's context | every call | a client that disconnects cancels the call |

A client in `Options.HTTPClient` keeps the rules it was built with. The option's comment asks for one built with `outbound.NewClient`, or one that follows no redirect. `Init` builds a client of its own only for an `AuthContext` that `Boot` did not build, which has no `HTTPClient`.

`requestTokens` is the one request to a token endpoint, for the code exchange (`redeemCode`) and for a refresh (`refreshTokens`). It refuses with `ErrExchangeRefused` an answer that names an OAuth error, whatever its status: GitHub answers a refused code with `200`. Any other answer without an access token is a failure of the system. `authenticate` adds the client's credentials, to a token request and to a revocation: HTTP Basic (id and secret form-encoded first, RFC 6749 section 2.3.1), the form, or the id alone for a public client. `authMethod` picks Basic unless the discovery document lists only `client_secret_post`. GitHub always gets the form. The client secret is read from its source for every request.

`tokenResponse.tokens` turns an answer into `Tokens`, with the lifetimes counted from the provider's clock. A lifetime is a JSON number or a string of digits (`seconds`), and anything else, or one past an int32 of seconds, reads as unknown and does not fail the answer: a provider that writes `expires_in` oddly still signs users in.

`revokeToken` posts a token to a revocation endpoint (RFC 7009), with its type as `token_type_hint`, and takes any `2xx` as a success: the endpoint answers `200` for a token it does not know as well. `revocable` picks the token: the refresh token, whose revocation ends the grant at most providers, else the access token.

## The OpenID Connect provider

`oidcProvider` keeps the discovery document on the value, under its mutex, and a `crypto.CachedKeySet` for the document's `jwks_uri`, which has a mutex of its own:

| Cache | Fetched | Refetched |
| --- | --- | --- |
| discovery document | at the first sign-in | after `discoveryTTL`, 24 hours |
| key set | at the first ID token | after `keysTTL`, one hour, or when a token names a key the set lacks and the last fetch is older than `keyRefetchInterval`, one minute. While the set can't be fetched, its keys are used for `crypto.DefaultKeySetMaxStale`, one hour, past `keysTTL`. |

`document` builds the key set when the document is fetched, and keeps it, with its keys, while a new document names the same `jwks_uri`. The cache rules are those of [`../crypto/key_sets.md`](../crypto/key_sets.md#the-cached-key-set).

A replica keeps its own caches. That is fine: they hold what the issuer publishes, and a replica that fetches later sees the same.

The document is refused when its `issuer` is not exactly the configured one (OpenID Connect Discovery, section 4.3), or when the authorization, token, key set, userinfo, or revocation endpoint fails `outbound.CheckURL`. A failure here is a failure of the system.

`Refresh` posts the refresh token to the document's token endpoint, authenticated like the code exchange, and drops an ID token in the answer: the plugin keeps the one of the sign-in, which it checked. `Revoke` posts to the document's `revocation_endpoint` (RFC 8414), authenticated by `revocation_endpoint_auth_methods_supported`, and does nothing for a document that names none.

`authParams` are parameters of the authorization URL besides the protocol's, and never replace one of the protocol's. A Google provider whose tokens are stored has `access_type=offline` there: Google issues a refresh token only to a client that asks for offline access, and ignores the scope `offline_access`.

`Exchange` checks, in this order:

| Check | Refusal |
| --- | --- |
| the `iss` parameter is the issuer, when one was sent; and one was sent, when the document says the issuer sends it (RFC 9207) | `ErrExchangeRefused` |
| the code is redeemed (`redeemCode`) | `ErrExchangeRefused` for an OAuth error |
| the answer has an ID token | a failure of the system |
| `verifyIDToken`, through `crypto.VerifyJWT`: the signature with an algorithm of `signingAlgs` and a key of the set; `aud` has the client id; `exp` is required, and `exp` and `iat` are checked with one minute of leeway; `iss` is one of the provider's issuers. Then the rules of OpenID Connect: `azp` is the client id when there is one or several audiences; `nonce` is the sign-in's; `sub` is not empty. | `ErrExchangeRefused`, wrapping the `CategoryToken` error of `VerifyJWT`. Any other error of `VerifyJWT`, such as a key set that can't be fetched or has no usable key, is a failure of the system. |
| without an email in the token: the userinfo endpoint's `sub` is the token's | `ErrExchangeRefused` |

`signingAlgs` holds the RSA, RSA-PSS, and ECDSA algorithms, and `VerifyJWT` refuses every symmetric one anyway. A key's own algorithm, and its type, have to fit the token's (`fits`), so an HMAC token would fail twice: no HMAC algorithm is allowed, and no symmetric key is ever in the set.

The set comes through a `keysource.JWKSet` on the plugin's client, and `crypto.ParseJWKSet` decides which keys are kept. An Ed25519 key can be in the set, but no ID token is accepted with `EdDSA`, since `signingAlgs` does not list it. A set without a usable key is `keysource.ErrNoUsableKey`, a failure of the system, and not a refused token: no ID token could be checked with it.

An ID token without a `kid` is checked against every key of the set that fits its algorithm (`AllowMissingKID`). The plugin's rule before `VerifyJWT` accepted one only when exactly one key fitted, which refused every such token while a provider published two keys of one type.

`email_verified` counts as true when it is the boolean `true` or the string `"true"`. Some providers send the string.

## The GitHub provider

`githubProvider` redeems the code at `https://github.com/login/oauth/access_token`, then calls `GET /user` and `GET /user/emails` with the access token:

- The subject is the numeric `id`, as a string. A login can be renamed, and the old one taken by somebody else.
- The email is the primary address, and only when GitHub verified it. The other addresses are ignored. Without the `user:email` scope, `/user/emails` answers `404`, and the identity has no email.
- GitHub names no issuer, so an `iss` parameter is not checked.
- GitHub separates scopes with commas. `githubTokens` turns them into the spaces of OAuth 2.0.
- Only a GitHub App's user tokens expire. They come with a refresh token, which `Refresh` redeems at the same token endpoint, and which GitHub replaces at every refresh. An OAuth App's tokens never expire and have none.
- `Revoke` deletes the application's grant (`DELETE /applications/{client_id}/grant`), with the client id and secret as Basic credentials and an access token of the user in the body. That ends every token GitHub issued the application for the user. GitHub refuses an access token that expired, so a GitHub App's grant can stay behind when its access token expired before the unlink.

The ID token's `at_hash` is not checked. In the code flow the ID token comes from the token endpoint over TLS, and OpenID Connect Core makes the check optional there.

A Microsoft endpoint for several tenants publishes a discovery document whose `issuer` holds a `{tenantid}` placeholder. The exact comparison refuses it, so such a provider works only with the endpoint of one tenant.

## Design decisions

### The client secret is a `SecretSource`, read for every exchange

**Context:** A client secret is a secret, which `service_ready_components.md` keeps out of the options. The core already has `SecretSource`, built for versioned keys: a map of secrets and the current version.

**Options considered:**

- *A string field.* Simple. It ends up in a configuration file and is printed with it.
- *A source of its own, with one value.* A new interface for one use.
- *`SecretSource`, using its current secret.* The type that a file or environment source implements anyway. A source with one entry is a little verbose.

**Decision:** `SecretSource`. `Init` reads it once to fail early, and every code exchange reads it again, so a rotated secret takes effect at once.

**Revisit if:** sources that are slow to read appear. The exchange would then cache the secret for a short time.

### An unknown key is fetched at most once a minute

**Context:** An issuer rotates its keys, and the key set is cached. A token that names a key the cache lacks is either newly signed or forged.

**Options considered:**

- *Fetch the set for every unknown key.* A rotation is picked up at once. Anybody can make the plugin call the issuer by sending tokens with made-up key ids.
- *Fetch on a schedule only.* No call can be caused from outside. A rotation fails sign-ins until the next fetch.
- *Fetch for an unknown key, at most once a minute, and every hour anyway.* At most one call a minute can be caused, and a rotation fails sign-ins for a minute at most.

**Decision:** the third. Issuers publish a new key before they sign with it, so in practice the hourly fetch already has it.

**Revisit if:** an issuer rotates without publishing ahead, and the minute shows up as failed sign-ins.

### GitHub's subject is its numeric id, and its email is the primary verified address

**Context:** GitHub has no ID token. Its API returns a login, a numeric id, and a list of addresses.

**Options considered:**

- *The login as the subject.* Readable. A renamed login can be taken by somebody else, who would then sign in to the first user's account.
- *The numeric id as the subject.* It never changes.
- *For the email, the public address on the profile.* One call less. Whether GitHub verified it is not part of that answer.
- *For the email, the primary address from `/user/emails`, when it is verified.* One more call, and the `user:email` scope. The address is one GitHub verified.

**Decision:** the numeric id, and the primary verified address. A user whose primary address is not verified has no email, and a first sign-in is refused with `email_not_provided`.

**Revisit if:** users with a verified address that is not primary are refused in practice. Another verified address could stand in.
