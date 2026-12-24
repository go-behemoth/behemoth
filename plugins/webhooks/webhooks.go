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
// An event is a request about something that has happened, so no operation
// waits for its answer. Plugin.RunBackground sends the events in OutboxTable,
// each with up to 10 attempts over about three days.
//
// Experimental: the options and the request bodies can still change. Not
// built: what writes the events, which are the after and failed points. Until
// then a target in Options.Events gets nothing.
package webhooks

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/outbound"
	"github.com/go-behemoth/behemoth/store"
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

	// Events are the services that events are sent to, each under a name that
	// you choose. The name is in the rows of OutboxTable, so a target with a
	// new name doesn't get the events that wait for the old one. A name has up
	// to 64 lowercase letters, digits, hyphens, and underscores, and starts
	// with a letter or a digit.
	//
	// Not built: the list of points that a target gets. A target gets nothing
	// until then.
	Events map[string]EventTarget `config:"events"`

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

// EventTarget is a service that receives events. A slow or unreachable one
// doesn't delay the others.
type EventTarget struct {
	// URL receives the requests, under the same rules as Callout.URL. Any 2xx
	// answer means that the target has the event. Required.
	URL string `config:"url"`

	// Secret is the source of the secret that signs each request, in the form
	// of Callout.Secret. The plugin loads it at start, and again for each
	// request, so an event that waited is signed with the versions there are
	// by then. Required.
	Secret crypto.SecretSource `config:"secret"`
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
		case c.Timeout < 0:
			return fail("%s.Timeout is negative: %s", name, c.Timeout)
		case c.OnFailure != OnFailureRefuse && c.OnFailure != OnFailureContinue:
			return fail("%s.OnFailure is %q: it is %q or %q", name, c.OnFailure, OnFailureRefuse, OnFailureContinue)
		}
		if problem := receiverProblem(c.URL, c.Secret); problem != "" {
			return fail("%s.%s", name, problem)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(o.Events)) {
		if !targetName.MatchString(name) {
			return fail("Options.Events has the target %q: a name has up to 64 lowercase letters, digits, hyphens, and underscores, "+
				"and starts with a letter or a digit", name)
		}
		if problem := receiverProblem(o.Events[name].URL, o.Events[name].Secret); problem != "" {
			return fail("Options.Events[%q].%s", name, problem)
		}
	}
	return nil
}

// targetName is the form of a name in Options.Events. It fits the target
// column of OutboxTable. MySQL and SQL Server compare that column without
// regard to case, so two names must not differ by case alone.
var targetName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// receiverProblem returns what is wrong with the URL or the secret of a
// callout or an event target, starting with the option's name, or "".
func receiverProblem(url string, secret crypto.SecretSource) string {
	switch {
	case url == "":
		return "URL is empty: name the URL that receives the requests"
	case outbound.CheckURL(url) != nil:
		return "URL is not an absolute https URL without credentials or a fragment (http is allowed to a loopback address)"
	case secret == nil:
		return "Secret is nil: name the source of the secret that signs the requests"
	}
	return ""
}

// Plugin sends hook points to other services. It implements [core.Plugin], and
// [core.BackgroundPlugin] for the events. Create it with [New], and pass it to
// engine.Prepare.
type Plugin struct {
	opts    Options
	redacts func(key string) bool // whether a key's value stays in the process
	catalog core.HookCatalog      // set by Declare
	points  []pointCallouts       // set by New, and completed by Init
	senders []*sender             // one for each event target; set and completed like points
	tel     *telemetry.Telemetry  // set by Init, like log and store
	log     telemetry.Logger
	store   *store.Store
}

// pointCallouts are the callouts on one point, in the order of the options.
type pointCallouts struct {
	point    core.HookPoint
	callouts []*callout
}

var (
	_ core.Plugin           = (*Plugin)(nil)
	_ core.BackgroundPlugin = (*Plugin)(nil)
)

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
	for _, name := range slices.Sorted(maps.Keys(opts.Events)) {
		p.senders = append(p.senders, newSender(p, name, opts.Events[name]))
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
// [Options.Validate], and loads the secret of each callout and event target
// once, so that a missing or mistyped one fails the start. It calls no
// receiver: one that is down fails its callouts, and not the start.
func (p *Plugin) Init(ac *core.AuthContext) error {
	if err := p.opts.Validate(); err != nil {
		return err
	}
	p.tel = telemetry.OrDefault(ac.Telemetry)
	p.log = telemetry.Named(p.tel.Logger, PluginName)
	p.store = ac.Store
	httpClient := client(ac)
	for _, at := range p.points {
		for _, c := range at.callouts {
			poster, err := newPoster(c.opts.URL, c.opts.Secret, httpClient, fmt.Sprintf("Options.Callouts[%d]", c.index))
			if err != nil {
				return err
			}
			c.poster, c.target = poster, target(c.opts.URL)
		}
	}
	for _, s := range p.senders {
		poster, err := newPoster(s.opts.URL, s.opts.Secret, httpClient, fmt.Sprintf("Options.Events[%q]", s.name))
		if err != nil {
			return err
		}
		s.poster = poster
	}
	return nil
}

// newPoster returns a poster to url whose secret can be loaded. An error names
// the option that the two come from.
func newPoster(url string, secret crypto.SecretSource, httpClient *http.Client, option string) (*webhook.Poster, error) {
	poster, err := webhook.NewPoster(url, secret, httpClient)
	if err != nil {
		return nil, err
	}
	if err := poster.CheckSecret(context.Background()); err != nil {
		return nil, errs.NewConfigurationError("webhooks.Init", fmt.Sprintf("%s.Secret: %v", option, err), err)
	}
	return poster, nil
}

// client returns a copy of the AuthContext's client without its timeout, so
// that the requests go through the application's transport, and each is
// bounded by its own timeout alone. The context of a request carries that one
// (callout.send, sender.send).
func client(ac *core.AuthContext) *http.Client {
	base := ac.HTTPClient
	if base == nil { // an AuthContext Boot did not build
		base = outbound.NewClient(outbound.Options{}, ac.Telemetry)
	}
	c := *base
	c.Timeout = 0
	return &c
}
