package oauth_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/plugins/oauth"
)

// namedProvider is a custom provider with an id and nothing else. Validate
// only reads its id.
type namedProvider string

func (p namedProvider) ID() string { return string(p) }

func (namedProvider) AuthorizationURL(context.Context, oauth.AuthorizationRequest) (string, error) {
	return "", nil
}

func (namedProvider) Exchange(context.Context, oauth.ExchangeRequest) (*oauth.ExchangeResult, error) {
	return nil, nil
}

// TestOptionsValidate checks the options oauth.Options.Validate accepts and
// the configuration error it returns for each wrong one. Validate reads no
// secret and makes no call, so a secret source that would fail passes here.
func TestOptionsValidate(t *testing.T) {
	const callback = "https://app.example.com/auth/oauth/callback"
	secret := crypto.StaticSecretSource{}
	google := oauth.ProviderConfig{Kind: oauth.KindGoogle, ClientID: "client", ClientSecret: secret}
	github := oauth.ProviderConfig{Kind: oauth.KindGitHub, ClientID: "client", ClientSecret: secret}
	oidc := oauth.ProviderConfig{Kind: oauth.KindOIDC, ID: "corp", ClientID: "client", Issuer: "https://login.example.com"}
	with := func(edit func(*oauth.ProviderConfig), cfg oauth.ProviderConfig) []oauth.ProviderConfig {
		edit(&cfg)
		return []oauth.ProviderConfig{cfg}
	}

	for name, opts := range map[string]oauth.Options{
		"one built-in provider":     {CallbackURL: callback, Providers: []oauth.ProviderConfig{google}},
		"every kind":                {CallbackURL: callback, Providers: []oauth.ProviderConfig{google, github, oidc}},
		"one custom provider":       {CallbackURL: callback, CustomProviders: []oauth.Provider{namedProvider("acme")}},
		"loopback http issuer":      {CallbackURL: callback, Providers: with(func(c *oauth.ProviderConfig) { c.Issuer = "http://127.0.0.1:8080" }, oidc)},
		"loopback http callback":    {CallbackURL: "http://localhost:3000/callback", Providers: []oauth.ProviderConfig{google}},
		"http callback, allowed":    {CallbackURL: "http://192.168.1.20:3000/callback", AllowInsecureURL: true, Providers: []oauth.ProviderConfig{google}},
		"linking and stored tokens": {CallbackURL: callback, Providers: []oauth.ProviderConfig{google, github}, LinkByVerifiedEmail: []string{"google"}, StoreTokens: []string{"github"}},
		"a state TTL is given":      {CallbackURL: callback, Providers: []oauth.ProviderConfig{github}, StateTTL: time.Minute},
		"a second google":           {CallbackURL: callback, Providers: []oauth.ProviderConfig{google, with(func(c *oauth.ProviderConfig) { c.ID = "google-work" }, google)[0]}},
	} {
		assert.NoError(t, opts.Validate(), name)
	}

	cases := map[string]struct {
		opts oauth.Options
		want string
	}{
		"negative state TTL": {oauth.Options{CallbackURL: callback, Providers: []oauth.ProviderConfig{google}, StateTTL: -time.Second},
			"Options.StateTTL is negative: -1s"},
		"no callback": {oauth.Options{Providers: []oauth.ProviderConfig{google}},
			`Options.CallbackURL "" is not an absolute http or https URL`},
		"plain http callback": {oauth.Options{CallbackURL: "http://app.example.com/cb", Providers: []oauth.ProviderConfig{google}},
			`Options.CallbackURL "http://app.example.com/cb" is plain http`},
		"plain http allowed, with a query": {oauth.Options{CallbackURL: "http://app.example.com/cb?a=1", AllowInsecureURL: true, Providers: []oauth.ProviderConfig{google}},
			`Options.CallbackURL "http://app.example.com/cb?a=1" has credentials, a query, or a fragment`},
		"callback with a query": {oauth.Options{CallbackURL: callback + "?a=1", Providers: []oauth.ProviderConfig{google}},
			"has credentials, a query, or a fragment"},
		"callback with an empty query": {oauth.Options{CallbackURL: callback + "?", Providers: []oauth.ProviderConfig{google}},
			"has credentials, a query, or a fragment"},
		"callback with a fragment": {oauth.Options{CallbackURL: callback + "#a", Providers: []oauth.ProviderConfig{google}},
			"has credentials, a query, or a fragment"},
		"callback with a user": {oauth.Options{CallbackURL: "https://user@app.example.com/cb", Providers: []oauth.ProviderConfig{google}},
			"has credentials, a query, or a fragment"},
		"no provider": {oauth.Options{CallbackURL: callback},
			"Options.Providers and Options.CustomProviders are empty"},
		"unknown kind": {oauth.Options{CallbackURL: callback, Providers: with(func(c *oauth.ProviderConfig) { c.Kind = "saml" }, google)},
			`Options.Providers[0].Kind is "saml"`},
		"OIDC without an id": {oauth.Options{CallbackURL: callback, Providers: with(func(c *oauth.ProviderConfig) { c.ID = "" }, oidc)},
			"Options.Providers[0].ID is empty"},
		"no client id": {oauth.Options{CallbackURL: callback, Providers: with(func(c *oauth.ProviderConfig) { c.ClientID = "" }, github)},
			"Options.Providers[0].ClientID is empty"},
		"GitHub without a secret": {oauth.Options{CallbackURL: callback, Providers: with(func(c *oauth.ProviderConfig) { c.ClientSecret = nil }, github)},
			"Options.Providers[0].ClientSecret is nil"},
		"scopes without openid": {oauth.Options{CallbackURL: callback, Providers: with(func(c *oauth.ProviderConfig) { c.Scopes = []string{"email"} }, google)},
			`Options.Providers[0].Scopes has no "openid"`},
		"issuer on GitHub": {oauth.Options{CallbackURL: callback, Providers: with(func(c *oauth.ProviderConfig) { c.Issuer = "https://github.com" }, github)},
			"Options.Providers[0].Issuer is set; GitHub"},
		"issuer on Google": {oauth.Options{CallbackURL: callback, Providers: with(func(c *oauth.ProviderConfig) { c.Issuer = "https://accounts.google.com" }, google)},
			"Options.Providers[0].Issuer is set; Google"},
		"OIDC without an issuer": {oauth.Options{CallbackURL: callback, Providers: with(func(c *oauth.ProviderConfig) { c.Issuer = "" }, oidc)},
			"Options.Providers[0].Issuer"},
		"plain http issuer": {oauth.Options{CallbackURL: callback, Providers: with(func(c *oauth.ProviderConfig) { c.Issuer = "http://login.example.com" }, oidc)},
			"Options.Providers[0].Issuer"},
		"issuer with a query": {oauth.Options{CallbackURL: callback, Providers: with(func(c *oauth.ProviderConfig) { c.Issuer = "https://login.example.com?tenant=a" }, oidc)},
			`Options.Providers[0].Issuer "https://login.example.com?tenant=a" has a query`},
		"issuer with an empty query": {oauth.Options{CallbackURL: callback, Providers: with(func(c *oauth.ProviderConfig) { c.Issuer = "https://login.example.com?" }, oidc)},
			`Options.Providers[0].Issuer "https://login.example.com?" has a query`},
		"nil custom provider": {oauth.Options{CallbackURL: callback, CustomProviders: []oauth.Provider{nil}},
			"Options.CustomProviders[0] is nil"},
		"bad custom id": {oauth.Options{CallbackURL: callback, CustomProviders: []oauth.Provider{namedProvider("Acme")}},
			`Options.CustomProviders[0] has the id "Acme"`},
		"reserved id": {oauth.Options{CallbackURL: callback, Providers: with(func(c *oauth.ProviderConfig) { c.ID = "credential" }, oidc)},
			`Options.Providers[0] has the reserved id "credential"`},
		"two ids alike": {oauth.Options{CallbackURL: callback, Providers: []oauth.ProviderConfig{google}, CustomProviders: []oauth.Provider{namedProvider("google")}},
			`two providers have the id "google"`},
		"linking an unknown id": {oauth.Options{CallbackURL: callback, Providers: []oauth.ProviderConfig{google}, LinkByVerifiedEmail: []string{"github"}},
			`Options.LinkByVerifiedEmail[0] is "github", which is the id of no provider`},
		"storing tokens of an unknown id": {oauth.Options{CallbackURL: callback, Providers: []oauth.ProviderConfig{google}, StoreTokens: []string{"google", "corp"}},
			`Options.StoreTokens[1] is "corp", which is the id of no provider`},
	}
	for name, tc := range cases {
		err := tc.opts.Validate()
		assert.True(t, errs.IsCategory(err, errs.CategoryConfiguration), "%s: %v", name, err)
		assert.ErrorContains(t, err, tc.want, name)
	}
}
