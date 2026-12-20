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
)

// factoryNames returns the names of the factories, in their order.
func factoryNames(factories []core.PluginFactory) []string {
	names := make([]string, len(factories))
	for i, f := range factories {
		names[i] = f.Name
	}
	return names
}

// A plugin added to the repository has to be added to Factories too. A plugin
// is a directory of plugins/ with a factory.go, and its name is the
// directory's.
func TestFactoriesHoldsEveryPluginOfTheRepository(t *testing.T) {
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
	assert.Equal(t, want, factoryNames(service.Factories()), "Glob sorts the files, and Factories is sorted by name")
}

// One file can use every plugin: they all build from their sections, and
// Prepare finds no conflict between them.
func TestFactoriesBuildEveryPluginTogether(t *testing.T) {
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
	}
	factories := service.Factories()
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
	openers := service.Openers()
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

// A program appends its own entries to the lists, which must not reach the
// next caller.
func TestListsAreNewOnEachCall(t *testing.T) {
	service.Factories()[0].Name = "changed"
	assert.Equal(t, "emailpassword", service.Factories()[0].Name)
	service.Openers()[0].Name = "changed"
	assert.Equal(t, "mysql", service.Openers()[0].Name)
}
