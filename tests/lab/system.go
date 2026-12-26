package lab

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/engine"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/identity"
	"github.com/go-behemoth/behemoth/messaging"
	"github.com/go-behemoth/behemoth/outbound"
	"github.com/go-behemoth/behemoth/plugins/emailpassword"
	"github.com/go-behemoth/behemoth/plugins/emailverification"
	"github.com/go-behemoth/behemoth/plugins/magiclink"
	"github.com/go-behemoth/behemoth/plugins/oauth"
	"github.com/go-behemoth/behemoth/plugins/phonenumber"
	"github.com/go-behemoth/behemoth/plugins/twofactor"
	"github.com/go-behemoth/behemoth/plugins/username"
	"github.com/go-behemoth/behemoth/plugins/webhooks"
	"github.com/go-behemoth/behemoth/schema"
	redisadapter "github.com/go-behemoth/behemoth/storage/adapters/redis"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/tests/testutils"
)

// The addresses that Behemoth is configured with. None of them exists: the
// lab's clients and the replicas have a transport that sends each request to
// where the lab runs its receiver. They are https, as in a deployment whose
// gateway ends TLS, so the cookies are Secure and the checks of URLs apply.
const (
	authURL     = "https://auth.lab.test"
	appURL      = "https://app.lab.test"
	messagesURL = "https://messages.lab.test"
	hooksURL    = "https://hooks.lab.test"
	basePath    = "/api/auth"
)

// The pages of the application that the links lead to.
const (
	pageReset    = appURL + "/reset-password"
	pageMagic    = appURL + "/magic-link"
	pageVerify   = appURL + "/verify-email"
	pageChange   = appURL + "/confirm-email"
	pageRevert   = appURL + "/revert-email"
	pageCallback = appURL + "/callback"
)

// The OAuth providers. Both store their tokens, and Globex may link its
// account to a user with the same verified address.
const (
	Acme   = "acme"
	Globex = "globex"
)

// The secrets that Behemoth shares with the services around it.
const (
	messageSecret = "whsec_MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="
	hookSecret    = "whsec_ZmVkY2JhOTg3NjU0MzIxMGZlZGNiYTk4NzY1NDMyMTA="
	oauthClientID = "lab-client"
	oauthSecret   = "lab-client-secret-5f0c6d1e"
	serviceKey    = "bhsvc_" + "5e4d3c2b1a0f9e8d7c6b5a4f3e2d1c0b5e4d3c2b1a0f9e8d7c6b5a4f3e2d1c0b"
	jwtAudience   = "https://api.lab.test"
)

func issuerOf(provider string) string { return "https://" + provider + ".lab.test" }

// secret returns a source of the one secret value.
func secret(value string) crypto.SecretSource {
	return crypto.StaticSecretSource{Secrets: map[int]string{1: value}, Current: 1}
}

// plugins are the plugins of a replica: all of them, with every route on.
type plugins struct {
	oauth     *oauth.Plugin
	twoFactor *twofactor.Plugin
	list      []core.Plugin
}

// newPlugins returns new plugins. With noEvents, the webhooks plugin has no
// target for events.
func newPlugins(noEvents bool) plugins {
	events := map[string]webhooks.EventTarget{"app": {
		URL: hooksURL + pathEvents, Secret: secret(hookSecret),
		Points: []core.HookPoint{hooks.HookUserCreated, hooks.HookUserDeleted, hooks.HookSignInFailed},
	}}
	if noEvents {
		events = nil
	}
	passwords := emailpassword.New(emailpassword.Options{Reset: emailpassword.ResetOptions{LinkURL: pageReset}})
	p := plugins{
		oauth: oauth.New(oauth.Options{
			Providers: []oauth.ProviderConfig{
				{Kind: oauth.KindOIDC, ID: Acme, Issuer: issuerOf(Acme), ClientID: oauthClientID, ClientSecret: secret(oauthSecret)},
				{Kind: oauth.KindOIDC, ID: Globex, Issuer: issuerOf(Globex), ClientID: oauthClientID, ClientSecret: secret(oauthSecret)},
			},
			CallbackURL:         pageCallback,
			LinkByVerifiedEmail: []string{Globex},
			StoreTokens:         []string{Acme, Globex},
		}),
		twoFactor: twofactor.New(twofactor.Options{
			Issuer:  "Lab",
			Methods: []twofactor.Method{twofactor.MethodTOTP, twofactor.MethodEmail, twofactor.MethodSMS},
		}),
	}
	p.list = []core.Plugin{
		passwords,
		username.New(passwords, username.Options{AvailabilityRoute: true}),
		phonenumber.New(passwords, phonenumber.Options{PasswordReset: true}),
		magiclink.New(magiclink.Options{LinkURL: pageMagic}),
		emailverification.New(emailverification.Options{LinkURL: pageVerify, ChangeLinkURL: pageChange, RevertLinkURL: pageRevert}),
		p.twoFactor,
		p.oauth,
		webhooks.New(webhooks.Options{
			Callouts: []webhooks.Callout{{Point: hooks.HookSignUpBefore, URL: hooksURL + pathSignUp, Secret: secret(hookSecret)}},
			Events:   events,
		}),
	}
	return p
}

// systemConfig is what one replica needs to know. It travels to the replica's
// process as JSON.
type systemConfig struct {
	Database string // the name of a testutils.Database
	DSN      string
	Router   string
	Redis    string         // the URL of a Redis, or empty for none
	Secrets  map[int]string // the master secrets, by version
	Current  int            // the version in use
	Source   string         // where the replica reads the master secrets instead, or empty; see secretSource
	Outside  string         // the address of the fake outside services
	Proxies  string         // the addresses whose X-Forwarded-For Behemoth believes, in CIDR form: the gateway's, or the lab's
	NoEvents bool           // whether the webhooks plugin sends no events
	Older    bool           // whether this is the older release; see StartsEmpty
	Migrate  bool           // whether the program migrates the database, and serves nothing
	HangAt   int            // the statement of the migration that waits, or 0; see KillMigration
	HangFor  time.Duration  // how long it waits, or 0 for ever; see PauseMigration
	Listen   string         // the address for Behemoth's routes, or empty for any free port

	SessionLife time.Duration // see SessionsLast, or 0 for the default
	Connections int           // see MaxConnections, or 0 for the default
	CallLimit   time.Duration // see CallsLast, or 0 for the default
	HashCost    bool          // see DefaultHashCost
}

// system is one Behemoth with every plugin, as a replica runs it.
type system struct {
	instance *engine.Instance
	plugins  plugins
	faults   *testutils.SQLFaults // under the storage adapter, or nil for MongoDB
	server   server               // serves Behemoth's routes
	closers  []func() error
}

// newSystem boots Behemoth on the components of cfg. The tables are there
// already. outside carries the calls to other services.
//
// It keeps Behemoth's defaults, with these exceptions:
//
//   - Password hashing runs at its lowest cost, so that a scenario doesn't
//     spend its time there. DefaultHashCost keeps the default.
//   - A session that is used in its last day is extended, and old rows are
//     purged every hour. Both are off by default.
//   - A SQL database gets at most 20 connections from each replica, unless
//     MaxConnections says otherwise. Without a limit, a burst of requests can
//     need more than the server allows.
func newSystem(ctx context.Context, cfg systemConfig, outside http.RoundTripper, logger telemetry.Logger) (_ *system, err error) {
	s := &system{plugins: newPlugins(cfg.NoEvents)}
	if cfg.Older {
		s.plugins = s.plugins.older()
	}
	defer func() {
		if err != nil {
			_ = s.closeStorages()
		}
	}()
	database, ok := databaseNamed(cfg.Database)
	if !ok {
		return nil, fmt.Errorf("no database %q", cfg.Database)
	}
	router, ok := routerNamed(cfg.Router)
	if !ok {
		return nil, fmt.Errorf("no router %q", cfg.Router)
	}
	app, err := engine.Prepare(s.plugins.list, engine.PrepareConfig{})
	if err != nil {
		return nil, err
	}
	open := database.Open
	if database.IsSQL() {
		s.faults = &testutils.SQLFaults{}
		open = func(dsn string, resolver behemoth.SchemaResolver) (*testutils.OpenedDatabase, error) {
			return database.OpenWithFaults(dsn, resolver, s.faults)
		}
	}
	opened, err := open(cfg.DSN, app.Resolver)
	if err != nil {
		return nil, err
	}
	s.closers = append(s.closers, opened.Close)
	opened.LimitConnections(cmp.Or(cfg.Connections, 20))

	tel := telemetry.New(logger, nil, nil)
	send := outbound.Options{Transport: outside, Timeout: cfg.CallLimit}
	post := func(path string) messaging.PostOptions {
		return messaging.PostOptions{URL: messagesURL + path, Secret: secret(messageSecret), HTTPClient: outbound.NewClient(send, tel)}
	}
	public := schema.NewPublicView(app.Schemas.All())
	mail, err := messaging.NewMailPoster(post(pathMail), public, tel)
	if err != nil {
		return nil, err
	}
	sms, err := messaging.NewSMSPoster(post(pathSMS), public, tel)
	if err != nil {
		return nil, err
	}
	session := core.SessionConfig{UpdateAge: 24 * time.Hour}
	if cfg.SessionLife > 0 {
		session = core.SessionConfig{ExpiresIn: cfg.SessionLife}
	}
	password := &crypto.Params{Memory: 8, Iterations: 1, Parallelism: 1}
	if cfg.HashCost {
		password = nil
	}
	var secrets crypto.SecretSource = crypto.StaticSecretSource{Secrets: cfg.Secrets, Current: cfg.Current}
	if cfg.Source != "" {
		secrets = secretSource(cfg.Source, outside)
	}
	boot := engine.BootConfig{
		Crypto:    crypto.Config{Secrets: secrets, Password: password},
		Session:   session,
		Purge:     engine.PurgeConfig{Interval: time.Hour},
		Telemetry: tel,
		Mail:      core.MailConfig{Sender: mail},
		SMS:       core.SMSConfig{Sender: sms},
		Outbound:  send,
		Router: httpapi.RouterConfig{
			BasePath:       basePath,
			BaseURL:        authURL,
			TrustedOrigins: []string{appURL},
			TrustedProxies: []string{cfg.Proxies},
		},
		JWT: crypto.JWTConfig{Audiences: map[crypto.JWTKind][]string{crypto.JWTExternal: {jwtAudience}}},
		Services: map[string]core.ServiceConfig{
			"support": {Key: secret(serviceKey), Permissions: []core.Permission{core.PermissionSessionIntrospect}},
		},
	}
	if cfg.Redis != "" {
		parsed, err := goredis.ParseURL(cfg.Redis)
		if err != nil {
			return nil, err
		}
		client := goredis.NewClient(parsed)
		s.closers = append(s.closers, client.Close)
		boot.KV = redisadapter.NewRedisAdapter(client)
	}
	boot.HTTP, s.server = router.build()
	if s.instance, err = engine.Boot(ctx, app, opened.Adapter, boot); err != nil {
		return nil, err
	}
	return s, nil
}

// close stops Behemoth, and then closes its storages.
func (s *system) close(ctx context.Context) error {
	return errors.Join(s.instance.Close(ctx), s.closeStorages())
}

func (s *system) closeStorages() error {
	var found []error
	for _, closeOne := range s.closers {
		found = append(found, closeOne())
	}
	return errors.Join(found...)
}

// The operations of the control listener. They have no route in Behemoth,
// because an application calls them from its own code. The first four belong to
// the lab, and an application has nothing like them.
const (
	controlFault          = "/fault"            // sets a fault in the database's driver
	controlWithhold       = "/withhold"         // keeps the answers to clients from now on, and counts them
	controlLeave          = "/leave"            // fails the health checks of a gateway from now on
	controlSecrets        = "/secrets"          // the versions of the master secret that the replica holds
	controlReady          = "/ready"            // Instance.Ready
	controlDeleteUser     = "/delete-user"      // Store.DeleteUser
	controlAccessToken    = "/access-token"     // oauth.Plugin.AccessToken
	controlResetTwoFactor = "/reset-two-factor" // twofactor.Plugin.Reset
	controlRevokeSessions = "/revoke-sessions"  // SessionManager.RevokeAllForUser
	controlRetireVersion  = "/retire-version"   // Instance.Reseal and Instance.RetireVersion
)

// controlRequest is the body of a request to the control listener.
type controlRequest struct {
	UserID   string `json:"user_id,omitempty"`
	Provider string `json:"provider,omitempty"`
	Fault    *fault `json:"fault,omitempty"`
	Version  int    `json:"version,omitempty"`
}

// controlAnswer is the body of its answer. Error is empty when the operation
// succeeded.
type controlAnswer struct {
	Error       string `json:"error,omitempty"`
	Withheld    int    `json:"withheld,omitempty"`
	AccessToken string `json:"access_token,omitempty"`
	Versions    []int  `json:"versions,omitempty"`
	Current     int    `json:"current,omitempty"`
}

// control returns the handler of the listener that only the lab's program
// has. It calls the system's Go API, for a test in another process. public is the
// listener of Behemoth's routes, or nil without one.
func (s *system) control(public *withholding) http.Handler {
	mux := http.NewServeMux()
	handle := func(path string, do func(ctx context.Context, in controlRequest) (controlAnswer, error)) {
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			var in controlRequest
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
			defer cancel()
			out, err := do(ctx, in)
			if err != nil {
				out.Error = err.Error()
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
		})
	}
	// The application's own code is a system caller. It names a user when it
	// does what the user could do themselves.
	system := identity.System("lab")

	handle(controlFault, func(_ context.Context, in controlRequest) (controlAnswer, error) {
		in.Fault.set(s.faults)
		return controlAnswer{}, nil
	})
	handle(controlWithhold, func(context.Context, controlRequest) (controlAnswer, error) {
		if public == nil {
			return controlAnswer{}, errors.New("lab: the replica has no listener")
		}
		public.on.Store(true)
		return controlAnswer{Withheld: int(public.withheld.Load())}, nil
	})
	handle(controlLeave, func(context.Context, controlRequest) (controlAnswer, error) {
		if public == nil {
			return controlAnswer{}, errors.New("lab: the replica has no listener")
		}
		public.leaving.Store(true)
		return controlAnswer{}, nil
	})
	handle(controlSecrets, func(context.Context, controlRequest) (controlAnswer, error) {
		keys := s.instance.Auth.Crypto.Keys
		return controlAnswer{Versions: keys.Versions(), Current: keys.CurrentVersion()}, nil
	})
	handle(controlReady, func(ctx context.Context, _ controlRequest) (controlAnswer, error) {
		return controlAnswer{}, s.instance.Ready(ctx)
	})
	handle(controlDeleteUser, func(ctx context.Context, in controlRequest) (controlAnswer, error) {
		return controlAnswer{}, s.instance.Auth.Store.DeleteUser(identity.WithCaller(ctx, system), in.UserID)
	})
	handle(controlAccessToken, func(ctx context.Context, in controlRequest) (controlAnswer, error) {
		token, err := s.plugins.oauth.AccessToken(identity.WithCaller(ctx, system.For(in.UserID)), oauth.AccessTokenRequest{Provider: in.Provider})
		if err != nil {
			return controlAnswer{}, err
		}
		return controlAnswer{AccessToken: token.AccessToken}, nil
	})
	handle(controlResetTwoFactor, func(ctx context.Context, in controlRequest) (controlAnswer, error) {
		_, err := s.plugins.twoFactor.Reset(identity.WithCaller(ctx, system), twofactor.ResetRequest{UserID: in.UserID})
		return controlAnswer{}, err
	})
	handle(controlRevokeSessions, func(ctx context.Context, in controlRequest) (controlAnswer, error) {
		return controlAnswer{}, s.instance.Auth.SessionManager.RevokeAllForUser(identity.WithCaller(ctx, system), in.UserID, "signed out by an admin", "")
	})
	handle(controlRetireVersion, func(ctx context.Context, in controlRequest) (controlAnswer, error) {
		ctx = identity.WithCaller(ctx, system)
		if _, err := s.instance.Reseal(ctx, in.Version, store.ResealOptions{}); err != nil {
			return controlAnswer{}, err
		}
		_, err := s.instance.RetireVersion(ctx, in.Version, engine.RetireOptions{})
		return controlAnswer{}, err
	})
	return mux
}
