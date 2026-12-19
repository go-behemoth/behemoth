package webhook

import (
	"bytes"
	"context"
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
// Post doesn't retry. Not built: a way to send a message again under its
// first id, which a retry would need.
func (p *Poster) Post(ctx context.Context, body []byte) error {
	keys, err := p.keys(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("webhook.Poster: %w", err)
	}
	id, now := NewID(), time.Now()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderID, id)
	req.Header.Set(HeaderTimestamp, strconv.FormatInt(now.Unix(), 10))
	req.Header.Set(HeaderSignature, Sign(id, now, body, keys...))

	status, _, err := outbound.Do(p.client, req, 0)
	switch {
	case status/100 == 2:
		// Delivered, even when the rest of the answer can't be read.
		return nil
	case err != nil:
		return fmt.Errorf("webhook.Poster: %w", err)
	}
	return fmt.Errorf("webhook.Poster: POST %s answered %d", p.name, status)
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
