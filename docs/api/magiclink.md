# Magic link

The `magiclink` plugin signs a user in with a link sent to their email address. There is no password. The user asks for a link, opens it, and your page hands the link's token back to Behemoth, which creates the session.

The plugin does not send email. It hands the link to the mail sender you give Behemoth at `Boot`.

## How it works

| Step | Who | What happens |
| --- | --- | --- |
| 1 | client | posts an email to `POST /sign-in/magic-link` |
| 2 | plugin | finds the user, issues a single-use token, and hands the link to your mail sender |
| 3 | you | send the message |
| 4 | user | opens the link, which is a page of your application: `https://app.example.com/auth/magic?token=...` |
| 5 | your page | posts the token to `POST /magic-link/verify` |
| 6 | plugin | consumes the token and creates a session |

The link points at your page and not at Behemoth, and step 5 is a `POST`. Mail scanners and link previews open the links in a message. If opening the link were enough to sign in, the scanner would use it up before the user got to it.

## Setup

Pass the plugin to `Prepare`. It uses the core `users`, `sessions`, and `tokens` tables and has none of its own.

```go
import "github.com/go-behemoth/behemoth/plugins/magiclink"

plugin := magiclink.New(magiclink.Options{
	LinkURL: "https://app.example.com/auth/magic",
})

app, err := engine.Prepare([]core.Plugin{plugin}, engine.PrepareConfig{})
// ...
inst, err := engine.Boot(ctx, app, db, engine.BootConfig{
	Router: httpapi.RouterConfig{TrustedOrigins: []string{"https://app.example.com"}},
	Mail: core.MailConfig{
		Sender: core.MailSenderFunc(func(ctx context.Context, msg core.MailMessage) error {
			return mailQueue.Enqueue(ctx, msg.To, "Your sign-in link", msg.URL)
		}),
	},
	// ...
})
```

The plugin's name is `magiclink` (`magiclink.PluginName`). It works next to the `emailpassword` plugin or without it.

`examples/init` runs the plugin end to end: a sender that prints the link (`mail.go`) and the page the link opens (`pages.go`).

## Options

| Field | File key | Default | Meaning |
| --- | --- | --- | --- |
| `WaitForSend` | `wait_for_send` | false | Whether the request waits for the mail sender. See [Send the link](#send-the-link). |
| `LinkURL` | `link_url` | required | The page of your application the link points to. Absolute, and `https`. Plain `http` works on `localhost` and the loopback addresses, and on any other host only with `AllowInsecureURL`. The plugin adds the token as the `token` query parameter and keeps any query the URL already has. |
| `TTL` | `ttl` | 15 minutes | How long a link works. `TokenConfig.TTLOverrides[core.TokenKindMagicLink]` takes precedence. |
| `RequestLimit` | `request_limit` | 5 per 15 minutes | Link requests allowed per email. See [Rate limits](#rate-limits). |
| `AllowInsecureURL` | `allow_insecure_url` | false | Accepts a `LinkURL` that is plain `http` on any host. Anyone on the network path can then read the token in a link and sign in as the user. It is meant for development, such as a page you open from a phone, and for a network without TLS. The plugin logs a warning at each start while it is set. |
| `LeaveEmailUnverified` | `leave_email_unverified` | false | Set it to stop a verified link from marking the email as verified. See [What a link does](#what-a-link-does). |

In a configuration file, the plugin's section is `magiclink`, and `magiclink.Factory` builds the plugin from it. See [Configuration files](configuration-files.md).

`Options.Validate` returns a configuration error, without a database, for:

- a `LinkURL` that is not an absolute URL, or that is plain `http` where `AllowInsecureURL` is needed
- a negative `TTL`
- a `RequestLimit` that sets only one of `Max` and `Window`, or sets either below zero

`Boot` calls it, and also returns a configuration error for a missing mail sender (`BootConfig.Mail.Sender`).

## Send the link

The link is handed to your mail sender as a `core.MailMessage` with `Kind` set to `core.MailMagicLink`. [Mail](mail.md) describes the message and the sender.

`Metadata` on the message is whatever the request carried under `metadata`. The plugin passes it through without reading or storing it. Use it for what your message needs: a locale, a template name, the name of the device that asked.

Sending behaves as follows:

- From the route, `Metadata` is what the client sent. Treat it like any other request input. A handler on `auth.magicLink.beforeRequest` can set or remove entries before the sender sees them.
- By default the request does not wait for your sender. It returns once the message is queued. A send that fails later is logged by the mailer. The link stays valid until it expires or the user's next request replaces it.
- With `WaitForSend` the request waits. A returned error revokes the link. The route still answers `200` (see below), and the error is logged at Error level under the `magiclink` component. The sender is only called for an email that has an account, so a slow sender makes that request slower than one for an unknown email, and the difference shows which addresses are registered. Choose this when your sender only puts the message on a queue.

## Routes

The routes sit directly under the router's base path.

| Route | Body | Result |
| --- | --- | --- |
| `POST /sign-in/magic-link` | `email`, and optionally `redirect_url` and `metadata` (an object) | `200` with `{"status": "ok"}` |
| `POST /magic-link/verify` | `token` | `200` with `{"user": {...}, "redirect_url": "..."}`, or `{"status": "requires_second_factor", "redirect_url": "..."}` when a second factor is pending. It is the body every sign-in answers with, plus the redirect, and the session token arrives by the configured delivery; see [Sessions](sessions.md#the-sign-in-response). |

The request route answers the same whether or not the email has an account. An unknown email, a link that could not be issued, and a failed send are all a `200` with the same body, so the response does not show which addresses are registered. The time it takes can; see [Limits](#limits). The plugin does not create accounts: an unknown email gets no link.

### Error responses

| Route | When | Status | Code |
| --- | --- | --- | --- |
| both | the body is not valid JSON | `400` | `request_validation_error` |
| request | `email` is missing or not an email address | `400` | `email_invalid_input` |
| request | `redirect_url` is not allowed | `400` | `redirect_url_invalid_input` |
| request | `metadata` is not an object | `400` | `metadata_invalid_input` |
| verify | `token` is missing or not a string | `400` | `token_invalid_input` |
| verify | the link is unknown, expired, already used, or replaced by a newer one | `401` | `invalid_magic_link` |
| both | too many requests | `429` with `Retry-After` | `rate_limited` |
| both | the storage of a rate limit failed or was too slow to count the request; see [Choose what happens when counting fails](hooks.md#choose-what-happens-when-counting-fails) | `503` with `Retry-After` | `server_busy` |
| both | a hook handler rejected the request with a typed error | the error's status | the error's code |

Verify gives one answer for every link it refuses, so the response does not tell an expired link from one that never existed.

## The redirect URL

A request can say where the user should land after signing in. The plugin checks the URL when the link is requested, keeps it with the token, and returns it from verify. Your page does the redirect.

Two forms are accepted:

- a path on your own site, starting with one `/`: `/dashboard?tab=1`
- an absolute `http` or `https` URL whose origin is in `RouterConfig.TrustedOrigins`

Anything else is a `400`, including `//other.example.com` and a URL with credentials in it. An origin is a scheme, a host, and an optional port, and it is matched exactly: `https://app.example.com` does not cover `http://app.example.com` or `https://www.app.example.com`. List each one. An entry that is not an origin is a configuration error from `Boot`.

Without the check, anyone could mail your users a real sign-in link that ends on a site of their choosing.

## What a link does

A link has these properties:

- It works once. The token is consumed at verify, also when a later step refuses the sign-in (a second-factor handler's rejection, a session limit). The user asks for a new link.
- A new link replaces the old one. A user has one live link. Requesting again revokes the earlier ones.
- It marks the email as verified. Following the link shows the user controls the address, so `EmailVerified` is set on a user who did not have it. Set `LeaveEmailUnverified` if verified should only mean that your own verification passed. The link then signs the user in and leaves the flag as it was. With the email verification plugin's `RequireVerified`, such a sign-in is refused until the address is verified.
- It is tied to the address it was sent to. If the user's email changes before the link is used, the link is refused.
- It goes with the user. `Store.DeleteUser` removes a user's links.

## Call the flows from code

Both flows are exported for a CLI, a job, or another plugin.

```go
result, err := plugin.RequestLink(ctx, magiclink.LinkRequest{
	Email:       "ada@example.com",
	RedirectURL: "/dashboard",
	Metadata:    behemoth.M{"locale": "fr"},
})
// result.Sent, result.Reason, result.ExpiresAt

signIn, err := plugin.Verify(ctx, magiclink.VerifyRequest{Token: rawToken})
// signIn.User, signIn.Session, signIn.RawToken, signIn.RedirectURL
```

The flows behave as follows:

- `RequestLink` returns a `nil` error when no link went out, so check `result.Sent`. When it is false, `result.Reason` says why:
  - `magiclink.ReasonNoAccount`: no user has the email.
  - `magiclink.ReasonIssueFailed`: the token could not be issued.
  - `magiclink.ReasonSendFailed`: your sender refused the message, or it could not be queued.
- If the token can't be issued or the message can't be sent, the cause is logged, and handlers on `auth.magicLink.requestFailed` receive it.
- Don't pass `result.Sent` or `result.Reason` to a client, because they show whether an email has an account. In a route of your own, send the same response for every result.
- You can return the errors of `RequestLink` to a client. They are an invalid email or redirect URL, a rate limit, a hook's rejection, and a database failure during the lookup, and none of them depends on whether the email has an account.
- By default `Sent` means that the message was queued. With `WaitForSend` it means that your sender accepted it.
- `Verify` returns a validation error with the code `token_invalid_input` when the token is missing, before any hook runs.
- `Verify` returns the raw session token and delivers nothing. From a route of your own, hand `signIn.SignInResult` to `httpapi.WriteSignIn`, which is what the plugin's route does.
- Pass the context of the request being handled when there is one, so sessions record the client's address and handlers get the request.
- Called before `Boot`, both return a configuration error.

## Hooks

Verifying a link is a sign-in. It fires the same points as a password sign-in, so a handler written for one sees the other:

| Point | What the handler gets |
| --- | --- |
| `auth.signIn.before` | payload `method` (`"magiclink"`) and, when the token names one, `email`. Veto only. The token is not in the payload. |
| `auth.signIn.credentialsVerified` | `HookValueUserID`, and `HookValueFactor` with the value `email`. Set `HookValueRequireStepUp` to make the session pending. |
| `auth.signIn.after` | a `*core.SignInResult` with `Method` set to `"magiclink"` |
| `auth.signIn.failed` | codes `invalid_magic_link`, `user_not_found`, `email_changed`, `rejected_by_hook` |

The plugin declares three points of its own around a link request:

| Point | Phase | What the handler gets |
| --- | --- | --- |
| `auth.magicLink.beforeRequest` (`magiclink.HookRequestBefore`) | before | payload `email`, `redirect_url`, `metadata`. The returned payload becomes the request's input. |
| `auth.magicLink.afterRequest` (`magiclink.HookRequestAfter`) | after | a `*magiclink.LinkResult`: user id, email, token id, expiry. Not the token. |
| `auth.magicLink.requestFailed` (`magiclink.HookRequestFailed`) | failed | codes `user_not_found`, `issue_failed`, `send_failed`, `rejected_by_hook` |

The after and failed points are audited under their point names. A captcha check belongs on `auth.magicLink.beforeRequest`: read the answer from `payload["metadata"]` and return an error to refuse.

Issuing and consuming the token also fire the token manager's points (`token.beforeIssue`, `token.afterIssue`, `token.consumed`, `token.failed`) with the kind `magic_link`.

## Rate limits

The plugin declares two rules.

| Rule | Limits | Default |
| --- | --- | --- |
| `magiclink.RuleRequestAddress` | link requests per client address | 10 a minute |
| `magiclink.RuleRequestEmail` | link requests per email | `Options.RequestLimit`, 5 per 15 minutes |

Verifying a link is a sign-in, which core limits to 10 attempts a minute per client address and sign-in method (`engine.RuleSignInAddress`). The magic link method counts apart from password sign-ins. Change a limit, or turn a rule off, by its name with `RateLimitConfig`; see [Hooks](hooks.md#change-a-rule-by-its-name).

Both rules are attached to `auth.magicLink.beforeRequest` and not to the route, so they also hold for `RequestLink` called from code. The rule per email keeps one address from being sent link after link. It counts requests for unknown emails too, so a `429` does not show whether the address has an account.

## Limits

The plugin has these limits:

- No sign-up by link: an unknown email gets no link and no account.
- No wildcards in trusted origins: list each origin.
- The time of a link request can show whether an email has an account. The response is the same, but a known email takes longer, because the plugin stores a token and queues the message. `WaitForSend` makes the difference larger. The [rate limit per client address](#rate-limits) bounds how many emails one client can try.
