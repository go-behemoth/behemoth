package service

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDocumentedFile checks the configuration file and the variables that the
// API page shows, in two sections of docs/api/service.md. A reader copies
// them, so they have to work.
func TestDocumentedFile(t *testing.T) {
	page, err := os.ReadFile("../docs/api/service.md")
	require.NoError(t, err)
	// block returns the first code block in language below heading.
	block := func(heading, language string) string {
		_, section, ok := strings.Cut(string(page), "\n"+heading+"\n")
		require.True(t, ok, "the page has no heading %q", heading)
		_, rest, ok := strings.Cut(section, "\n```"+language+"\n")
		require.True(t, ok, "the page has no %s block below %q", language, heading)
		code, _, ok := strings.Cut(rest, "\n```\n")
		require.True(t, ok, "the %s block has no end", language)
		return code
	}
	path := writeFile(t, block("## Write the file", "yaml"))

	_, app, err := prepare(path, nil, Factories(), Openers())
	require.NoError(t, err)
	assert.Equal(t, []string{"emailpassword", "magiclink"}, app.Order)

	var environ []string
	for line := range strings.Lines(block("## Override a key with a variable", "bash")) {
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
