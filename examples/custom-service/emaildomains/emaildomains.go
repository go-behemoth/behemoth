// Package emaildomains is a plugin that lets a user have an email address
// only at one of the domains that its options list. A sign-up at another
// domain is refused, and so is a change of address to one.
//
// It is the plugin of this example's custom build, a plugin that behemothd
// doesn't ship. The service builds it from its section of the configuration
// file:
//
//	plugins:
//	  emailpassword:
//	  emaildomains:
//	    allowed: [example.com]
package emaildomains

import (
	"fmt"
	"strings"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
)

// PluginName is the plugin's name. It is also the key of the plugin's
// section in the configuration file.
const PluginName = "emaildomains"

// ErrorCodeDomainNotAllowed is the code of the error for an email address
// at a domain that Options.Allowed doesn't list. A client gets it with the
// status 403, from a sign-up or from a change of address.
const ErrorCodeDomainNotAllowed = "email_domain_not_allowed"

const pluginVersion = "0.1.0"

// Options are the plugin's settings. The config tag of each field is its
// key in the plugin's section of the configuration file.
type Options struct {
	// Allowed lists the domains that a user's email address can be at, such
	// as "example.com". Case doesn't matter. A subdomain, such as
	// "mail.example.com", needs an entry of its own. Required.
	Allowed []string `config:"allowed"`
}

// Validate reports an empty Allowed list, and an entry of Allowed that is
// empty or holds an "@" or a space. The factory calls it, so that the
// service reports a wrong section at start, and config validate reports it
// without a database.
func (o Options) Validate() error {
	const op = "emaildomains.Options.Validate"
	if len(o.Allowed) == 0 {
		return errs.NewConfigurationError(op, "allowed lists no domain, so no user could sign up", nil)
	}
	for i, domain := range o.Allowed {
		if d := strings.TrimSpace(domain); d == "" || strings.ContainsAny(d, "@ \t") {
			return errs.NewConfigurationError(op, fmt.Sprintf("allowed[%d] is %q, which isn't a domain such as example.com", i, domain), nil)
		}
	}
	return nil
}

// Plugin refuses a user whose email address is at a domain that its
// options don't allow. Make one with New, or build it from a file with
// Factory.
type Plugin struct {
	opts    Options
	allowed map[string]bool
}

var _ core.Plugin = (*Plugin)(nil)

// New returns the plugin with the options opts. Init reports options that
// Options.Validate refuses.
func New(opts Options) *Plugin {
	allowed := make(map[string]bool, len(opts.Allowed))
	for _, domain := range opts.Allowed {
		allowed[normalize(domain)] = true
	}
	return &Plugin{opts: opts, allowed: allowed}
}

// Factory returns the factory that builds the plugin from its section of
// the configuration file. Its Build decodes the section into Options,
// checks them with Options.Validate, and returns the plugin that New makes
// from them.
func Factory() core.PluginFactory {
	return core.PluginFactory{
		Name: PluginName,
		Build: func(in core.FactoryInput) (core.Plugin, error) {
			var opts Options
			if err := in.Decode(&opts); err != nil {
				return nil, err
			}
			if err := opts.Validate(); err != nil {
				return nil, err
			}
			return New(opts), nil
		},
	}
}

// Meta implements [core.Plugin]. The plugin has no routes, so it has no
// mount path.
func (p *Plugin) Meta() core.PluginMeta {
	return core.PluginMeta{Name: PluginName}
}

// Version implements [core.Plugin].
func (p *Plugin) Version() string {
	return pluginVersion
}

// Init implements [core.Plugin]. It reports options that Options.Validate
// refuses, for a program that makes the plugin with New. It writes nothing:
// config validate -database runs it too, and must change nothing.
func (p *Plugin) Init(*core.AuthContext) error {
	return p.opts.Validate()
}

// Declare implements [core.Plugin]. The plugin declares nothing, since it
// only hooks points that core declares.
func (p *Plugin) Declare(*core.PluginInitContext) error {
	return nil
}

// Register implements [core.Plugin]. It hooks the two writes that give a
// user an email address:
//
//   - data.user.beforeCreate: every new user, whichever plugin signs it up,
//     such as emailpassword or oauth
//   - data.user.beforeUpdate: a change of address, such as the one that the
//     emailverification plugin confirms
//
// A refusal stops the write, and the client gets ErrorCodeDomainNotAllowed.
func (p *Plugin) Register(reg core.HookRegistry) error {
	if err := reg.OnBefore(hooks.HookUserBeforeCreate, p.checkNewUser, nil); err != nil {
		return err
	}
	return reg.OnBefore(hooks.HookUserBeforeUpdate, p.checkChanges, nil)
}

// checkNewUser handles data.user.beforeCreate. It refuses the row of a new
// user unless its email address is at an allowed domain. A row without an
// address is refused too.
func (p *Plugin) checkNewUser(_ *core.HookContext, row behemoth.M) (behemoth.M, error) {
	email, _ := row[models.UserEmail].(string)
	return nil, p.check(email)
}

// checkChanges handles data.user.beforeUpdate. It refuses the changes of an
// update that sets the email address to one outside the allowed domains. An
// update that leaves the address alone passes.
func (p *Plugin) checkChanges(_ *core.HookContext, changes behemoth.M) (behemoth.M, error) {
	value, changed := changes[models.UserEmail]
	if !changed {
		return nil, nil
	}
	email, _ := value.(string)
	return nil, p.check(email)
}

// check returns the error with ErrorCodeDomainNotAllowed unless email is an
// address at one of the allowed domains.
func (p *Plugin) check(email string) error {
	domain := ""
	if at := strings.LastIndexByte(email, '@'); at >= 0 {
		domain = normalize(email[at+1:])
	}
	if p.allowed[domain] {
		return nil
	}
	// The internal message names only the domain: the log keeps it, and an
	// address is personal data.
	const op = "emaildomains.check"
	return &errs.DomainError{
		Category:        errs.CategoryForbidden,
		Op:              op,
		Code:            ErrorCodeDomainNotAllowed,
		PublicMessage:   "email addresses at this domain are not allowed",
		InternalMessage: fmt.Sprintf("%s: the domain %q is not in allowed", op, domain),
	}
}

// normalize returns domain in lower case, without the spaces around it.
func normalize(domain string) string {
	return strings.ToLower(strings.TrimSpace(domain))
}
