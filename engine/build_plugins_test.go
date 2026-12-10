package engine

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/errs"
)

// fakeOptions are the options of the plugins that fakeFactory builds.
type fakeOptions struct {
	Size int          `config:"size"`
	Tag  fmt.Stringer `config:"tag"`
}

// tag is the fmt.Stringer that a test's config.With decodes.
type tag string

func (t tag) String() string { return string(t) }

// builtPlugin is a plugin that a test factory built.
type builtPlugin struct {
	name string
	opts fakeOptions
}

func (p *builtPlugin) Meta() core.PluginMeta                 { return core.PluginMeta{Name: p.name} }
func (p *builtPlugin) Version() string                       { return "test" }
func (p *builtPlugin) Init(*core.AuthContext) error          { return nil }
func (p *builtPlugin) Declare(*core.PluginInitContext) error { return nil }
func (p *builtPlugin) Register(core.HookRegistry) error      { return nil }

// fakeFactory returns a factory for the plugin name, which needs the plugins
// needs. Its Build decodes fakeOptions, fails on a negative size as a
// Validate would, and appends name to *log once it builds the plugin.
func fakeFactory(log *[]string, name string, needs ...string) core.PluginFactory {
	return core.PluginFactory{
		Name:  name,
		Needs: needs,
		Build: func(in core.FactoryInput) (core.Plugin, error) {
			var opts fakeOptions
			if err := in.Decode(&opts); err != nil {
				return nil, err
			}
			if opts.Size < 0 {
				return nil, errs.NewConfigurationError(name+".Options.Validate", "Options.Size is negative", nil)
			}
			*log = append(*log, name)
			return &builtPlugin{name: name, opts: opts}, nil
		},
	}
}

// names returns the PluginMeta.Name of each plugin.
func names(plugins []core.Plugin) []string {
	out := make([]string, len(plugins))
	for i, p := range plugins {
		out[i] = p.Meta().Name
	}
	return out
}

func TestBuildPluginsOrder(t *testing.T) {
	var log []string
	factories := []core.PluginFactory{
		fakeFactory(&log, "e", "a"),
		fakeFactory(&log, "b", "c"),
		fakeFactory(&log, "a"),
		fakeFactory(&log, "c"),
		fakeFactory(&log, "unused"),
	}
	plugins, err := BuildPlugins(factories, map[string]any{
		"a": nil, // a section without a value
		"b": map[string]any{"size": 2},
		"c": map[string]any{},
		"e": nil,
	})
	require.NoError(t, err)

	// a and c need nothing, and a comes first by name. b needs c, and e
	// needs a: by name alone, b would come before c.
	assert.Equal(t, []string{"a", "c", "b", "e"}, names(plugins))
	assert.Equal(t, []string{"a", "c", "b", "e"}, log, "a plugin the file doesn't name isn't built")
	assert.Equal(t, 2, plugins[2].(*builtPlugin).opts.Size, "b's section is decoded")
}

func TestBuildPluginsGivesOnlyTheNeededPlugins(t *testing.T) {
	var log []string
	var got map[string]core.Plugin
	needsC := core.PluginFactory{
		Name:  "b",
		Needs: []string{"c"},
		Build: func(in core.FactoryInput) (core.Plugin, error) {
			got = map[string]core.Plugin{"a": in.Plugin("a"), "b": in.Plugin("b"), "c": in.Plugin("c")}
			return &builtPlugin{name: "b"}, nil
		},
	}
	plugins, err := BuildPlugins([]core.PluginFactory{fakeFactory(&log, "a"), needsC, fakeFactory(&log, "c")},
		map[string]any{"a": nil, "b": nil, "c": nil})
	require.NoError(t, err)
	require.Equal(t, []string{"a", "c", "b"}, names(plugins))

	assert.Same(t, plugins[1], got["c"])
	assert.Nil(t, got["a"], "a is built, and b doesn't need it")
	assert.Nil(t, got["b"])
}

func TestBuildPluginsPassesTheDecoderOptions(t *testing.T) {
	var log []string
	factories := []core.PluginFactory{fakeFactory(&log, "a")}
	section := map[string]any{"a": map[string]any{"tag": "blue"}}
	withTag := config.With(func(value any) (fmt.Stringer, error) {
		s, ok := value.(string)
		if !ok {
			return nil, errors.New("want a string")
		}
		return tag(s), nil
	})

	plugins, err := BuildPlugins(factories, section, withTag)
	require.NoError(t, err)
	assert.Equal(t, "blue", plugins[0].(*builtPlugin).opts.Tag.String())

	_, err = BuildPlugins(factories, section)
	assert.ErrorContains(t, err, "a.tag: ", "an interface field without a With")

	_, err = BuildPlugins(factories, map[string]any{"a": map[string]any{"size": "big"}}, config.Prefix("plugins"))
	assert.ErrorContains(t, err, "BuildPlugins: a.size: ", "the plugin's name replaces a Prefix")
}

func TestBuildPluginsSplitsJoinedErrors(t *testing.T) {
	var log []string
	_, err := BuildPlugins([]core.PluginFactory{fakeFactory(&log, "a")},
		map[string]any{"a": map[string]any{"size": "big", "colour": "red"}})
	require.Error(t, err)

	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
	lines := strings.Split(err.Error(), "\n")
	require.Len(t, lines, 2, "%v", err)
	assert.True(t, strings.HasPrefix(lines[0], "BuildPlugins: a.colour: unknown key"), lines[0])
	assert.True(t, strings.HasPrefix(lines[1], "BuildPlugins: a.size: "), lines[1])

	var decodeErr *config.Error
	require.ErrorAs(t, err, &decodeErr, "the decoder's error stays reachable")
	assert.Equal(t, "a.colour", decodeErr.Path)
}

func TestBuildPluginsReportsEveryPlugin(t *testing.T) {
	var log []string
	factories := []core.PluginFactory{
		fakeFactory(&log, "a"),
		fakeFactory(&log, "b", "c"),
		fakeFactory(&log, "c"),
		fakeFactory(&log, "d"),
	}
	sections := map[string]any{
		"a":  map[string]any{"size": -1},
		"b":  map[string]any{"size": "big"},
		"c":  map[string]any{"size": -1},
		"d":  nil,
		"zz": nil,
	}

	plugins, err := BuildPlugins(factories, sections)
	require.Error(t, err)
	assert.Nil(t, plugins)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
	assert.Equal(t, strings.Join([]string{
		`BuildPlugins: no plugin is named "zz"; the plugins are: a, b, c, d`,
		`BuildPlugins: a.Options.Validate: Options.Size is negative`,
		`BuildPlugins: c.Options.Validate: Options.Size is negative`,
	}, "\n"), err.Error(), "b needs c, which failed, so b is skipped")
	assert.Equal(t, []string{"d"}, log)

	for range 20 {
		_, again := BuildPlugins(factories, sections)
		require.Equal(t, err.Error(), again.Error(), "the same file gets the same report")
	}
}

func TestBuildPluginsMissingNeeds(t *testing.T) {
	var log []string
	factories := []core.PluginFactory{
		fakeFactory(&log, "b", "c"),
		fakeFactory(&log, "c"),
		fakeFactory(&log, "e", "a", "x"),
		fakeFactory(&log, "a"),
	}

	_, err := BuildPlugins(factories, map[string]any{"a": nil, "b": nil, "e": nil})
	require.Error(t, err)
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
	assert.Equal(t, strings.Join([]string{
		`BuildPlugins: b needs the plugin "c", and the file has no section for it`,
		`BuildPlugins: e needs the plugin "x", and no factory builds it`,
	}, "\n"), err.Error())
	assert.Equal(t, []string{"a"}, log)
}

func TestBuildPluginsFactoryMistakes(t *testing.T) {
	var log []string
	cases := map[string]struct {
		factories []core.PluginFactory
		want      string
	}{
		"no name": {[]core.PluginFactory{fakeFactory(&log, "a"), fakeFactory(&log, "")},
			`BuildPlugins: factories[1] has no Name`},
		"no Build": {[]core.PluginFactory{{Name: "a"}},
			`BuildPlugins: the factory "a" has no Build`},
		"one name twice": {[]core.PluginFactory{fakeFactory(&log, "a"), fakeFactory(&log, "b"), fakeFactory(&log, "a")},
			`BuildPlugins: two factories have the name "a"`},
		"a cycle": {[]core.PluginFactory{fakeFactory(&log, "q", "p"), fakeFactory(&log, "p", "q"), fakeFactory(&log, "a")},
			`BuildPlugins: the factories' Needs form a cycle, where each plugin needs the next: p -> q -> p`},
		"a plugin that needs itself": {[]core.PluginFactory{fakeFactory(&log, "p", "p")},
			`BuildPlugins: the factories' Needs form a cycle, where each plugin needs the next: p -> p`},
	}
	for name, tc := range cases {
		// The file names only a, so a cycle fails even where the file
		// doesn't use it: the mistake is in the program.
		_, err := BuildPlugins(tc.factories, map[string]any{"a": nil})
		require.Error(t, err, name)
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%s: %v", name, err)
		assert.Equal(t, tc.want, err.Error(), name)
	}
	assert.Empty(t, log, "nothing is built")
}

func TestBuildPluginsChecksWhatBuildReturns(t *testing.T) {
	boom := errors.New("boom")
	cases := map[string]struct {
		build func(core.FactoryInput) (core.Plugin, error)
		want  string
	}{
		"no plugin": {func(core.FactoryInput) (core.Plugin, error) { return nil, nil },
			`BuildPlugins: the factory "a" returned no plugin`},
		"another name": {func(core.FactoryInput) (core.Plugin, error) { return &builtPlugin{name: "b"}, nil },
			`BuildPlugins: the factory "a" built a plugin whose PluginMeta.Name is "b"`},
		"a plain error": {func(core.FactoryInput) (core.Plugin, error) { return nil, boom },
			`BuildPlugins: boom`},
	}
	for name, tc := range cases {
		_, err := BuildPlugins([]core.PluginFactory{{Name: "a", Build: tc.build}}, map[string]any{"a": nil})
		require.Error(t, err, name)
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%s: %v", name, err)
		assert.Equal(t, tc.want, err.Error(), name)
	}

	_, err := BuildPlugins([]core.PluginFactory{{Name: "a", Build: cases["a plain error"].build}}, map[string]any{"a": nil})
	assert.ErrorIs(t, err, boom, "Build's error stays reachable")
}

// emptyJoin is an error that says it joins errors, and joins none.
type emptyJoin struct{}

func (emptyJoin) Error() string   { return "empty join" }
func (emptyJoin) Unwrap() []error { return []error{nil} }

func TestBuildPluginsReportsAnEmptyJoin(t *testing.T) {
	failing := core.PluginFactory{Name: "a", Build: func(core.FactoryInput) (core.Plugin, error) { return nil, emptyJoin{} }}
	_, err := BuildPlugins([]core.PluginFactory{failing}, map[string]any{"a": nil})
	assert.EqualError(t, err, "BuildPlugins: empty join")
}

func TestBuildPluginsWithoutSections(t *testing.T) {
	var log []string
	plugins, err := BuildPlugins([]core.PluginFactory{fakeFactory(&log, "a")}, nil)
	require.NoError(t, err)
	assert.Empty(t, plugins)
	assert.Empty(t, log)

	_, err = BuildPlugins(nil, map[string]any{"a": nil})
	assert.EqualError(t, err, `BuildPlugins: no plugin is named "a"; the plugins are: none`)
}
