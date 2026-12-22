package emaildomains

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/models"
)

func TestValidate(t *testing.T) {
	assert.NoError(t, Options{Allowed: []string{"example.com", " Example.org "}}.Validate())

	for name, allowed := range map[string][]string{
		"no list":      nil,
		"an empty one": {},
		"empty entry":  {"example.com", ""},
		"blank entry":  {"  "},
		"an address":   {"ada@example.com"},
		"inner space":  {"example .com"},
	} {
		t.Run(name, func(t *testing.T) {
			err := Options{Allowed: allowed}.Validate()
			assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "got %v", err)
		})
	}
}

// The factory decodes the section, and refuses one that Validate refuses
// or that has a key Options doesn't have.
func TestFactory(t *testing.T) {
	build := func(section map[string]any) (core.Plugin, error) {
		return Factory().Build(core.FactoryInput{
			Decode: func(options any) error { return config.Decode(section, options) },
		})
	}

	plugin, err := build(map[string]any{"allowed": []any{"example.com"}})
	require.NoError(t, err)
	assert.Equal(t, PluginName, plugin.Meta().Name)

	_, err = build(map[string]any{})
	assert.ErrorContains(t, err, "allowed lists no domain")

	_, err = build(map[string]any{"allowed": []any{"example.com"}, "allow": []any{"example.org"}})
	assert.ErrorContains(t, err, "allow")
}

func TestInitReportsWrongOptions(t *testing.T) {
	assert.NoError(t, New(Options{Allowed: []string{"example.com"}}).Init(nil))
	assert.Error(t, New(Options{}).Init(nil))
}

func TestCheckNewUser(t *testing.T) {
	p := New(Options{Allowed: []string{"Example.com", "example.org"}})

	for _, email := range []string{"ada@example.com", "ada@EXAMPLE.COM", "grace@example.org"} {
		_, err := p.checkNewUser(nil, behemoth.M{models.UserEmail: email})
		assert.NoError(t, err, email)
	}

	for _, email := range []string{
		"ada@example.net",
		"ada@mail.example.com", // a subdomain needs an entry of its own
		"ada@example.com.evil.test",
		"example.com",
		"",
	} {
		_, err := p.checkNewUser(nil, behemoth.M{models.UserEmail: email})
		assert.True(t, errs.IsCode(err, ErrorCodeDomainNotAllowed), "%q: got %v", email, err)
		assert.True(t, errs.IsCategory(err, errs.CategoryForbidden), "%q: the client gets a 403", email)
	}

	_, err := p.checkNewUser(nil, behemoth.M{})
	assert.True(t, errs.IsCode(err, ErrorCodeDomainNotAllowed), "a row without an address is refused: %v", err)
}

func TestCheckChanges(t *testing.T) {
	p := New(Options{Allowed: []string{"example.com"}})

	_, err := p.checkChanges(nil, behemoth.M{models.UserEmail: "ada@example.com"})
	assert.NoError(t, err)

	_, err = p.checkChanges(nil, behemoth.M{"name": "Ada"})
	assert.NoError(t, err, "an update that leaves the address alone passes")

	_, err = p.checkChanges(nil, behemoth.M{models.UserEmail: "ada@example.net"})
	assert.True(t, errs.IsCode(err, ErrorCodeDomainNotAllowed), "got %v", err)
}

// The refusal names the domain and keeps the address out of the log.
func TestRefusalLeavesTheAddressOut(t *testing.T) {
	_, err := New(Options{Allowed: []string{"example.com"}}).checkNewUser(nil, behemoth.M{models.UserEmail: "ada@example.net"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"example.net"`)
	assert.NotContains(t, err.Error(), "ada")
}

func TestRegisterHooksBothWrites(t *testing.T) {
	reg := &recordingRegistry{}
	require.NoError(t, New(Options{Allowed: []string{"example.com"}}).Register(reg))
	assert.Equal(t, []core.HookPoint{hooks.HookUserBeforeCreate, hooks.HookUserBeforeUpdate}, reg.before)
}

// recordingRegistry is a core.HookRegistry that keeps the points of the
// before handlers registered on it.
type recordingRegistry struct {
	before []core.HookPoint
}

func (r *recordingRegistry) OnBefore(point core.HookPoint, _ core.BeforeHookFunc, _ *core.HookOptions) error {
	r.before = append(r.before, point)
	return nil
}

func (r *recordingRegistry) OnAfter(core.HookPoint, core.AfterHookFunc, *core.HookOptions) error {
	return nil
}

func (r *recordingRegistry) OnFailed(core.HookPoint, core.FailedHookFunc, *core.HookOptions) error {
	return nil
}
