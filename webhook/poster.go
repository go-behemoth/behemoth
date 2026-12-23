package webhook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/outbound"
)

// DefaultTimeout bounds one post of the client NewPoster builds when it is
// given none.
const DefaultTimeout = 15 * time.Second

// Poster posts signed JSON bodies to one URL. It is safe for concurrent use.
type Poster struct {
	url    string
	name   string // url without its query, for errors
	secret crypto.SecretSource
	client *http.Client
}

// NewPoster returns a Poster that posts to rawURL with client, and signs with
// the versions of secret, each in the form ParseSecret takes. It makes no
// call and doesn't load secret.
//
// rawURL has to pass outbound.CheckURL, since a body may hold a credential:
// https, or http to a loopback address in development. A URL may hold a
// secret too, so the error for a refused URL doesn't quote it, and the errors
// of Post leave its query out. They do name its path.
//
// A nil client means outbound.NewClient with DefaultTimeout and no telemetry.
// The Poster never follows a redirect, whatever client does, so a body
// reaches rawURL and no other URL.
func NewPoster(rawURL string, secret crypto.SecretSource, client *http.Client) (*Poster, error) {
	const op = "webhook.NewPoster"
	if outbound.CheckURL(rawURL) != nil {
		return nil, errs.NewConfigurationError(op, "the URL is not an absolute https URL without credentials or a fragment "+
			"(http is allowed to a loopback address)", nil)
	}
	if secret == nil {
		return nil, errs.NewConfigurationError(op, "no secret to sign with", nil)
	}
	if client == nil {
		client = outbound.NewClient(outbound.Options{Timeout: DefaultTimeout}, nil)
	}
	own := *client
	own.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	u, _ := url.Parse(rawURL) // CheckURL parsed it
	u.RawQuery = ""
	return &Poster{url: rawURL, name: u.String(), secret: secret, client: &own}, nil
}

// CheckSecret loads the secret and returns the error that Post would return
// for it: one the source reports, or a version in a form ParseSecret refuses.
// It posts nothing. A program calls it at start, so that a missing or
// mistyped secret stops the start and not the first message.
func (p *Poster) CheckSecret(ctx context.Context) error {
	_, err := p.keys(ctx)
	return err
}

// Post sends body, which is JSON, as a new message with an id of its own. It
// returns nil once the receiver answers with a 2xx status. Any other answer,
// a redirect included, is an error that names the status. No error holds any
// part of body, of the answer or of the secret.
//
// Post loads the secret each time, and signs under every version the source
// holds, the current one first. A receiver that knows any of them accepts the
// request, so the two sides can change to a new version at different times.
//
// Post doesn't retry. A program that sends a message again uses Send, which
// takes the message's id.
func (p *Poster) Post(ctx context.Context, body []byte) error {
	status, _, err := p.Send(ctx, NewID(), body, 0)
	switch {
	case status/100 == 2:
		// Delivered, even when the rest of the answer can't be read.
		return nil
	case err != nil:
		return err
	}
	return fmt.Errorf("webhook.Poster: POST %s answered %d", p.name, status)
}

// Send makes one attempt to deliver the message named id, and returns the
// status and the body of the receiver's answer. body is the message as JSON.
// Pass the same id at every attempt to deliver one message, so that the
// receiver can drop a repeated one. NewID makes the id of a new message. An
// empty id, or one with a dot, is an error, since Verify refuses it.
//
// An answer with any status is returned without an error, a redirect
// included, and the caller decides what the status means. Send reads up to
// limit bytes of the answer's body, and zero means outbound.DefaultMaxBody.
// When the body is longer, the error is outbound.ErrTooLarge. When the answer
// arrived and its body couldn't be read, Send returns the status with the
// error. Without an answer, the status is 0.
//
// Send signs like Post, with the time of the attempt. No error holds any part
// of body, of the answer or of the secret.
func (p *Poster) Send(ctx context.Context, id string, body []byte, limit int64) (status int, answer []byte, err error) {
	if !validID(id) {
		return 0, nil, errors.New("webhook.Poster: the message id is empty or holds a dot")
	}
	keys, err := p.keys(ctx)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, fmt.Errorf("webhook.Poster: %w", err)
	}
	now := time.Now()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderID, id)
	req.Header.Set(HeaderTimestamp, strconv.FormatInt(now.Unix(), 10))
	req.Header.Set(HeaderSignature, Sign(id, now, body, keys...))

	status, answer, err = outbound.Do(p.client, req, limit)
	if err != nil {
		return status, nil, fmt.Errorf("webhook.Poster: %w", err)
	}
	return status, answer, nil
}

// keys loads the secret and returns the key of each version, the current one
// first, then the others from the newest to the oldest.
func (p *Poster) keys(ctx context.Context) ([][]byte, error) {
	const op = "webhook.Poster"
	secrets, current, err := p.secret.Load(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: load the signing secret: %w", op, err)
	}
	if _, ok := secrets[current]; !ok {
		return nil, errs.NewConfigurationError(op, fmt.Sprintf("the signing secret has no version %d, its current one", current), nil)
	}
	versions := []int{current}
	for version := range secrets {
		if version != current {
			versions = append(versions, version)
		}
	}
	slices.SortFunc(versions[1:], func(a, b int) int { return b - a })

	keys := make([][]byte, len(versions))
	for i, version := range versions {
		if keys[i], err = ParseSecret(secrets[version]); err != nil {
			return nil, fmt.Errorf("%s: version %d of the signing secret: %w", op, version, err)
		}
	}
	return keys, nil
}
