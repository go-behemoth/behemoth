package messaging

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/outbound"
	"github.com/go-behemoth/behemoth/schema"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/webhook"
)

// PostOptions is where a [MailPoster] or an [SMSPoster] posts, and what it
// signs with. It is a section of a configuration file too. config.Decode
// fills it, and decodes its secret with config.With(secretsource.Decode):
//
//	url: https://messages.example.com/mail
//	secret: {file: /run/secrets/mail-webhook}
//	timeout: 10s
type PostOptions struct {
	// URL receives the messages. It is https, or http to a loopback address
	// in development. An error can name its path, so a secret doesn't belong
	// there. Required.
	URL string `config:"url"`

	// Secret is the source of the secret that signs each post, which the
	// receiver checks the signature with. webhook.ParseSecret has its form,
	// and "behemoth secret generate -webhook" prints one. It must not be the
	// master secret. A poster loads it for each message, and signs under
	// every version the source holds. Required.
	Secret crypto.SecretSource `config:"secret"`

	// Timeout bounds one post. Zero means webhook.DefaultTimeout, 15
	// seconds. It has no effect when HTTPClient is set. The message's context
	// also bounds the post: a background send has MailConfig.SendTimeout or
	// SMSConfig.SendTimeout.
	Timeout time.Duration `config:"timeout"`

	// HTTPClient makes the posts, for a program with a proxy or a CA bundle
	// of its own. Nil means a client of package outbound with Timeout. No
	// client follows a redirect here. A file can't set it.
	HTTPClient *http.Client `config:"-"`
}

// Validate reports the first problem with o that it can find without I/O: a
// URL that is missing or that a credential must not go to, a missing secret,
// or a negative timeout. Its errors don't quote the URL, which may hold a
// secret in its query.
func (o PostOptions) Validate() error {
	const op = "messaging.PostOptions.Validate"
	switch {
	case o.URL == "":
		return errs.NewConfigurationError(op, "PostOptions.URL is empty: name the URL that receives the messages", nil)
	case outbound.CheckURL(o.URL) != nil:
		return errs.NewConfigurationError(op, "PostOptions.URL is not an absolute https URL without credentials or a fragment "+
			"(http is allowed to a loopback address)", nil)
	case o.Secret == nil:
		return errs.NewConfigurationError(op, "PostOptions.Secret is nil: name the source of the secret that signs the messages", nil)
	case o.Timeout < 0:
		return errs.NewConfigurationError(op, fmt.Sprintf("PostOptions.Timeout is negative: %s", o.Timeout), nil)
	}
	return nil
}

// MailPoster is a [core.MailSender] that posts each message as JSON to a URL,
// signed as package webhook describes. The service behind the URL writes the
// mail and sends it. It is safe for concurrent use.
//
// The body is {"type": "mail.<kind>", "timestamp": ..., "data": {...}}, where
// data holds the message's fields in snake case. The user is its public view,
// so a column that a plugin keeps private stays in this process. The body
// holds the message's token or code, which is a credential.
type MailPoster struct{ *poster }

// SMSPoster is the [core.SMSSender] that does what a [MailPoster] does, for
// text messages. Its body's type is "sms.<kind>".
type SMSPoster struct{ *poster }

// NewMailPoster returns a MailPoster for opts, or the error of
// opts.Validate. It makes no call and doesn't load the secret: call
// CheckSecret before engine.Boot, so that a missing secret stops the start.
//
// public decides which of the user's columns a message holds. Build it from
// the schema that engine.Prepare returns, before engine.Boot:
// schema.NewPublicView(app.Schemas.All()). tel records a span for each post,
// and may be nil.
func NewMailPoster(opts PostOptions, public schema.PublicView, tel *telemetry.Telemetry) (*MailPoster, error) {
	p, err := newPoster("messaging.NewMailPoster", opts, public, tel)
	if err != nil {
		return nil, err
	}
	return &MailPoster{p}, nil
}

// NewSMSPoster returns an SMSPoster for opts. Its parameters and its error
// are those of [NewMailPoster].
func NewSMSPoster(opts PostOptions, public schema.PublicView, tel *telemetry.Telemetry) (*SMSPoster, error) {
	p, err := newPoster("messaging.NewSMSPoster", opts, public, tel)
	if err != nil {
		return nil, err
	}
	return &SMSPoster{p}, nil
}

// Send posts msg, and returns nil once the receiver answers with a 2xx
// status. It doesn't retry. Its error holds no part of msg.
func (p *MailPoster) Send(ctx context.Context, msg core.MailMessage) error {
	user, err := p.view(msg.User)
	if err != nil {
		return fmt.Errorf("messaging.MailPoster: %w", err)
	}
	err = p.post(ctx, "mail."+string(msg.Kind), mailBody{
		Kind:      string(msg.Kind),
		To:        msg.To,
		URL:       msg.URL,
		Token:     msg.Token,
		Code:      msg.Code,
		ExpiresAt: timeOrNull(msg.ExpiresAt),
		User:      user,
		Data:      object(msg.Data),
		Metadata:  object(msg.Metadata),
	})
	if err != nil {
		return fmt.Errorf("messaging.MailPoster: %w", err)
	}
	return nil
}

// Send posts msg, and returns nil once the receiver answers with a 2xx
// status. It doesn't retry. Its error holds no part of msg.
func (p *SMSPoster) Send(ctx context.Context, msg core.SMSMessage) error {
	user, err := p.view(msg.User)
	if err != nil {
		return fmt.Errorf("messaging.SMSPoster: %w", err)
	}
	err = p.post(ctx, "sms."+string(msg.Kind), smsBody{
		Kind:      string(msg.Kind),
		To:        msg.To,
		Code:      msg.Code,
		ExpiresAt: timeOrNull(msg.ExpiresAt),
		User:      user,
		Metadata:  object(msg.Metadata),
	})
	if err != nil {
		return fmt.Errorf("messaging.SMSPoster: %w", err)
	}
	return nil
}

// CheckSecret loads the signing secret and reports whether Send can sign with
// it: an error means a missing secret, or one that webhook.ParseSecret
// refuses. It posts nothing.
func (p *MailPoster) CheckSecret(ctx context.Context) error {
	if err := p.webhook.CheckSecret(ctx); err != nil {
		return fmt.Errorf("messaging.MailPoster: %w", err)
	}
	return nil
}

// CheckSecret does what [MailPoster.CheckSecret] does.
func (p *SMSPoster) CheckSecret(ctx context.Context) error {
	if err := p.webhook.CheckSecret(ctx); err != nil {
		return fmt.Errorf("messaging.SMSPoster: %w", err)
	}
	return nil
}

var (
	_ core.MailSender = (*MailPoster)(nil)
	_ core.SMSSender  = (*SMSPoster)(nil)
)

// envelope is the body of every post. A receiver's code depends on the keys
// of envelope, mailBody and smsBody: add to them, and never rename or remove
// one. See ADR-0017.
type envelope struct {
	Type      string    `json:"type"`
	Timestamp time.Time `json:"timestamp"`
	Data      any       `json:"data"`
}

type mailBody struct {
	Kind      string     `json:"kind"`
	To        string     `json:"to"`
	URL       string     `json:"url"`
	Token     string     `json:"token"`
	Code      string     `json:"code"`
	ExpiresAt *time.Time `json:"expires_at"`
	User      behemoth.M `json:"user"`
	Data      behemoth.M `json:"data"`
	Metadata  behemoth.M `json:"metadata"`
}

type smsBody struct {
	Kind      string     `json:"kind"`
	To        string     `json:"to"`
	Code      string     `json:"code"`
	ExpiresAt *time.Time `json:"expires_at"`
	User      behemoth.M `json:"user"`
	Metadata  behemoth.M `json:"metadata"`
}

// poster is what a MailPoster and an SMSPoster share.
type poster struct {
	webhook *webhook.Poster
	public  schema.PublicView
}

func newPoster(op string, opts PostOptions, public schema.PublicView, tel *telemetry.Telemetry) (*poster, error) {
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	if public == nil {
		return nil, errs.NewConfigurationError(op, "no public view of the schema: build one with schema.NewPublicView", nil)
	}
	client := opts.HTTPClient
	if client == nil {
		client = defaultClient(opts, tel)
	}
	hook, err := webhook.NewPoster(opts.URL, opts.Secret, client)
	if err != nil {
		return nil, err
	}
	return &poster{webhook: hook, public: public}, nil
}

// defaultClient returns the client of a poster whose options have none.
func defaultClient(opts PostOptions, tel *telemetry.Telemetry) *http.Client {
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = webhook.DefaultTimeout
	}
	return outbound.NewClient(outbound.Options{Timeout: timeout}, tel)
}

// view returns the public columns of user, or nil, which is null in JSON,
// for a message without a user.
func (p *poster) view(user *models.User) (behemoth.M, error) {
	if user == nil {
		return nil, nil
	}
	return p.public.Of(user)
}

// post sends data as an event of the type typ.
func (p *poster) post(ctx context.Context, typ string, data any) error {
	body, err := json.Marshal(envelope{Type: typ, Timestamp: time.Now().UTC(), Data: data})
	if err != nil {
		return fmt.Errorf("encode the message: %w", err)
	}
	return p.webhook.Post(ctx, body)
}

// timeOrNull returns t in UTC, or nil, which is null in JSON, for the zero
// time.
func timeOrNull(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

// object returns m, or an empty map for nil, so that the JSON is always an
// object.
func object(m behemoth.M) behemoth.M {
	if m == nil {
		return behemoth.M{}
	}
	return m
}
