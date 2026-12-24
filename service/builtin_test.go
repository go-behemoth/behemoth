package service_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/secretsource"
	"github.com/go-behemoth/behemoth/service"
	"github.com/go-behemoth/behemoth/storage/database"
	"github.com/go-behemoth/behemoth/storage/keyvalue"
)

// factoryNames returns the names of the factories, in their order.
func factoryNames(factories []core.PluginFactory) []string {
	names := make([]string, len(factories))
	for i, f := range factories {
		names[i] = f.Name
	}
	return names
}

// A plugin added to the repository has to be added to Builtin too. A plugin
// is a directory of plugins/ with a factory.go, and its name is the
// directory's.
func TestBuiltinHasEveryPluginOfTheRepository(t *testing.T) {
	const plugins = "../plugins"
	if _, err := os.Stat(plugins); errors.Is(err, fs.ErrNotExist) {
		t.Skip("the module is outside the repository, so there is no list to compare with")
	}
	files, err := filepath.Glob(filepath.Join(plugins, "*", "factory.go"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	var want []string
	for _, f := range files {
		want = append(want, filepath.Base(filepath.Dir(f)))
	}
	assert.Equal(t, want, factoryNames(service.Builtin().Plugins), "Glob sorts the files, and Builtin sorts the plugins by name")
}

// One file can use every plugin: they all build from their sections, and
// Prepare finds no conflict between them.
func TestBuiltinBuildsEveryPluginTogether(t *testing.T) {
	sections := map[string]any{
		"emailpassword":     nil,
		"emailverification": map[string]any{"link_url": "https://app.example.com/verify"},
		"magiclink":         map[string]any{"link_url": "https://app.example.com/magic"},
		"oauth": map[string]any{
			"callback_url": "https://auth.example.com/oauth/callback",
			"providers": []any{map[string]any{
				"kind": "github", "client_id": "id", "client_secret": map[string]any{"env": "GITHUB_SECRET"},
			}},
		},
		"phonenumber": nil,
		"twofactor":   map[string]any{"issuer": "Example"},
		"username":    nil,
		"webhooks": map[string]any{"callouts": []any{map[string]any{
			"point": "auth.signUp.before", "url": "https://hooks.example.com/sign-up",
			"secret": map[string]any{"file": "/run/secrets/hooks"},
		}}},
	}
	factories := service.Builtin().Plugins
	require.Len(t, sections, len(factories), "a section for each plugin")

	plugins, err := engine.BuildPlugins(factories, sections, config.With(secretsource.Decode))
	require.NoError(t, err)
	app, err := engine.Prepare(plugins, engine.PrepareConfig{})
	require.NoError(t, err)
	assert.ElementsMatch(t, factoryNames(factories), app.Order)
}

// The openers have the names the file uses, and each finds its database/sql
// driver. Without the driver, Open fails with a configuration error before it
// connects. With it, the connection to a port where nothing listens fails.
func TestOpenersFindTheirDrivers(t *testing.T) {
	dsns := map[string]string{
		"mysql":    "user:secret@tcp(127.0.0.1:1)/app",
		"postgres": "postgres://user:secret@127.0.0.1:1/app?sslmode=disable",
	}
	openers := service.Builtin().Databases
	var names []string
	for _, o := range openers {
		names = append(names, o.Name)
	}
	assert.Equal(t, []string{"mysql", "postgres"}, names)

	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TEST_DSN", dsns[name])
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			_, err := database.Open(ctx, openers, database.Config{
				Adapter: name, DSN: secretsource.Variable{Name: "TEST_DSN"},
			}, nil, nil)
			require.Error(t, err)
			assert.ErrorContains(t, err, "refused")
			assert.False(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
		})
	}
}

// The Redis opener has the name the file uses, and reaches the server that the
// URL names: the connection to a port where nothing listens fails.
func TestBuiltinHasRedis(t *testing.T) {
	openers := service.Builtin().KeyValueStorages
	require.Len(t, openers, 1)
	assert.Equal(t, "redis", openers[0].Name)

	t.Setenv("TEST_REDIS_URL", "redis://:secret@127.0.0.1:1/0")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := keyvalue.Open(ctx, openers, keyvalue.Config{Adapter: "redis", URL: secretsource.Variable{Name: "TEST_REDIS_URL"}})
	require.Error(t, err)
	assert.ErrorContains(t, err, "refused")
	assert.False(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
}

// A program changes the lists it gets, which must not reach the next caller.
func TestBuiltinReturnsNewListsOnEachCall(t *testing.T) {
	parts := service.Builtin()
	parts.Plugins[0].Name, parts.Databases[0].Name, parts.KeyValueStorages[0].Name = "changed", "changed", "changed"
	again := service.Builtin()
	assert.Equal(t, "emailpassword", again.Plugins[0].Name)
	assert.Equal(t, "mysql", again.Databases[0].Name)
	assert.Equal(t, "redis", again.KeyValueStorages[0].Name)
}
