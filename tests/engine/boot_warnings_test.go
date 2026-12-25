package engine_test

import (
	"context"
	"database/sql"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/plugins/emailverification"
	"github.com/go-behemoth/behemoth/plugins/magiclink"
	"github.com/go-behemoth/behemoth/plugins/oauth"
	"github.com/go-behemoth/behemoth/schema"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/telemetry/telemetrytest"
	"github.com/go-behemoth/behemoth/tests/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bootWarnings boots core with cfg and returns the Warn lines Boot wrote. It
// sets cfg.Telemetry to a recorder of its own.
func bootWarnings(t *testing.T, cfg engine.BootConfig) []telemetrytest.LogEntry {
	t.Helper()
	tel, rec := telemetrytest.New()
	cfg.Telemetry = tel
	_, err := boot(t, t.Context(), cfg)
	require.NoError(t, err)
	var warnings []telemetrytest.LogEntry
	for _, e := range rec.Logger.At(slog.LevelWarn) {
		if e.Fields[telemetry.FieldComponent] == "boot" {
			warnings = append(warnings, e)
		}
	}
	return warnings
}

// mountNothing is a FrameworkDriver that takes the routes and serves none.
// With it, Boot runs as it does in a process that serves them.
type mountNothing struct{}

func (mountNothing) Mount(...httpapi.Route) error { return nil }

// Boot warns while CookieInsecure is set and while BaseURL is empty, at a
// start that serves routes under a cookie delivery. A bearer delivery sets
// no cookie and runs no origin check, and a process without a driver serves
// no request, so neither gets a warning. Under a cookie delivery, Boot
// accepts CookieInsecure only with an http base URL, so each case that sets
// it under a cookie delivery has one.
func TestBootWarnsAboutAnInsecureCookieAndAMissingBaseURL(t *testing.T) {
	const (
		https    = "https://auth.example.com"
		plain    = "http://192.168.1.5:8080"
		insecure = "RouterConfig.Carrier.CookieInsecure is set"
		noBase   = "RouterConfig.BaseURL is not set"
	)
	served := mountNothing{}
	for name, tc := range map[string]struct {
		driver   httpapi.FrameworkDriver // nil: no route is served
		delivery httpapi.TokenDelivery
		insecure bool // CookieInsecure
		baseURL  string
		want     []string // each Warn line up to its semicolon, in order
	}{
		"a base URL and a Secure cookie":        {served, "", false, https, nil},
		"an insecure cookie":                    {served, "", true, plain, []string{insecure}},
		"an insecure cookie under DeliveryBoth": {served, httpapi.DeliveryBoth, true, plain, []string{insecure}},
		"CookieInsecure under DeliveryHeader":   {served, httpapi.DeliveryHeader, true, https, nil},
		"CookieInsecure under DeliveryBody":     {served, httpapi.DeliveryBody, true, plain, nil},
		"an insecure cookie without a driver":   {nil, "", true, plain, nil},
		"no base URL":                           {served, "", false, "", []string{noBase}},
		"no base URL under DeliveryHeader":      {served, httpapi.DeliveryHeader, false, "", nil},
		"no base URL without a driver":          {nil, "", false, "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			warnings := bootWarnings(t, engine.BootConfig{
				// A timeout, so that the warning about an unset one stays out.
				RateLimit: core.RateLimitConfig{Timeout: core.DefaultRateLimitTimeout},
				Router: httpapi.RouterConfig{
					BaseURL: tc.baseURL,
					Carrier: httpapi.TokenCarrierConfig{Delivery: tc.delivery, CookieInsecure: tc.insecure},
				},
				HTTP: tc.driver,
			})
			var got []string
			for _, w := range warnings {
				head, _, _ := strings.Cut(w.Message, ";")
				got = append(got, head)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// Without a base URL, Boot can't tell that browsers reach it over plain HTTP,
// where they drop the Secure session cookie. The warning names both settings
// that such a setup needs, and Boot starts with them without that warning.
func TestTheBaseURLWarningNamesTheCookieSettings(t *testing.T) {
	cfg := engine.BootConfig{
		HTTP:      mountNothing{},
		RateLimit: core.RateLimitConfig{Timeout: core.DefaultRateLimitTimeout},
	}
	warnings := bootWarnings(t, cfg)
	require.Len(t, warnings, 1)
	for _, want := range []string{"RouterConfig.BaseURL is not set", "set BaseURL to that http address", "RouterConfig.Carrier.CookieInsecure", "Secure session cookie", "Safari on localhost"} {
		assert.Contains(t, warnings[0].Message, want)
	}

	cfg.Router = httpapi.RouterConfig{BaseURL: "http://localhost:8080", Carrier: httpapi.TokenCarrierConfig{CookieInsecure: true}}
	for _, w := range bootWarnings(t, cfg) {
		assert.NotContains(t, w.Message, "BaseURL is not set")
	}
}

// A check (CheckOnly) warns about the cookie and the origins as a start that
// serves routes does, and refuses a driver, since it serves none.
func TestCheckOnlyWarnsAsAStartThatServes(t *testing.T) {
	cfg := engine.BootConfig{
		CheckOnly: true,
		RateLimit: core.RateLimitConfig{Timeout: core.DefaultRateLimitTimeout},
		Router:    httpapi.RouterConfig{BaseURL: "http://localhost:8080", Carrier: httpapi.TokenCarrierConfig{CookieInsecure: true}},
	}
	warnings := bootWarnings(t, cfg)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0].Message, "RouterConfig.Carrier.CookieInsecure is set")

	cfg.HTTP = mountNothing{}
	_, err := boot(t, t.Context(), cfg)
	assert.ErrorContains(t, err, "BootConfig.CheckOnly is set together with BootConfig.HTTP")
	assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration))
}

// Boot warns about the trusted origins served over plain HTTP while the
// base URL is https, at a start that serves routes under a cookie delivery.
// The warning's "origins" field lists them in the form the origin check
// compares. The warning leaves out localhost and the loopback addresses: a
// page from one of them does not cross the network.
func TestBootWarnsAboutPlainHTTPTrustedOrigins(t *testing.T) {
	const (
		https = "https://auth.example.com"
		head  = "RouterConfig.TrustedOrigins has plain-HTTP origins"
	)
	served := mountNothing{}
	for name, tc := range map[string]struct {
		driver   httpapi.FrameworkDriver // nil: no route is served
		delivery httpapi.TokenDelivery
		baseURL  string
		trusted  []string // TrustedOrigins
		want     []string // the warning's origins; nil = no warning
	}{
		"https origins only":               {served, "", https, []string{"https://app.example.com"}, nil},
		"an http origin":                   {served, "", https, []string{"https://app.example.com", "http://intranet.example.com"}, []string{"http://intranet.example.com"}},
		"origins in capitals":              {served, "", "HTTPS://Auth.example.com", []string{"HTTP://Intranet.example.com:80/", "http://10.0.0.5:3000"}, []string{"http://intranet.example.com", "http://10.0.0.5:3000"}},
		"localhost and loopback addresses": {served, "", https, []string{"http://localhost:3000", "http://127.0.0.1:3000", "http://[::1]:3000"}, nil},
		"under DeliveryBoth":               {served, httpapi.DeliveryBoth, https, []string{"http://intranet.example.com"}, []string{"http://intranet.example.com"}},
		"under DeliveryHeader":             {served, httpapi.DeliveryHeader, https, []string{"http://intranet.example.com"}, nil},
		"without a driver":                 {nil, "", https, []string{"http://intranet.example.com"}, nil},
		"an http base URL":                 {served, "", "http://192.168.1.5:8080", []string{"http://192.168.1.5:3000"}, nil},
		"no base URL":                      {served, "", "", []string{"http://intranet.example.com"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			warnings := bootWarnings(t, engine.BootConfig{
				RateLimit: core.RateLimitConfig{Timeout: core.DefaultRateLimitTimeout},
				Router: httpapi.RouterConfig{
					BaseURL:        tc.baseURL,
					TrustedOrigins: tc.trusted,
					// CookieInsecure where Boot requires it: with an http base URL.
					Carrier: httpapi.TokenCarrierConfig{Delivery: tc.delivery, CookieInsecure: strings.HasPrefix(tc.baseURL, "http://")},
				},
				HTTP: tc.driver,
			})
			var got [][]string // the origins of each warning about them
			for _, w := range warnings {
				if strings.HasPrefix(w.Message, head) {
					got = append(got, w.Fields["origins"].([]string))
				}
			}
			if tc.want == nil {
				assert.Empty(t, got)
				return
			}
			assert.Equal(t, [][]string{tc.want}, got)
		})
	}
}

// Boot warns while a password hash holds less memory than OWASP's minimum for
// its number of passes. OWASP counts five settings as equally strong, so none
// of them gets the warning, and neither do the defaults.
func TestBootWarnsAboutWeakPasswordHashes(t *testing.T) {
	const mib = 1024 // in KiB
	for name, tc := range map[string]struct {
		params *crypto.Params
		least  uint32 // the warning's least_memory_kib; 0: no warning
	}{
		"no params":                         {nil, 0},
		"all zero":                          {&crypto.Params{}, 0},
		"1 pass":                            {&crypto.Params{Memory: 46 * mib, Iterations: 1, Parallelism: 1}, 0},
		"2 passes":                          {&crypto.Params{Memory: 19 * mib, Iterations: 2, Parallelism: 1}, 0},
		"3 passes":                          {&crypto.Params{Memory: 12 * mib, Iterations: 3, Parallelism: 1}, 0},
		"4 passes":                          {&crypto.Params{Memory: 9 * mib, Iterations: 4, Parallelism: 1}, 0},
		"5 passes":                          {&crypto.Params{Memory: 7 * mib, Iterations: 5, Parallelism: 1}, 0},
		"more passes":                       {&crypto.Params{Memory: 7 * mib, Iterations: 20, Parallelism: 1}, 0},
		"1 pass over the default memory":    {&crypto.Params{Iterations: 1}, 0},
		"1 pass, under":                     {&crypto.Params{Memory: 46*mib - 1, Iterations: 1, Parallelism: 1}, 46 * mib},
		"2 passes, under":                   {&crypto.Params{Memory: 19*mib - 1, Iterations: 2, Parallelism: 1}, 19 * mib},
		"3 passes, under":                   {&crypto.Params{Memory: 12*mib - 1, Iterations: 3, Parallelism: 1}, 12 * mib},
		"4 passes, under":                   {&crypto.Params{Memory: 9*mib - 1, Iterations: 4, Parallelism: 1}, 9 * mib},
		"5 passes, under":                   {&crypto.Params{Memory: 7*mib - 1, Iterations: 5, Parallelism: 1}, 7 * mib},
		"many passes over too little":       {&crypto.Params{Memory: 7*mib - 1, Iterations: 20, Parallelism: 1}, 7 * mib},
		"too little for the default passes": {&crypto.Params{Memory: 64}, 12 * mib},
		"a test's fast hashes":              {&crypto.Params{Memory: 8, Iterations: 1, Parallelism: 1}, 46 * mib},
	} {
		t.Run(name, func(t *testing.T) {
			warnings := bootWarnings(t, engine.BootConfig{
				Crypto:    crypto.Config{Password: tc.params},
				RateLimit: core.RateLimitConfig{Timeout: core.DefaultRateLimitTimeout},
			})
			if tc.least == 0 {
				assert.Empty(t, warnings)
				return
			}
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0].Message, "crypto.Config.Password is weaker than the least OWASP recommends")
			set := tc.params.WithDefaults()
			assert.EqualValues(t, set.Memory, warnings[0].Fields["memory_kib"])
			assert.EqualValues(t, set.Iterations, warnings[0].Fields["iterations"])
			assert.EqualValues(t, tc.least, warnings[0].Fields["least_memory_kib"])
		})
	}
}

// A plugin whose AllowInsecureURL is set warns at every start, in a process
// that serves no route too, since a worker can send links. Without the
// setting, a plain-HTTP page stops the start, except on localhost.
func TestPluginsWarnAboutInsecureURLs(t *testing.T) {
	const (
		plain = "http://192.168.1.20:3000/page"
		local = "http://localhost:3000/page"
	)
	sender := core.MailSenderFunc(func(context.Context, core.MailMessage) error { return nil })
	provider := oauth.ProviderConfig{Kind: oauth.KindOIDC, ID: "corp", ClientID: "client", Issuer: "https://login.example.com"}
	for name, tc := range map[string]struct {
		plugin func(page string, allow bool) core.Plugin
		option string // as the plugin's warning and error name it
	}{
		"magiclink": {func(page string, allow bool) core.Plugin {
			return magiclink.New(magiclink.Options{LinkURL: page, AllowInsecureURL: allow})
		}, "Options."},
		"emailverification": {func(page string, allow bool) core.Plugin {
			return emailverification.New(emailverification.Options{LinkURL: page, AllowInsecureURL: allow})
		}, "Options."},
		"emailpassword": {func(page string, allow bool) core.Plugin {
			return emailpassword.New(emailpassword.Options{Reset: emailpassword.ResetOptions{LinkURL: page, AllowInsecureURL: allow}})
		}, "Options.Reset."},
		"oauth": {func(page string, allow bool) core.Plugin {
			return oauth.New(oauth.Options{CallbackURL: page, AllowInsecureURL: allow, Providers: []oauth.ProviderConfig{provider}})
		}, "Options."},
	} {
		t.Run(name, func(t *testing.T) {
			warnings := func(page string, allow bool) ([]string, error) {
				tel, rec := telemetrytest.New()
				_, err := boot(t, t.Context(), engine.BootConfig{Telemetry: tel, Mail: core.MailConfig{Sender: sender}}, tc.plugin(page, allow))
				var messages []string
				for _, e := range rec.Logger.At(slog.LevelWarn) {
					if e.Fields[telemetry.FieldComponent] == name {
						messages = append(messages, e.Message)
					}
				}
				return messages, err
			}

			got, err := warnings(plain, true)
			require.NoError(t, err)
			require.Len(t, got, 1)
			assert.Contains(t, got[0], tc.option+"AllowInsecureURL is set; ")

			got, err = warnings(local, false)
			require.NoError(t, err)
			assert.Empty(t, got)

			_, err = warnings(plain, false)
			assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%v", err)
			assert.ErrorContains(t, err, `"`+plain+`" is plain http`)
		})
	}

	t.Run("password reset off", func(t *testing.T) {
		tel, rec := telemetrytest.New()
		_, err := boot(t, t.Context(), engine.BootConfig{Telemetry: tel},
			emailpassword.New(emailpassword.Options{Reset: emailpassword.ResetOptions{AllowInsecureURL: true}}))
		require.NoError(t, err)
		for _, e := range rec.Logger.At(slog.LevelWarn) {
			assert.NotContains(t, e.Message, "AllowInsecureURL", "no link is sent")
		}
	})
}

// Without a logger, Boot writes its Warn lines to standard error as text,
// and not its Info line. With a logger, it writes nothing there. The test
// boots without a rate-limit timeout, so Boot warns about it.
//
// boot replaces a nil Telemetry with testutils.Quiet(), whose logger drops
// every line, so the test passes a Telemetry that telemetry.New built
// without a logger.
func TestBootWritesItsWarningsToStandardErrorWithoutALogger(t *testing.T) {
	const timeout = `level=WARN msg="RateLimitConfig.Timeout is not set;`

	stderr := stderrOf(t, func() {
		_, err := boot(t, t.Context(), engine.BootConfig{Telemetry: telemetry.New(nil, nil, nil)})
		require.NoError(t, err)
	})
	assert.Contains(t, stderr, timeout)
	assert.Contains(t, stderr, "component=boot")
	assert.NotContains(t, stderr, "behemoth booted")

	tel, rec := telemetrytest.New()
	stderr = stderrOf(t, func() {
		_, err := boot(t, t.Context(), engine.BootConfig{Telemetry: tel})
		require.NoError(t, err)
	})
	assert.Empty(t, stderr)
	assert.NotEmpty(t, rec.Logger.At(slog.LevelWarn), "the logger gets the Warn line")
}

// The database checks warn before the summary, and their lines go to
// standard error too when there is no logger. The database is opened
// without _foreign_keys=on, so its foreign key check fails, and
// AllowUnenforcedForeignKeys lets Boot start anyway. Its index check
// reports one missing index.
func TestBootWritesTheDatabaseChecksWarningsToStandardError(t *testing.T) {
	prepared, err := engine.Prepare(nil, engine.PrepareConfig{})
	require.NoError(t, err)
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "unenforced.db"))
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	testutils.MigrateApp(t, db, prepared)

	stderr := stderrOf(t, func() {
		_, err := testutils.Boot(t, t.Context(), prepared, missingIndex{sqliteAdapter.NewSQLiteAdapter(db, prepared.Resolver)}, engine.BootConfig{
			Crypto:                     crypto.Config{Secrets: crypto.StaticSecretSource{Secrets: map[int]string{1: testSecret}, Current: 1}},
			Telemetry:                  telemetry.New(nil, nil, nil),
			AllowUnenforcedForeignKeys: true,
		})
		require.NoError(t, err)
	})
	assert.Contains(t, stderr, `level=WARN msg="foreign keys are not enforced;`)
	assert.Contains(t, stderr, `level=WARN msg="a declared index is missing;`)
	assert.Contains(t, stderr, "index=users.example_index")
}

// missingIndex is the SQLite adapter with an index check that reports one
// missing index, as the MongoDB adapter does for an index that only speeds
// reads up.
type missingIndex struct{ *sqliteAdapter.SQLiteAdapter }

func (missingIndex) CheckIndexes(context.Context, []schema.Table) ([]string, error) {
	return []string{"users.example_index"}, nil
}

// stderrOf runs f with os.Stderr set to a file, and returns what was
// written there. No test in this package runs in parallel, so nothing else
// writes to the file.
func stderrOf(t *testing.T, f func()) string {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "stderr")
	require.NoError(t, err)
	saved := os.Stderr
	os.Stderr = file
	func() {
		defer func() { os.Stderr = saved }()
		f()
	}()
	require.NoError(t, file.Close())
	out, err := os.ReadFile(file.Name())
	require.NoError(t, err)
	return string(out)
}
