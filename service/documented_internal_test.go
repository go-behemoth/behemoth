package service

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDocumentedFile checks the configuration file and the variables that the
// API page shows, the first yaml block and the first bash block of
// docs/api/service.md. A reader copies them, so they have to work.
func TestDocumentedFile(t *testing.T) {
	page, err := os.ReadFile("../docs/api/service.md")
	require.NoError(t, err)
	block := func(language string) string {
		_, rest, ok := strings.Cut(string(page), "\n```"+language+"\n")
		require.True(t, ok, "the page has no %s block", language)
		code, _, ok := strings.Cut(rest, "\n```\n")
		require.True(t, ok, "the %s block has no end", language)
		return code
	}
	path := writeFile(t, block("yaml"))

	_, app, err := prepare(path, nil, Factories(), Openers())
	require.NoError(t, err)
	assert.Equal(t, []string{"emailpassword", "magiclink"}, app.Order)

	var environ []string
	for line := range strings.Lines(block("bash")) {
		// The shell removes the quotes around a value.
		name, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		require.True(t, ok, line)
		environ = append(environ, name+"="+strings.Trim(value, "'"))
	}
	cfg, _, err := prepare(path, environ, Factories(), Openers())
	require.NoError(t, err)
	assert.Equal(t, "mysql", cfg.Database.Adapter)
	assert.Equal(t, []string{"https://app.example.com", "https://admin.example.com"}, cfg.Router.TrustedOrigins)
	assert.Equal(t, "10m", cfg.Plugins["magiclink"].(map[string]any)["ttl"])
}
