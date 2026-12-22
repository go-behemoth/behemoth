package engine_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/config"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/plugins/emailverification"
	"github.com/go-behemoth/behemoth/plugins/magiclink"
	"github.com/go-behemoth/behemoth/plugins/oauth"
	"github.com/go-behemoth/behemoth/plugins/phonenumber"
	"github.com/go-behemoth/behemoth/plugins/twofactor"
	"github.com/go-behemoth/behemoth/plugins/username"
	"github.com/go-behemoth/behemoth/secretsource"
	sqliteAdapter "github.com/go-behemoth/behemoth/storage/adapters/sqlite"
	"github.com/go-behemoth/behemoth/tests/testutils"
)

// Tests of engine.BuildPlugins with the first-party plugins: a file that
// builds all of them and boots, and each mistake, in the file or in the
// list of factories, that stops the build before Boot.

// factories returns the factory of each first-party plugin, the list that
// a service's main builds.
func factories() []core.PluginFactory {
	return []core.PluginFactory{
		emailpassword.Factory(), username.Factory(), phonenumber.Factory(), magiclink.Factory(),
		emailverification.Factory(), oauth.Factory(), twofactor.Factory(),
	}
}

// sections reads a YAML document as a service reads its file, and returns
// the sections under its plugins key.
func sections(t *testing.T, doc string) map[string]any {
	t.Helper()
	var file struct {
		Plugins map[string]any `yaml:"plugins"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(doc), &file))
	return file.Plugins
}

// built returns the plugin of type P among plugins.
func built[P core.Plugin](t *testing.T, plugins []core.Plugin) P {
	t.Helper()
	for _, p := range plugins {
		if p, ok := p.(P); ok {
			return p
		}
	}
	var none P
	t.Fatalf("no %T among the plugins", none)
	return none
}

// bootBuilt prepares plugins and boots them over a new SQLite database,
// with senders that drop every message, and returns the prepared app. The
// instance closes when the test ends.
func bootBuilt(t *testing.T, plugins []core.Plugin) *engine.PreparedApp {
	t.Helper()
	app, err := tryBootBuilt(t, plugins)
	require.NoError(t, err)
	return app
}

// tryBootBuilt is bootBuilt for a test of Boot's error, which it returns.
func tryBootBuilt(t *testing.T, plugins []core.Plugin) (*engine.PreparedApp, error) {
	t.Helper()
	app, err := engine.Prepare(plugins, engine.PrepareConfig{})
	require.NoError(t, err)
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "plugins.db")+"?_foreign_keys=on")
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	testutils.MigrateApp(t, db, app)

	_, err = testutils.Boot(t, context.Background(), app, sqliteAdapter.NewSQLiteAdapter(db, app.Resolver), engine.BootConfig{
		Crypto: crypto.Config{
			Secrets: crypto.StaticSecretSource{Secrets: map[int]string{1: testSecret}, Current: 1},
			// The lowest cost Argon2id takes, since the cost isn't under test.
			Password: &crypto.Params{Memory: 8, Iterations: 1, Parallelism: 1},
		},
		Mail: core.MailConfig{Sender: core.MailSenderFunc(func(context.Context, core.MailMessage) error { return nil })},
		SMS:  core.SMSConfig{Sender: core.SMSSenderFunc(func(context.Context, core.SMSMessage) error { return nil })},
	})
	return app, err
}

// ruleLimit returns the limit of the rule named name on the hook point
// point, as the plugins declared it to app.
func ruleLimit(t *testing.T, app *engine.PreparedApp, point core.HookPoint, name string) core.Limit {
	t.Helper()
	for _, rule := range app.RateLimits.RulesForHook(point) {
		if rule.Name == name {
			return rule.Limit
		}
	}
	t.Fatalf("no rule %q on %s", name, point)
	return core.Limit{}
}

// discoveryServer serves the discovery document of an OpenID Connect
// issuer, and returns the issuer: the server's URL, plain http on a
// loopback address, which the oauth plugin accepts. Begin reads nothing
// else from the issuer.
func discoveryServer(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		issuer := "http://" + r.Host
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer": issuer, "authorization_endpoint": issuer + "/authorize",
			"token_endpoint": issuer + "/token", "jwks_uri": issuer + "/jwks",
		})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestBuildPluginsFromAFile builds every first-party plugin from one
// document, and boots with them. A value from each section shows in what
// its plugin does or declares, so a factory that loses part of its section
// fails here.
func TestBuildPluginsFromAFile(t *testing.T) {
	issuer := discoveryServer(t)
	plugins, err := engine.BuildPlugins(factories(), sections(t, fmt.Sprintf(`
plugins:
  emailpassword:
    min_password_length: 12
  username:
    reserved: [behemoth]
  phonenumber:
    send_limit: {max: 2, window: 1h}
  magiclink:
    link_url: https://app.example.com/auth/magic
    request_limit: {max: 3, window: 1h}
  emailverification:
    link_url: https://app.example.com/auth/verify-email
    change_link_url: https://app.example.com/auth/change-email
    revert_link_url: https://app.example.com/auth/undo-email-change
    send_limit: {max: 4, window: 1h}
  oauth:
    callback_url: https://app.example.com/auth/oauth/callback
    providers:
      - kind: oidc
        id: corp
        client_id: behemoth
        issuer: %q
  twofactor:
    issuer: Example
    methods: [totp, email, sms]
    verify_limit: {max: 5, window: 1h}
`, issuer)))
	require.NoError(t, err)
	names := make([]string, len(plugins))
	for i, p := range plugins {
		names[i] = p.Meta().Name
	}
	assert.Equal(t, []string{"emailpassword", "emailverification", "magiclink", "oauth", "phonenumber", "twofactor", "username"}, names)

	app := bootBuilt(t, plugins)
	ctx := context.Background()

	for _, rule := range []struct {
		point core.HookPoint
		name  string
		want  core.Limit
	}{
		{phonenumber.HookSendBefore, phonenumber.RuleSendNumber, core.Limit{Max: 2, Window: time.Hour}},
		{magiclink.HookRequestBefore, magiclink.RuleRequestEmail, core.Limit{Max: 3, Window: time.Hour}},
		{emailverification.HookSendBefore, emailverification.RuleSendEmail, core.Limit{Max: 4, Window: time.Hour}},
		{twofactor.HookVerifyBefore, twofactor.RuleVerifyUser, core.Limit{Max: 5, Window: time.Hour}},
	} {
		assert.Equal(t, rule.want, ruleLimit(t, app, rule.point, rule.name), rule.name)
	}

	passwords := built[*emailpassword.Plugin](t, plugins)
	_, err = passwords.SignUp(ctx, emailpassword.SignUpRequest{Email: "ada@example.com", Password: "eleven-char", Extra: behemoth.M{"username": "ada"}})
	var invalid *errs.DomainError
	require.ErrorAs(t, err, &invalid)
	assert.EqualError(t, invalid.Original, "password must be 12 to 128 characters long")

	// The username plugin signs in through the email/password plugin that
	// BuildPlugins gave it, which has to be the one Boot initialized.
	const password = "correct horse battery"
	_, err = passwords.SignUp(ctx, emailpassword.SignUpRequest{Email: "ada@example.com", Password: password, Extra: behemoth.M{"username": "ada"}})
	require.NoError(t, err)
	usernames := built[*username.Plugin](t, plugins)
	_, err = usernames.SignIn(ctx, username.Credentials{Username: "ada", Password: password})
	assert.NoError(t, err)
	available, err := usernames.Available(ctx, "behemoth")
	require.NoError(t, err)
	assert.False(t, available, "the file reserves the name")

	begun, err := built[*oauth.Plugin](t, plugins).Begin(ctx, oauth.BeginRequest{Provider: "corp"})
	require.NoError(t, err)
	at, err := url.Parse(begun.AuthorizationURL)
	require.NoError(t, err)
	assert.Equal(t, issuer+"/authorize", at.Scheme+"://"+at.Host+at.Path)
	assert.Equal(t, "behemoth", at.Query().Get("client_id"))
	assert.Equal(t, "https://app.example.com/auth/oauth/callback/corp", at.Query().Get("redirect_uri"))
}

// TestBuildPluginsRefuses checks each mistake that stops BuildPlugins: a
// configuration error, one line long, that says what to fix, and no
// plugins.
func TestBuildPluginsRefuses(t *testing.T) {
	const magicLink = `
plugins:
  magiclink:
    link_url: https://app.example.com/auth/magic
`
	for name, tc := range map[string]struct {
		factories []core.PluginFactory // factories() when nil
		file      string
		opts      []config.Option // for BuildPlugins
		want      string          // the error's message
		prefix    bool            // want is only the start of the message
		path      string          // the path of the *config.Error the error holds, if any
	}{
		"an unknown key": {
			file: magicLink + "    colour: blue\n",
			// The list of keys grows with the plugin's options.
			want: "BuildPlugins: magiclink.colour: unknown key (known keys: ", prefix: true,
			path: "magiclink.colour",
		},
		"a duration without a unit": {
			file: magicLink + "    ttl: 15\n",
			want: `BuildPlugins: magiclink.ttl: want a duration such as "15m" or "72h", got 15`,
			path: "magiclink.ttl",
		},
		"a missing link_url, which Validate finds": {
			file: "plugins:\n  magiclink:\n    ttl: 15m\n",
			want: `BuildPlugins: magiclink.Options.Validate: Options.LinkURL "" is not an absolute http or https URL`,
		},
		"a limit without a window, which Validate finds": {
			// Prepare refuses it too, but its error names the rule,
			// magiclink.request.email, and leaves the reader to find the key.
			file: magicLink + "    request_limit: {max: 3}\n",
			want: "BuildPlugins: magiclink.Options.Validate: Options.RequestLimit has Max 3 and Window 0s: set both above zero, or neither for the default",
		},
		"a section that no factory builds": {
			file: strings.Replace(magicLink, "magiclink:", "magiclinks:", 1),
			want: `BuildPlugins: no plugin is named "magiclinks"; the plugins are: emailpassword, emailverification, magiclink, oauth, phonenumber, twofactor, username`,
		},
		"two factories with one name": {
			// A custom build that adds a factory with an adjust function,
			// and keeps the plain one.
			factories: append(factories(), magiclink.Factory(func(o *magiclink.Options) { o.WaitForSend = true })),
			file:      magicLink,
			want:      `BuildPlugins: two factories have the name "magiclink"`,
		},
		"username without emailpassword": {
			file: "plugins:\n  username:\n    reserved: [admin]\n",
			want: `BuildPlugins: username needs the plugin "emailpassword", and the file has no section for it`,
		},
		"a client secret written into the file": {
			// The message is exact, so it holds no part of the secret.
			file: `
plugins:
  oauth:
    callback_url: https://app.example.com/auth/oauth/callback
    providers:
      - kind: google
        client_id: google-client
        client_secret: GOCSPX-written-into-the-file
`,
			opts: []config.Option{config.With(secretsource.Decode)},
			want: "BuildPlugins: oauth.providers[0].client_secret: want {file: <path>}, {dir: <path>} or {env: <variable>}, got a string",
			path: "oauth.providers[0].client_secret",
		},
		"a client secret written under env": {
			file: `
plugins:
  oauth:
    callback_url: https://app.example.com/auth/oauth/callback
    providers:
      - kind: google
        client_id: google-client
        client_secret:
          env: GOCSPX-written-into-the-file
`,
			opts: []config.Option{config.With(secretsource.Decode)},
			want: "BuildPlugins: oauth.providers[0].client_secret: want a variable's name under env, got a string that has a character other than an ASCII letter, a digit or an underscore",
			path: "oauth.providers[0].client_secret",
		},
	} {
		t.Run(name, func(t *testing.T) {
			list := tc.factories
			if list == nil {
				list = factories()
			}
			plugins, err := engine.BuildPlugins(list, sections(t, tc.file), tc.opts...)
			assert.Nil(t, plugins)
			require.Error(t, err)
			assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "a configuration error: %v", err)
			if tc.prefix {
				assert.True(t, strings.HasPrefix(err.Error(), tc.want), "the message: %v", err)
				assert.NotContains(t, err.Error(), "\n", "one problem")
			} else {
				assert.EqualError(t, err, tc.want)
			}

			var problem *config.Error
			if tc.path == "" {
				assert.False(t, errors.As(err, &problem), "no value of the file is wrong: %v", problem)
				return
			}
			require.True(t, errors.As(err, &problem))
			assert.Equal(t, tc.path, problem.Path)
		})
	}
}
