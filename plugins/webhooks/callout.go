package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/identity"
	"github.com/go-behemoth/behemoth/outbound"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/webhook"
)

const (
	// maxAttempts is how often one callout is sent, the first time included.
	maxAttempts = 3
	// firstWait is about how long a callout waits before its second attempt.
	// The wait doubles after each attempt.
	firstWait = 100 * time.Millisecond
	// maxAnswer is the longest answer a callout takes, in bytes: 200 KiB.
	maxAnswer = 200 << 10
	// retryAfter is what a refused client is told to wait.
	retryAfter = time.Second
)

// The results of a callout, as the result attribute of
// telemetry.MetricWebhookCallouts.
const (
	resultContinue = "continue"
	resultReject   = "reject"
	resultError    = "error"
)

// callout is one entry of Options.Callouts.
type callout struct {
	plugin *Plugin
	index  int // its place in Options.Callouts, for an error
	opts   Callout

	// Set by Init.
	poster *webhook.Poster
	target string // the URL without its query, for a log line
}

// handler returns the hook handler that runs callouts in order. Each gets the
// payload that the one before it left, and the first error ends the chain.
func handler(callouts []*callout) core.BeforeHookFunc {
	return func(hctx *core.HookContext, payload behemoth.M) (behemoth.M, error) {
		for _, c := range callouts {
			var err error
			if payload, err = c.run(hctx, payload); err != nil {
				return nil, err
			}
		}
		return payload, nil
	}
}

// run makes the callout and returns the payload that the operation goes on
// with. A rejection is a forbidden error with the receiver's code and
// message. When the callout fails, OnFailure decides between an unavailable
// error and the payload as it was.
func (c *callout) run(hctx *core.HookContext, payload behemoth.M) (behemoth.M, error) {
	const op = "webhooks.Callout"
	next, rejected, attempts, err := c.ask(hctx, payload)
	switch {
	case err != nil:
		c.count(hctx, resultError)
		c.plugin.log.Warn(hctx.Ctx, "callout failed", telemetry.ErrorFields(err, behemoth.M{
			telemetry.FieldPoint: string(hctx.Point),
			"url":                c.target,
			"attempts":           attempts,
			"on_failure":         string(c.opts.OnFailure),
		}))
		if c.opts.OnFailure == OnFailureContinue {
			return payload, nil
		}
		unavailable := errs.NewUnavailable(op, ErrorCodeHookUnavailable, "a required check is unavailable, please try again later", retryAfter)
		unavailable.Original = err
		return nil, unavailable
	case rejected != nil:
		c.count(hctx, resultReject)
		return nil, errs.NewForbidden(op, rejected.code, rejected.message)
	}
	c.count(hctx, resultContinue)
	return next, nil
}

func (c *callout) count(hctx *core.HookContext, result string) {
	c.plugin.tel.Count(hctx.Ctx, telemetry.MetricWebhookCallouts, behemoth.M{
		telemetry.AttrPoint: string(hctx.Point), telemetry.AttrResult: result,
	})
}

// ask sends payload without its credentials, and returns the payload with
// the receiver's changes, or its rejection. attempts is how many requests it
// made. An error means the callout failed, and holds no value from the payload
// or the answer.
func (c *callout) ask(hctx *core.HookContext, payload behemoth.M) (next behemoth.M, rejected *rejection, attempts int, err error) {
	sent, err := visible(payload, c.plugin.redacts)
	if err != nil {
		return nil, nil, 0, err
	}
	body, err := json.Marshal(envelope{
		Type: string(hctx.Point), Timestamp: time.Now().UTC(),
		Data: calloutData{Payload: sent.payload, Redacted: sent.redacted, Caller: callerOf(hctx.Caller())},
	})
	if err != nil {
		return nil, nil, 0, errors.New("the request can't be written as JSON")
	}
	raw, attempts, err := c.send(hctx.Ctx, body)
	if err != nil {
		return nil, nil, attempts, err
	}
	changes, rejected, err := parseAnswer(raw)
	if err != nil || rejected != nil {
		return nil, rejected, attempts, err
	}
	next, err = c.merge(hctx.Point, payload, changes, sent.partial)
	return next, nil, attempts, err
}

// send posts body and returns the body of the receiver's 200 answer. It sends
// the request again, under the same id, when the connection failed or the
// receiver answered 429 or 503, as long as Timeout allows.
func (c *callout) send(ctx context.Context, body []byte) (answer []byte, attempts int, err error) {
	ctx, cancel := context.WithTimeout(ctx, c.opts.Timeout)
	defer cancel()
	id := webhook.NewID()
	for wait := firstWait; ; wait *= 2 {
		attempts++
		status, answer, err := c.poster.Send(ctx, id, body, maxAnswer)
		if status == http.StatusOK && err == nil {
			return answer, attempts, nil
		}
		again := false
		switch status {
		case 0:
			// A secret in the wrong form stays wrong.
			again = !errs.IsCategory(err, errs.CategoryConfiguration)
		case http.StatusOK: // the rest of the answer didn't arrive
			again = !errors.Is(err, outbound.ErrTooLarge)
		default:
			err = fmt.Errorf("the receiver answered %d, not 200", status)
			again = status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable
		}
		if !again || attempts == maxAttempts || !sleep(ctx, wait) {
			return nil, attempts, err
		}
	}
}

// sleep waits for about d, up to half of it longer, so that callouts that
// failed together don't come back together. It returns false at once when ctx
// ends before then, and as soon as ctx is done.
func sleep(ctx context.Context, d time.Duration) bool {
	d += rand.N(d/2 + 1)
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= d {
		return false
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// merge returns a copy of payload with changes applied: each key of changes
// replaces its value, and every other key stays. partial holds the keys whose
// values the receiver saw only a part of, or not at all.
//
// It is an error for changes to set such a key, or one that names a
// credential: the receiver would replace what it wasn't shown. On
// auth.signIn.credentialsVerified, requireStepUp can be turned on and never
// off, and anything but a boolean is an error, since a sign-in reads it as
// false.
func (c *callout) merge(point core.HookPoint, payload, changes behemoth.M, partial map[string]bool) (behemoth.M, error) {
	next := maps.Clone(payload)
	if next == nil {
		next = behemoth.M{}
	}
	for key, value := range changes {
		if partial[key] || c.plugin.redacts(key) {
			return nil, errors.New("the answer sets a key whose value is left out of the request")
		}
		if point == hooks.HookSignInCredentialsVerified && key == hooks.HookValueRequireStepUp {
			required, ok := value.(bool)
			if !ok {
				return nil, fmt.Errorf("the answer sets %s to something other than true or false", hooks.HookValueRequireStepUp)
			}
			before, _ := payload[key].(bool)
			value = before || required
		}
		next[key] = value
	}
	return next, nil
}

// envelope is the body of every request. Data is a calloutData, or an event's
// data (resultData, failureData). A receiver's code depends on the keys of
// envelope, calloutData and callerData: add to them, and never rename or
// remove one. See ADR-0017 and ADR-0021.
type envelope struct {
	Type      string    `json:"type"`
	Timestamp time.Time `json:"timestamp"`
	Data      any       `json:"data"`
}

type calloutData struct {
	Payload  behemoth.M `json:"payload"`
	Redacted []string   `json:"redacted"`
	Caller   callerData `json:"caller"`
}

type callerData struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	IPAddress string `json:"ip_address"`
	UserAgent string `json:"user_agent"`
}

// callerOf returns what a request says about the caller of the operation. A
// caller without a principal has the type "anonymous" and no id.
func callerOf(caller identity.Caller) callerData {
	principal, peer := caller.Principal(), caller.Peer()
	data := callerData{Type: string(principal.Type), ID: principal.ID, IPAddress: peer.IPAddress, UserAgent: peer.UserAgent}
	if principal.IsZero() {
		data.Type = string(telemetry.ActorAnonymous)
	}
	return data
}

// rejection is a receiver's refusal of an operation. The client gets both
// fields.
type rejection struct{ code, message string }

// rejectionCode is the form of a rejection's code: snake case, like
// Behemoth's own error codes.
var rejectionCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// parseAnswer reads the body of a receiver's answer: the payload's changes of
// one that continues, or its rejection. It takes the keys that the action has
// and no others, so that a mistyped "payload" is found. Its errors don't
// quote the answer, which can hold what the request held.
func parseAnswer(raw []byte) (changes behemoth.M, rejected *rejection, err error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, nil, errors.New("the answer is not a JSON object")
	}
	action, _ := text(fields, "action")
	delete(fields, "action")
	switch action {
	case "continue":
		if payload, ok := fields["payload"]; ok {
			if err := json.Unmarshal(payload, &changes); err != nil {
				return nil, nil, errors.New("the answer's payload is not an object")
			}
			delete(fields, "payload")
		}
	case "reject":
		code, _ := text(fields, "code")
		message, _ := text(fields, "message")
		if !rejectionCode.MatchString(code) {
			return nil, nil, errors.New("the answer rejects without a code in snake case, of up to 64 characters")
		}
		if message == "" {
			return nil, nil, errors.New("the answer rejects without a message")
		}
		delete(fields, "code")
		delete(fields, "message")
		rejected = &rejection{code: code, message: message}
	default:
		return nil, nil, errors.New(`the answer's action is not "continue" or "reject"`)
	}
	if len(fields) > 0 {
		return nil, nil, fmt.Errorf("the answer has a key that the action %q doesn't take", action)
	}
	return changes, rejected, nil
}

// text returns the string under key, and false when there is none.
func text(fields map[string]json.RawMessage, key string) (s string, ok bool) {
	return s, json.Unmarshal(fields[key], &s) == nil
}

// target returns rawURL without its query, which may hold a secret. The URL
// has passed Options.Validate.
func target(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	u.RawQuery, u.ForceQuery = "", false
	return u.String()
}
