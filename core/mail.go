package core

import (
	"context"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/models"
)

// MailKind says what a message is for, so that the application's sender can
// pick a subject and a template. A plugin that sends a message of its own
// defines its own kind.
type MailKind string

const (
	MailMagicLink         MailKind = "magic_link"         // a sign-in link (plugins/magiclink)
	MailEmailVerification MailKind = "email_verification" // a link that confirms an address (plugins/emailverification)
	// MailEmailChange goes to the new address of a requested email change,
	// with the link that confirms it. MailEmailChangeNotice goes to the
	// current address, with a link that undoes the change. Both carry the
	// two addresses in Data (plugins/emailverification).
	MailEmailChange       MailKind = "email_change"
	MailEmailChangeNotice MailKind = "email_change_notice"
	// MailPasswordReset carries the link that lets a user set a new
	// password (plugins/emailpassword).
	MailPasswordReset MailKind = "password_reset"
	// MailPasswordChanged tells a user that their password was reset. It
	// has no link: URL, Token and ExpiresAt are empty
	// (plugins/emailpassword).
	MailPasswordChanged MailKind = "password_changed"
	// MailTwoFactorSetup carries the code that confirms an address a user
	// sets up as a second factor. MailTwoFactorCode carries a code that
	// completes a sign-in waiting for a second factor. Both have the code in
	// Code and no link: URL and Token are empty.
	MailTwoFactorSetup MailKind = "two_factor_setup"
	MailTwoFactorCode  MailKind = "two_factor_code"
)

// MailMessage is one message a plugin wants delivered: everything the
// application's sender needs to write it. Behemoth composes no text and
// knows no template.
type MailMessage struct {
	Kind MailKind
	// To is the address to send to, normalized.
	To string
	// URL is the link to put in the message, with the token in it.
	URL string
	// Token is the raw token, for an application that builds its own URL.
	// It is a credential: do not log it.
	Token string
	// Code is the one-time code to put in the message, for a kind that
	// carries a code for the person to type instead of a link. URL and Token
	// are empty then. It is a credential: do not log it.
	Code string
	// ExpiresAt is when the link, or the code, stops working.
	ExpiresAt time.Time
	// User is the account the message is about.
	User *models.User
	// Data is what the plugin adds for the message's text beyond the link:
	// the old and the new address of an email change, for example. Each
	// kind documents its keys. Unlike Metadata it does not come from the
	// client.
	Data behemoth.M
	// Metadata is whatever the request carried for the sender: a locale, a
	// template name. Plugins pass it through without reading or storing it.
	// From a route it is client input, so treat it as untrusted.
	Metadata behemoth.M
}

// MailSender delivers a message: by SMTP, through a provider's API, onto
// the application's own queue. The application implements it and passes it
// in MailConfig; behemoth sends nothing itself. Send returns once the
// message is delivered or handed off, and an error when it was not.
type MailSender interface {
	Send(ctx context.Context, msg MailMessage) error
}

// MailSenderFunc adapts a function to a MailSender.
type MailSenderFunc func(ctx context.Context, msg MailMessage) error

// Send implements [MailSender].
func (f MailSenderFunc) Send(ctx context.Context, msg MailMessage) error { return f(ctx, msg) }

// MailConfig configures AuthContext.Mailer.
type MailConfig struct {
	// Sender delivers the messages. nil = no sender: Mailer.Configured
	// reports false, and a plugin that has to send fails Boot.
	Sender MailSender

	// Workers and QueueSize bound the background sends (Mailer.SendAsync):
	// how many run at once, and how many may wait. Zero means 4 and 256.
	// The workers start with the first background send.
	Workers   int
	QueueSize int

	// SendTimeout is how long one background send may take. Zero means 30
	// seconds. A send the caller waits for (Mailer.Send) runs under the
	// caller's context instead.
	SendTimeout time.Duration
}

// Mailer is how a plugin sends a message. It is the application's
// MailSender behind two ways of calling it, and the plugin picks one per
// operation:
//
//   - Send waits for the sender and returns its error. Use it when the
//     caller acts on a failure, as a magic link request does by revoking
//     the link that was not sent.
//   - SendAsync returns at once and sends in the background. Use it when a
//     failed send costs nothing but a retry by the user, as an email
//     verification does: the request is not held up by the mail provider.
//
// Mailer has no Close. Every plugin gets the AuthContext, and they all send
// through one background queue, so a Close here would let any plugin stop
// it for the others. engine.Instance.Close closes the queue at shutdown.
//
// AuthContext.Mailer is never nil on the AuthContext Boot builds.
type Mailer interface {
	// Configured reports whether a sender was given. A plugin that can't
	// work without one checks it in Init.
	Configured() bool

	// Send calls the sender and waits for it.
	Send(ctx context.Context, msg MailMessage) error

	// SendAsync queues msg and returns. The send runs on a background
	// worker, detached from ctx's cancellation: the request may be over by
	// then. A failed send is logged and counted, and nobody is told. The
	// returned error says the message was not queued: no sender, a full
	// queue, or a mailer that was closed.
	//
	// The queue is in memory. A message waiting in it is lost when the
	// process stops before it is sent: engine.Instance.Close waits for the
	// queue at shutdown.
	SendAsync(ctx context.Context, msg MailMessage) error
}
