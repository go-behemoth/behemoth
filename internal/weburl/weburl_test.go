package weburl_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/internal/weburl"
)

func TestIsLoopback(t *testing.T) {
	for _, host := range []string{"localhost", "127.0.0.1", "127.8.9.1", "::1"} {
		assert.True(t, weburl.IsLoopback(host), host)
	}
	for _, host := range []string{"", "app.example.com", "localhost.example.com", "10.0.0.1", "192.168.1.20", "0.0.0.0", "fe80::1"} {
		assert.False(t, weburl.IsLoopback(host), host)
	}
}

// Every page may be https, or http on the user's own machine. Another http
// page needs allowInsecure, which allows nothing else.
func TestParsePage(t *testing.T) {
	for _, raw := range []string{
		"https://app.example.com/reset", "HTTPS://app.example.com/reset?from=email",
		"http://localhost:3000/reset", "http://127.0.0.1/reset", "http://[::1]:3000/reset",
	} {
		for _, allowInsecure := range []bool{false, true} {
			u, err := weburl.ParsePage(raw, allowInsecure)
			require.NoError(t, err, raw)
			assert.NotEmpty(t, u.Host, raw)
		}
	}
	for _, raw := range []string{
		"http://app.example.com/reset", "HTTP://app.example.com/reset", "http://192.168.1.20:3000/reset",
		"http://localhost.example.com/reset", "http://localhost@app.example.com/reset",
	} {
		_, err := weburl.ParsePage(raw, false)
		assert.ErrorContains(t, err, `"`+raw+`" is plain http`)
		assert.ErrorContains(t, err, "use https, or set AllowInsecureURL")
		u, err := weburl.ParsePage(raw, true)
		require.NoError(t, err, raw)
		assert.Equal(t, "http", u.Scheme, raw)
	}
	for _, raw := range []string{
		"", "/reset", "app.example.com/reset", "https:///reset", "http:///reset", "ftp://app.example.com/reset",
		"javascript:alert(1)", "https://app.example.com/%zz",
	} {
		for _, allowInsecure := range []bool{false, true} {
			_, err := weburl.ParsePage(raw, allowInsecure)
			assert.ErrorContains(t, err, `"`+raw+`" is not an absolute http or https URL`)
		}
	}
}
