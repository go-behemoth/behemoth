# Post messages to a URL

Behemoth can post each mail and text message to a URL as signed JSON, so that a service of yours writes and delivers it. `messaging.MailPoster` and `messaging.SMSPoster` are the senders that do this. This page covers setting them up, and writing the service that receives the messages, in any language.

Use them when the program that runs Behemoth has no code of its own for mail or SMS, or when another service already owns your templates. To send from Go code in the same program, write a [mail sender](mail.md) or an [SMS sender](sms.md).

## Make a signing secret

Behemoth signs every request with a secret that it shares with the receiver. Print one, and give it to both sides:

```bash
(umask 077; behemoth secret generate -webhook > messages-webhook-secret)
```

The secret is `whsec_` followed by 24 to 64 random bytes in standard base64. Don't use a master secret here: whoever holds the master secret can derive Behemoth's keys.

## Set up the senders

Build the senders after `engine.Prepare` and pass them to `engine.Boot`:

```go
import (
	"errors"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/messaging"
	"github.com/go-behemoth/behemoth/schema"
	"github.com/go-behemoth/behemoth/secretsource"
)

app, err := engine.Prepare(plugins, engine.PrepareConfig{})
if err != nil {
	return err
}

secret := secretsource.File{Path: "/run/secrets/messages-webhook-secret"}
public := schema.NewPublicView(app.Schemas.All())

mail, err := messaging.NewMailPoster(messaging.PostOptions{
	URL:    "https://messages.example.com/behemoth",
	Secret: secret,
}, public, tel)
if err != nil {
	return err
}
sms, err := messaging.NewSMSPoster(messaging.PostOptions{
	URL:    "https://messages.example.com/behemoth",
	Secret: secret,
}, public, tel)
if err != nil {
	return err
}

// Stop the start when the secret is missing or mistyped.
if err := errors.Join(mail.CheckSecret(ctx), sms.CheckSecret(ctx)); err != nil {
	return err
}

inst, err := engine.Boot(ctx, app, db, engine.BootConfig{
	Mail: core.MailConfig{Sender: mail},
	SMS:  core.SMSConfig{Sender: sms},
	// ...
})
```

`public` decides which of a user's columns a message holds: the ones a sign-in response returns. `tel` is the `*telemetry.Telemetry` you pass to `engine.Boot`, and may be nil.

Each sender reads its secret again for every message. Without `CheckSecret`, a missing secret shows only when the first message fails.

`messaging.PostOptions` has these fields:

| Field | File key | Default | Meaning |
| --- | --- | --- | --- |
| `URL` | `url` | none, required | Where the messages go. It must be `https`, or `http` to a loopback address such as `localhost`. Errors name its path, so don't put a secret there. |
| `Secret` | `secret` | none, required | The `crypto.SecretSource` of the signing secret. |
| `Timeout` | `timeout` | 15 seconds | How long one request may take. It has no effect when `HTTPClient` is set. |
| `HTTPClient` | none | a client with `Timeout` | The `*http.Client` that makes the requests, for a proxy or certificate authorities of your own. Redirects are never followed. |

To read the options from a configuration file, see [Post mail and SMS messages](configuration-files.md#post-mail-and-sms-messages).

## The request

Each message is one `POST` with `Content-Type: application/json` and three headers, in the format of the [Standard Webhooks](https://www.standardwebhooks.com/) specification:

| Header | Content |
| --- | --- |
| `webhook-id` | a unique id for the message, such as `msg_dGhpcyBpcyAxNiBieXRlcw` |
| `webhook-timestamp` | when the request was sent, in seconds since the Unix epoch |
| `webhook-signature` | one or more signatures, separated by spaces. Each is `v1,` and the base64 of an HMAC-SHA256. |

This is the body of a magic link:

```json
{
  "type": "mail.magic_link",
  "timestamp": "2026-12-18T10:15:00.123456Z",
  "data": {
    "kind": "magic_link",
    "to": "ada@example.com",
    "url": "https://app.example.com/auth/magic?token=TOKEN",
    "token": "TOKEN",
    "code": "",
    "expires_at": "2026-12-18T10:30:00Z",
    "user": {
      "id": "0193d5a2-6f0e-7c41-9a53-2f1f0d1c9b7e",
      "email": "ada@example.com",
      "firstname": "Ada",
      "lastname": "Lovelace",
      "email_verified": true,
      "image_url": "",
      "created_at": "2026-01-02T03:04:05Z",
      "updated_at": "2026-01-02T03:04:05Z"
    },
    "data": {},
    "metadata": { "locale": "en" }
  }
}
```

`type` is `mail.` or `sms.` followed by the message's kind. `data` holds the message:

| Key | In | Content |
| --- | --- | --- |
| `kind` | mail, SMS | what the message is for |
| `to` | mail, SMS | the email address, or the phone number in E.164 form |
| `url` | mail | the link to put in the message, with the token in it. Empty for a kind without a link. |
| `token` | mail | the raw token, to build a link of your own. Empty for a kind without a link. |
| `code` | mail, SMS | the one-time code to put in the message. Empty for a kind without a code. |
| `expires_at` | mail, SMS | when the link or the code stops working, or `null` |
| `user` | mail, SMS | the public columns of the user the message is about, or `null`. A plugin can add columns, such as `username`. |
| `data` | mail | what the plugin adds for the text. Only the two email change messages use it. |
| `metadata` | mail, SMS | what the request carried under `metadata`, such as a locale |

Every key is always there. A later version of Behemoth can add keys and kinds, so ignore a key you don't know.

### Kinds

| `type` | The message | Holds |
| --- | --- | --- |
| `mail.magic_link` | a sign-in link | `url`, `token` |
| `mail.email_verification` | a link that confirms an address | `url`, `token` |
| `mail.email_change` | sent to the new address: a link that confirms it | `url`, `token`, and `old_email` and `new_email` under `data` |
| `mail.email_change_notice` | sent to the current address: a link that undoes the change | `url`, `token`, and `old_email` and `new_email` under `data` |
| `mail.password_reset` | a link to set a new password | `url`, `token` |
| `mail.password_changed` | a notice that the password was reset | no link, and `expires_at` is `null` |
| `mail.two_factor_setup` | a code that confirms an address as a second factor | `code` |
| `mail.two_factor_code` | a code that completes a sign-in | `code` |
| `sms.phone_verification` | a code that confirms a phone number | `code` |
| `sms.sign_in` | a code that signs the user in | `code` |
| `sms.password_reset` | a code to set a new password | `code` |
| `sms.two_factor_setup` | a code that confirms a number as a second factor | `code` |
| `sms.two_factor_code` | a code that completes a sign-in | `code` |

## Write the receiver

The receiver does the following for each request:

1. Reads the body as bytes, and checks the signature over those bytes. Parsing the JSON and writing it out again changes the bytes, and the check fails.
2. Answers `401` when the check fails, and uses nothing from the body.
3. Writes and delivers the message, or puts it on a queue.
4. Answers with any `2xx` status. Behemoth takes every other status, a redirect included, as a failed send.

Answer within the sender's `Timeout`, 15 seconds by default. With some plugins and options, the user's own request to Behemoth waits for that answer. A receiver that puts the message on a queue keeps the wait short.

### In JavaScript

This receiver runs on Node.js with the `standardwebhooks` package:

```js
import http from "node:http";
import { Webhook } from "standardwebhooks";

const webhook = new Webhook(process.env.MESSAGES_WEBHOOK_SECRET);

async function deliver(type, message) {
  // Pick a template by type, and send it to message.to.
}

http.createServer(async (req, res) => {
  const chunks = [];
  for await (const chunk of req) chunks.push(chunk);

  let event;
  try {
    event = webhook.verify(Buffer.concat(chunks), req.headers);
  } catch {
    res.writeHead(401).end();
    return;
  }
  try {
    await deliver(event.type, event.data);
    res.writeHead(204).end();
  } catch {
    res.writeHead(500).end();
  }
}).listen(8080);
```

The Standard Webhooks project has libraries for other languages too, such as Python. Each takes the secret as Behemoth prints it.

The [`webhooks`](webhooks.md) plugin signs its requests the same way, so one check covers both. Its bodies and the answers it expects are different.

### In Go

`webhook.Verify` checks a request:

```go
import (
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/go-behemoth/behemoth/webhook"
)

func receive(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "unreadable body", http.StatusBadRequest)
		return
	}
	if err := webhook.Verify(r.Header, body, time.Now(), secret); err != nil {
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}

	var event struct {
		Type string `json:"type"`
		Data struct {
			To   string `json:"to"`
			URL  string `json:"url"`
			Code string `json:"code"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &event); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	if err := deliver(event.Type, event.Data.To, event.Data.URL, event.Data.Code); err != nil {
		http.Error(w, "not delivered", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
```

`secret` is the signing secret as text, and `deliver` is your function. `Verify` returns one of these errors:

- `webhook.ErrHeaders`: a header is missing or malformed.
- `webhook.ErrTimestamp`: the timestamp is more than 5 minutes from `now`. Either an old request was sent again, or one of the two clocks is wrong.
- `webhook.ErrSignature`: no secret you gave made the signature, or the request was changed.
- A configuration error (`errs.CategoryConfiguration`): you gave no secret, or one that isn't in the form [Make a signing secret](#make-a-signing-secret) describes.

### Keep the message safe

- Don't log the body. It holds a token or a code that can sign the user in until `expires_at`.
- Treat `metadata` as untrusted. It comes from the client that started the request. Check a value before you use it in a template or a query.
- Drop repeated ids if a repeat matters. The signature check accepts the same request again for as long as its timestamp is within 5 minutes of your clock. To refuse a repeat, keep each `webhook-id` you accept for 10 minutes.

## Failed messages

A sender posts each message once and doesn't retry. A failed post is the sender's error: a plugin that waits for the send acts on it, and a background send logs it at Error. [Waiting and background sends](mail.md#waiting-and-background-sends) explains which plugin does which. A message that fails while the receiver is down is lost, and the user has to ask for another.

The errors name the problem and the URL without its query, and never show the message or the secret:

```text
messaging.PostOptions.Validate: PostOptions.Secret is nil: name the source of the secret that signs the messages
messaging.MailPoster: webhook.Poster: load the signing secret: secretsource.File: /run/secrets/messages-webhook-secret: no such file or directory
messaging.MailPoster: webhook.Poster: version 1 of the signing secret: webhook.ParseSecret: the secret does not start with whsec_
messaging.MailPoster: webhook.Poster: POST https://messages.example.com/behemoth answered 503
```

With a tracer on `tel`, each post is a `behemoth.outbound.request` span. A client you set as `HTTPClient` records spans only if it does so itself, as one from `outbound.NewClient` does. `behemoth.mail.sent` and `behemoth.sms.sent` count the messages, as with any sender.

## Rotate the signing secret

No message fails during a rotation when one side knows both secrets for a while.

When the sender reads its secret from one file or one variable, the receiver holds both:

1. Make a new secret, and let the receiver accept either one. `webhook.Verify` takes several secrets: `webhook.Verify(r.Header, body, time.Now(), newSecret, oldSecret)`. With another library, check with each secret in turn.
2. Replace the sender's secret. A new secret in a file signs from the next message, and a new value of a variable takes a restart.
3. Once every replica of the sender has the new secret, remove the old one from the receiver.

When the sender reads a `secretsource.Dir`, which a configuration file names with `secret: {dir: <path>}`, the sender holds both, and the receiver needs only one at a time. The sender signs each request under every version in the directory:

1. Add the new secret to the directory as the next version, such as `2`. Wait until every replica of the sender reads it.
2. Replace the receiver's secret with the new one.
3. Write the new version's number in `current`, then remove the old version's file.
