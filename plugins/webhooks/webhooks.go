// Package webhooks is the plugin that sends hook points to other services
// over HTTP, so that a hook handler can be written in any language and run
// in a process of its own.
//
// A callout is a handler on a before point. The plugin posts the point's
// payload to a URL and waits for the answer, which lets the operation go on,
// changes its payload, or rejects it. Each request is signed as package
// webhook describes, and a receiver written in Go checks it with
// webhook.Verify.
//
// A credential is recognized by its key, such as "password" or "token": its
// value is left out of the request, and an answer can't set one. An
// application adds its own keys with Options.RedactKeys.
//
// Experimental: the options and the request bodies can still change. Not
// built: events, which post the after and failed points. The table they need,
// OutboxTable, is declared already.
package webhooks

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/outbound"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/webhook"
)

// PluginName is the name the plugin registers under (PluginMeta.Name), and
// the owner of its handlers in an ordering constraint (core.HookOptions).
const PluginName = "webhooks"

// pluginVersion is what Version reports.
const pluginVersion = "0.1.0"

// DefaultTimeout bounds a callout whose Timeout is zero.
const DefaultTimeout = 5 * time.Second

// ErrorCodeHookUnavailable is the code of the error for an operation that was
// refused because a callout failed, under OnFailureRefuse. The error is an
// errs.CategoryUnavailable one, a 503 over HTTP. It is not a rejection, so
// the operation's failed point doesn't fire.
const ErrorCodeHookUnavailable = "hook_unavailable"

// OnFailure is what happens to an operation when its callout fails: the
// receiver can't be reached, is too slow, or gives an answer that isn't one
// of those a callout takes.
type OnFailure string

const (
	// OnFailureRefuse refuses the operation with ErrorCodeHookUnavailable.
	// It is the default, so that a check isn't skipped while its receiver is
	// down.
	OnFailureRefuse OnFailure = "refuse"
	// OnFailureContinue lets the operation go on with the payload it had.
	OnFailureContinue OnFailure = "continue"
)

// Options configures the plugin. It is the plugin's section of a
// configuration file:
//
//	webhooks:
//	  callouts:
//	    - point: auth.signUp.before
//	      url: https://hooks.example.com/sign-up
//	      secret: {file: /run/secrets/hooks}
type Options struct {
	// Callouts are the receivers of before points. Callouts on one point run
	// in the order of the list, each with the payload that the one before it
	// left, and the first rejection ends the chain.
	Callouts []Callout `config:"callouts"`

	// RedactKeys adds keys to the ones whose values are left out of a
	// request, for a credential that the application's clients send under a
	// name of its own, such as "pin". A key matches in any case, as the
	// whole key or as its end. These always match: password, token, secret,
	// hash, cookie, and authorization.
	RedactKeys []string `config:"redact_keys"`
}

// Callout is a hook handler in another process, on one before point.
type Callout struct {
	// Point is the before point, such as "auth.signUp.before". The points
	// that start with "data." run inside a database transaction, and a
	// callout can't be on one of them. Required.
	Point core.HookPoint `config:"point"`

	// URL receives the requests. It is https, or http to a loopback address
	// in development. Log lines and errors name its host and path, so a
	// secret doesn't belong there. Required.
	URL string `config:"url"`

	// Secret is the source of the secret that signs each request, which the
	// receiver checks the signature with. webhook.ParseSecret has its form,
	// and "behemoth secret generate -webhook" prints one. The plugin loads
	// it at start, so that a missing one fails the start, and again for each
	// request. It signs under every version the source holds. Required.
	Secret crypto.SecretSource `config:"secret"`

	// Timeout bounds the callout, all of its attempts together. The
	// operation waits that long at most. Zero means DefaultTimeout.
	Timeout time.Duration `config:"timeout"`

	// OnFailure is what happens to the operation when the callout fails.
	// Empty means OnFailureRefuse.
	OnFailure OnFailure `config:"on_failure"`
}

// withDefaults returns o with each zero option of a callout replaced by its
// default. It leaves the caller's list as it is.
func (o Options) withDefaults() Options {
	callouts := make([]Callout, len(o.Callouts))
	for i, c := range o.Callouts {
		if c.Timeout == 0 {
			c.Timeout = DefaultTimeout
		}
		if c.OnFailure == "" {
			c.OnFailure = OnFailureRefuse
		}
		callouts[i] = c
	}
	o.Callouts = callouts
	return o
}

// dataPrefix starts the name of every point that the store fires.
const dataPrefix = "data."

// Validate reports the first problem with o that it can find without the
// AuthContext and without I/O. It reads a zero option as its default. The
// plugin's Init calls it too. Boot checks what it can't: that each point is
// declared, and that each secret can be loaded. Its errors don't quote a URL,
// which may hold a secret in its query.
func (o Options) Validate() error {
	fail := func(format string, args ...any) error {
		return errs.NewConfigurationError("webhooks.Options.Validate", fmt.Sprintf(format, args...), nil)
	}
	for i, key := range o.RedactKeys {
		if strings.TrimSpace(key) == "" {
			// An empty key is the end of every key, so it would leave out
			// the whole payload.
			return fail("Options.RedactKeys[%d] is empty", i)
		}
	}
	for i, c := range o.withDefaults().Callouts {
		name := fmt.Sprintf("Options.Callouts[%d]", i)
		switch {
		case c.Point == "":
			return fail("%s.Point is empty: name the before point to call out on, such as auth.signUp.before", name)
		case strings.HasPrefix(string(c.Point), dataPrefix):
			return fail("%s.Point is %q, which runs inside a database transaction: a callout there would hold the transaction open "+
				"while it waits. Use the before point of the flow, such as auth.signUp.before", name, c.Point)
		case c.URL == "":
			return fail("%s.URL is empty: name the URL that receives the requests", name)
		case outbound.CheckURL(c.URL) != nil:
			return fail("%s.URL is not an absolute https URL without credentials or a fragment "+
				"(http is allowed to a loopback address)", name)
		case c.Secret == nil:
			return fail("%s.Secret is nil: name the source of the secret that signs the requests", name)
		case c.Timeout < 0:
			return fail("%s.Timeout is negative: %s", name, c.Timeout)
		case c.OnFailure != OnFailureRefuse && c.OnFailure != OnFailureContinue:
			return fail("%s.OnFailure is %q: it is %q or %q", name, c.OnFailure, OnFailureRefuse, OnFailureContinue)
		}
	}
	return nil
}

// Plugin sends hook points to other services. It implements [core.Plugin].
// Create it with [New], and pass it to engine.Prepare.
type Plugin struct {
	opts    Options
	redacts func(key string) bool // whether a key's value stays in the process
	catalog core.HookCatalog      // set by Declare
	points  []pointCallouts       // set by New, and completed by Init
	tel     *telemetry.Telemetry  // set by Init, like log
	log     telemetry.Logger
}

// pointCallouts are the callouts on one point, in the order of the options.
type pointCallouts struct {
	point    core.HookPoint
	callouts []*callout
}

var _ core.Plugin = (*Plugin)(nil)

// New returns the plugin with opts applied. A wrong option is reported by
// [Options.Validate], which the plugin's Init calls.
func New(opts Options) *Plugin {
	opts = opts.withDefaults()
	p := &Plugin{
		opts: opts,
		// An email address isn't a credential, and a receiver needs it.
		redacts: telemetry.RedactsKey(telemetry.WithEmailsInLogs(), telemetry.WithRedactedKeys(opts.RedactKeys...)),
		log:     telemetry.NoOpLogger{},
	}
	// A plugin has one handler per point, so the callouts on a point share
	// one.
	index := map[core.HookPoint]int{}
	for i, c := range opts.Callouts {
		at, ok := index[c.Point]
		if !ok {
			at = len(p.points)
			index[c.Point] = at
			p.points = append(p.points, pointCallouts{point: c.Point})
		}
		p.points[at].callouts = append(p.points[at].callouts, &callout{plugin: p, index: i, opts: c})
	}
	return p
}

// Meta implements [core.Plugin].
func (p *Plugin) Meta() core.PluginMeta { return core.PluginMeta{Name: PluginName} }

// Version implements [core.Plugin].
func (p *Plugin) Version() string { return pluginVersion }

// Declare implements [core.Plugin]. The plugin declares one table,
// [OutboxTable], whatever its options are: a table that came and went with
// them would need a migration for each change of the options.
//
// Declare also keeps the catalog of hook points, which Register looks the
// callouts' points up in once every plugin has declared its own.
func (p *Plugin) Declare(ic *core.PluginInitContext) error {
	p.catalog = ic.Hooks
	return ic.Schemas.Declare(&outboxRow{}, outboxTable())
}

// Register implements [core.Plugin]. It attaches a handler to each point with
// a callout, and fails for a point that is not declared or not a before point.
// The handlers have a low priority, so that a handler in the process that
// refuses the operation saves the call.
func (p *Plugin) Register(reg core.HookRegistry) error {
	for _, at := range p.points {
		if err := p.checkPoint(at); err != nil {
			return err
		}
		if err := reg.OnBefore(at.point, handler(at.callouts), &core.HookOptions{Priority: core.PriorityLow}); err != nil {
			return err
		}
	}
	return nil
}

// checkPoint returns a configuration error when no callout can be on the
// point of at.
func (p *Plugin) checkPoint(at pointCallouts) error {
	fail := func(problem string) error {
		return errs.NewConfigurationError("webhooks.Register",
			fmt.Sprintf("Options.Callouts[%d].Point is %q, %s", at.callouts[0].index, at.point, problem), nil)
	}
	def, ok := p.catalog.Lookup(at.point)
	switch {
	case !ok:
		if plugin := declaredBy(at.point); plugin != "" {
			return fail(fmt.Sprintf("which is not declared: the plugin %s declares it, once it is in use and has the options that the point's flow needs", plugin))
		}
		return fail("which is not declared: no hook point has this name")
	case def.Phase != core.BeforeHookPhase:
		return fail(fmt.Sprintf("a point of the phase %q: a callout is on a before point", def.Phase))
	}
	return nil
}

// pointOwners maps the start of a point's name to the Behemoth plugin that
// declares it. A plugin that isn't in use declares nothing, so the catalog
// can't tell a missing plugin from a mistyped name.
var pointOwners = map[string]string{
	"auth.emailChange.":       "emailverification",
	"auth.emailVerification.": "emailverification",
	"auth.magicLink.":         "magiclink",
	"auth.oauth.":             "oauth",
	"auth.password.":          "emailpassword",
	"auth.passwordReset.":     "emailpassword",
	"auth.phoneNumber.":       "phonenumber",
	"auth.twoFactor.":         "twofactor",
}

// declaredBy returns the name of the Behemoth plugin that declares points
// like point, or "" when none does.
func declaredBy(point core.HookPoint) string {
	for prefix, plugin := range pointOwners {
		if strings.HasPrefix(string(point), prefix) {
			return plugin
		}
	}
	return ""
}

// Init implements [core.Plugin]. It checks the options with
// [Options.Validate], and loads each callout's secret once, so that a missing
// or mistyped one fails the start. It calls no receiver: one that is down
// fails its callouts, and not the start.
func (p *Plugin) Init(ac *core.AuthContext) error {
	if err := p.opts.Validate(); err != nil {
		return err
	}
	p.tel = telemetry.OrDefault(ac.Telemetry)
	p.log = telemetry.Named(p.tel.Logger, PluginName)
	httpClient := client(ac)
	for _, at := range p.points {
		for _, c := range at.callouts {
			poster, err := webhook.NewPoster(c.opts.URL, c.opts.Secret, httpClient)
			if err != nil {
				return err
			}
			if err := poster.CheckSecret(context.Background()); err != nil {
				return errs.NewConfigurationError("webhooks.Init", fmt.Sprintf("Options.Callouts[%d].Secret: %v", c.index, err), err)
			}
			c.poster, c.target = poster, target(c.opts.URL)
		}
	}
	return nil
}

// client returns a copy of the AuthContext's client without its timeout, so
// that the callouts go through the application's transport, and each is
// bounded by its own Timeout alone. The context of a request carries that one
// (callout.send).
func client(ac *core.AuthContext) *http.Client {
	base := ac.HTTPClient
	if base == nil { // an AuthContext Boot did not build
		base = outbound.NewClient(outbound.Options{}, ac.Telemetry)
	}
	c := *base
	c.Timeout = 0
	return &c
}
