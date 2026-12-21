package service

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/telemetry"
)

const trustedOrigin = "https://app.example.com"

// corsNext is the handler behind cors in its tests. It answers 200, with a
// Vary of its own.
type corsNext struct{ called bool }

func (n *corsNext) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	n.called = true
	w.Header().Add("Vary", "Accept-Encoding")
	w.WriteHeader(http.StatusOK)
}

// corsWith returns cors in front of next under delivery, with trustedOrigin
// trusted, and the log it writes to.
func corsWith(t *testing.T, next http.Handler, delivery httpapi.TokenDelivery) (*cors, *logBuffer) {
	t.Helper()
	trusted, err := core.NewTrustedOrigins([]string{trustedOrigin})
	require.NoError(t, err)
	out := &logBuffer{}
	logger := telemetry.NewSlogLogger(slog.New(slog.NewJSONHandler(out, &slog.HandlerOptions{Level: slog.LevelDebug})))
	router := httpapi.RouterConfig{Carrier: httpapi.TokenCarrierConfig{Delivery: delivery}}
	return newCORS(next, trusted, router, "X-Request-ID", []string{http.MethodGet, http.MethodPost}, logger), out
}

// through sends method to /api/auth/sign-in/email through c, with the
// headers in header, and returns the answer.
func through(t *testing.T, c *cors, method string, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), method, "/api/auth/sign-in/email", nil)
	request.Header = header
	recorder := httptest.NewRecorder()
	c.ServeHTTP(recorder, request)
	return recorder
}

// preflight returns the headers of a browser's preflight from origin for a
// POST with a JSON body.
func preflight(origin string) http.Header {
	return http.Header{
		"Origin":                         {origin},
		"Access-Control-Request-Method":  {http.MethodPost},
		"Access-Control-Request-Headers": {"content-type"},
	}
}

// Credentials are allowed under the deliveries that read a cookie, the
// default among them.
var deliveries = map[httpapi.TokenDelivery]bool{
	"":                     true,
	httpapi.DeliveryCookie: true,
	httpapi.DeliveryBoth:   true,
	httpapi.DeliveryHeader: false,
	httpapi.DeliveryBody:   false,
}

// credentials returns the Access-Control-Allow-Credentials of a delivery.
func credentials(delivery httpapi.TokenDelivery) string {
	if deliveries[delivery] {
		return "true"
	}
	return ""
}

// A preflight from a trusted origin gets 204, and next doesn't see it.
func TestCORSPreflight(t *testing.T) {
	for delivery := range deliveries {
		t.Run(string(delivery), func(t *testing.T) {
			next := &corsNext{}
			c, out := corsWith(t, next, delivery)
			answer := through(t, c, http.MethodOptions, preflight(trustedOrigin))
			assert.Equal(t, http.StatusNoContent, answer.Code)
			assert.Empty(t, answer.Body.String())
			assert.False(t, next.called)
			assert.Equal(t, withoutEmpty(http.Header{
				"Vary":                             {"Origin"},
				"Access-Control-Allow-Origin":      {trustedOrigin},
				"Access-Control-Allow-Methods":     {"GET, POST"},
				"Access-Control-Allow-Headers":     {"Content-Type, Authorization, X-Request-ID"},
				"Access-Control-Max-Age":           {"7200"},
				"Access-Control-Allow-Credentials": headerValues(credentials(delivery)),
			}), withoutEmpty(answer.Header()))
			assert.Empty(t, out.String())
		})
	}
}

// headerValues returns value as the values of a header, or nil for "".
func headerValues(value string) []string {
	if value == "" {
		return nil
	}
	return []string{value}
}

// withoutEmpty returns header without the names that have no value.
func withoutEmpty(header http.Header) http.Header {
	out := http.Header{}
	for name, values := range header {
		if len(values) > 0 {
			out[name] = values
		}
	}
	return out
}

// A preflight from another origin gets 403, in the shape of every error and
// without a CORS header. The log quotes the origin, cut to its first 256
// bytes.
func TestCORSRefusesAPreflightFromAnotherOrigin(t *testing.T) {
	for name, header := range map[string]http.Header{
		"another origin": preflight("https://evil.example.com"),
		"a subdomain":    preflight("https://www.app.example.com"),
		"another port":   preflight("https://app.example.com:8443"),
		"plain http":     preflight("http://app.example.com"),
		"null":           preflight("null"),
		"no origin":      {"Access-Control-Request-Method": {http.MethodPost}},
		"two origins": {
			"Origin":                        {trustedOrigin, trustedOrigin},
			"Access-Control-Request-Method": {http.MethodPost},
		},
	} {
		t.Run(name, func(t *testing.T) {
			next := &corsNext{}
			c, out := corsWith(t, next, httpapi.DeliveryCookie)
			answer := through(t, c, http.MethodOptions, header)
			assert.Equal(t, http.StatusForbidden, answer.Code)
			assert.JSONEq(t, `{"error": "request from an untrusted origin", "code": "untrusted_origin"}`, answer.Body.String())
			assert.False(t, next.called)
			assert.Equal(t, []string{"Origin"}, answer.Header().Values("Vary"))
			assert.Regexp(t, "^[0-9a-f]{32}$", answer.Header().Get("X-Request-ID"))
			for name := range answer.Header() {
				assert.False(t, strings.HasPrefix(name, "Access-Control-"), name)
			}
			lines := out.lines(t)
			require.Len(t, lines, 1, out.String())
			assert.Equal(t, "DEBUG", lines[0]["level"])
			assert.EqualValues(t, http.StatusForbidden, lines[0][telemetry.FieldStatus])
			assert.True(t, strings.HasPrefix(lines[0][telemetry.FieldError].(string), "a preflight from an origin that router.trusted_origins doesn't list: "))
		})
	}

	c, out := corsWith(t, &corsNext{}, httpapi.DeliveryCookie)
	long := "https://" + strings.Repeat("a", 300) + ".example.com"
	through(t, c, http.MethodOptions, preflight(long))
	logged := strings.TrimPrefix(out.lines(t)[0][telemetry.FieldError].(string), "a preflight from an origin that router.trusted_origins doesn't list: ")
	assert.Equal(t, long[:256], logged)
}

// A request from a trusted origin reaches next, and its answer lets the origin
// read it, with the headers that a client reads.
func TestCORSLetsATrustedOriginRead(t *testing.T) {
	for delivery := range deliveries {
		t.Run(string(delivery), func(t *testing.T) {
			next := &corsNext{}
			c, _ := corsWith(t, next, delivery)
			answer := through(t, c, http.MethodPost, http.Header{"Origin": {trustedOrigin}})
			assert.True(t, next.called)
			assert.Equal(t, http.StatusOK, answer.Code)
			assert.Equal(t, withoutEmpty(http.Header{
				"Vary":                             {"Origin", "Accept-Encoding"},
				"Access-Control-Allow-Origin":      {trustedOrigin},
				"Access-Control-Expose-Headers":    {"Set-Auth-Token, Retry-After, X-Request-ID"},
				"Access-Control-Allow-Credentials": headerValues(credentials(delivery)),
			}), withoutEmpty(answer.Header()))
		})
	}
}

// A request from another origin, or without one, reaches next without a CORS
// header. So does an OPTIONS request that isn't a preflight.
func TestCORSLeavesOtherRequests(t *testing.T) {
	for name, request := range map[string]struct {
		method string
		header http.Header
	}{
		"another origin":   {http.MethodPost, http.Header{"Origin": {"https://evil.example.com"}}},
		"no origin":        {http.MethodPost, http.Header{}},
		"an OPTIONS alone": {http.MethodOptions, http.Header{}},
		"null":             {http.MethodGet, http.Header{"Origin": {"null"}}},
		"two origins":      {http.MethodPost, http.Header{"Origin": {trustedOrigin, trustedOrigin}}},
	} {
		t.Run(name, func(t *testing.T) {
			next := &corsNext{}
			c, out := corsWith(t, next, httpapi.DeliveryCookie)
			answer := through(t, c, request.method, request.header)
			assert.True(t, next.called)
			assert.Equal(t, http.Header{"Vary": {"Origin", "Accept-Encoding"}}, withoutEmpty(answer.Header()))
			assert.Empty(t, out.String())
		})
	}

	// An OPTIONS request from a trusted origin that isn't a preflight reaches
	// next too, and can read its answer.
	next := &corsNext{}
	c, _ := corsWith(t, next, httpapi.DeliveryCookie)
	answer := through(t, c, http.MethodOptions, http.Header{"Origin": {trustedOrigin}})
	assert.True(t, next.called)
	assert.Equal(t, trustedOrigin, answer.Header().Get("Access-Control-Allow-Origin"))
}

// Without a route, a preflight lists no method.
func TestCORSWithoutRoutes(t *testing.T) {
	trusted, err := core.NewTrustedOrigins([]string{trustedOrigin})
	require.NoError(t, err)
	c := newCORS(&corsNext{}, trusted, httpapi.RouterConfig{}, "X-Request-ID", nil, quiet().Logger)
	answer := through(t, c, http.MethodOptions, preflight(trustedOrigin))
	assert.Equal(t, http.StatusNoContent, answer.Code)
	assert.NotContains(t, answer.Header(), "Access-Control-Allow-Methods")
}

// routeMethods keeps the methods of the routes it mounts, sorted and once
// each, and mounts them with the driver it wraps.
func TestRouteMethods(t *testing.T) {
	inner := &routes{}
	driver := &routeMethods{FrameworkDriver: inner}
	ok := func(*httpapi.RequestContext) error { return nil }
	require.NoError(t, driver.Mount(
		httpapi.Route{Method: http.MethodPost, Path: "/a", Handler: ok},
		httpapi.Route{Method: http.MethodGet, Path: "/b", Handler: ok},
		httpapi.Route{Method: http.MethodPost, Path: "/c", Handler: ok},
	))
	require.NoError(t, driver.Mount(httpapi.Route{Method: http.MethodDelete, Path: "/d", Handler: ok}))
	assert.Equal(t, []string{http.MethodDelete, http.MethodGet, http.MethodPost}, driver.methods)
	assert.Equal(t, []string{"/a", "/b", "/c", "/d"}, inner.paths)

	failing := &routeMethods{FrameworkDriver: failingDriver{}}
	assert.EqualError(t, failing.Mount(httpapi.Route{Method: http.MethodGet, Path: "/a", Handler: ok}), "the mux refused it")
}

type failingDriver struct{}

func (failingDriver) Mount(...httpapi.Route) error { return errors.New("the mux refused it") }
