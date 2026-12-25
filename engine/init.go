// Package engine assembles Behemoth. Prepare collects what the plugins declare:
// hook points, token kinds, rate-limit rules, and tables. Boot builds the
// services over a database and returns an Instance. Its Auth field is the
// AuthContext the application and the plugins use, and its Close method
// stops the background work Boot started.
package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/go-behemoth/behemoth/dispatch"
	"github.com/go-behemoth/behemoth/messaging"

	"github.com/go-behemoth/behemoth"
	"github.com/go-behemoth/behemoth/auth"
	"github.com/go-behemoth/behemoth/core"
	"github.com/go-behemoth/behemoth/core/hooks"
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/errs"
	"github.com/go-behemoth/behemoth/httpapi"
	"github.com/go-behemoth/behemoth/internal/weburl"
	"github.com/go-behemoth/behemoth/migration"
	"github.com/go-behemoth/behemoth/models"
	"github.com/go-behemoth/behemoth/outbound"
	"github.com/go-behemoth/behemoth/ratelimit"
	"github.com/go-behemoth/behemoth/schema"
	"github.com/go-behemoth/behemoth/store"
	"github.com/go-behemoth/behemoth/telemetry"
	"github.com/go-behemoth/behemoth/utils"
)

// PrepareConfig is everything Prepare needs beyond the plugin list. None of
// it touches a live connection: Prepare must stay runnable from a migration
// CLI that never boots the application.
type PrepareConfig struct {
	Migration migration.MigrationConfig

	// AppName is the owner name of everything the application itself
	// declares or registers: its tables (Schema) and its hook handlers
	// (BootConfig.Hooks). It is what HookOptions.Before/After and error
	// messages call the application. Empty = "app". It can't be "core" or a
	// plugin's name.
	AppName string

	// Schema declares the application's own tables under owner AppName. It
	// runs after every plugin has declared, so it can also extend plugin
	// tables (e.g. a column on "users"). nil = no application tables.
	Schema func(reg schema.Registry) error

	// Migrations are hand-authored migrations, ordered among generated
	// operations by their DependsOn. Each is emitted into exactly one
	// generated migration, recorded there by Name; names are therefore
	// permanent and must never be reused.
	Migrations []migration.CustomMigration

	// SkipSecretVersions turns off the secret_versions table, which records
	// each version of the master secret the application held, and whether
	// it retired (ADR-0016). With it set, Prepare declares no such table, so
	// migrations create none, and Boot can't tell when a version is missing
	// or has a different secret than before. Leave it false unless the
	// application never retires a version.
	SkipSecretVersions bool
}

// Owner names that are not plugins. coreOwner owns what behemoth itself
// declares. defaultAppOwner owns what the application declares or registers
// when PrepareConfig.AppName is empty.
const (
	coreOwner       = "core"
	defaultAppOwner = "app"
)

// PreparedApp is the connection-free result of Prepare: every catalog and
// the schema registry, frozen, plus the SchemaResolver derived from them.
// Build storage adapters and migration drivers with Resolver, then hand the
// adapter to Boot.
type PreparedApp struct {
	Order []string
	// AppName is the application's owner name: PrepareConfig.AppName, or
	// "app" when that was empty.
	AppName    string
	Hooks      core.HookCatalog
	Tokens     core.TokenCatalog
	RateLimits core.RateLimitCatalog
	// RouteRules are the route rate-limit rules the plugins returned
	// (httpapi.RouteRulesPlugin), whose counting part RateLimits holds.
	// Boot applies them to the mounted routes.
	RouteRules []httpapi.RouteRateLimitRule
	// Permissions holds the permissions core and the plugins declared, which
	// Boot gives to AuthContext.Access.
	Permissions core.PermissionCatalog
	Schemas     schema.Registry
	Resolver    behemoth.SchemaResolver
	Migration   migration.MigrationConfig
	Custom      []migration.CustomMigration
	// SkipSecretVersions is PrepareConfig.SkipSecretVersions: when it is
	// true, the schema has no secret_versions table.
	SkipSecretVersions bool

	plugins []core.Plugin // kept so Boot runs exactly the set that was prepared
}

// Prepare runs every declaration step of initialization — plugin ordering,
// hook/token/rate-limit catalogs and the schema registry — and freezes them.
// It is the whole of Boot that needs no database, so migration tooling calls
// it alone, and Boot calls nothing else to get there.
func Prepare(plugins []core.Plugin, cfg PrepareConfig) (*PreparedApp, error) {
	if err := DetectPluginNameConflicts(plugins); err != nil {
		return nil, err
	}
	appName := cfg.AppName
	if appName == "" {
		appName = defaultAppOwner
	}
	if err := checkOwnerNames(plugins, appName); err != nil {
		return nil, err
	}
	if err := migration.ValidateCustomMigrations(cfg.Migrations); err != nil {
		return nil, err
	}
	migrationCfg := migration.NewMigrationConfig(cfg.Migration)
	if err := migration.ValidateMigrationConfig(migrationCfg, cfg.Migrations); err != nil {
		return nil, err
	}

	order, err := ResolvePluginOrder(plugins)
	if err != nil {
		return nil, err
	}

	// Initialize Catalogs
	hookCatalog := dispatch.NewDefaultHookCatalog()
	tokenCatalog := auth.NewDefaultTokenCatalog()
	rateLimitCatalog := ratelimit.NewRateLimitCatalog(hookCatalog)
	permissionCatalog := auth.NewDefaultPermissionCatalog()
	schemaRegistry := schema.NewRegistry()

	// Core declares first, under owner "core" via the scoped
	// wrappers all plugins get, to enforce uniform validation process
	coreIC := newScopedInitContext(hookCatalog, tokenCatalog, rateLimitCatalog, permissionCatalog, schemaRegistry, coreOwner)
	if err := CoreDeclareHookPoints(coreIC); err != nil {
		return nil, err
	}
	if err := CoreDeclareRateLimitRules(coreIC); err != nil {
		return nil, err
	}
	if err := CoreDeclarePermissions(coreIC); err != nil {
		return nil, err
	}
	if err := CoreDeclareSchema(coreIC); err != nil {
		return nil, err
	}
	if !cfg.SkipSecretVersions {
		if err := CoreDeclareSecretVersions(coreIC); err != nil {
			return nil, err
		}
	}

	// Declare phase: every plugin, in dependency order
	var routeRules []httpapi.RouteRateLimitRule
	for _, name := range order {
		p := lookup(plugins, name)
		if p == nil {
			return nil, errs.NewConfigurationError("Prepare", fmt.Sprintf("internal error: resolved plugin name %q not found", name), nil)
		}
		ic := newScopedInitContext(hookCatalog, tokenCatalog, rateLimitCatalog, permissionCatalog, schemaRegistry, name)
		if err := p.Declare(ic); err != nil {
			return nil, fmt.Errorf("plugin %q Declare failed: %w", name, err)
		}
		if rp, ok := p.(httpapi.RouteRulesPlugin); ok {
			rules, err := httpapi.DeclareRouteRules(ic.RateLimits, name, rp.RouteRateLimitRules())
			if err != nil {
				return nil, fmt.Errorf("plugin %q route rules: %w", name, err)
			}
			routeRules = append(routeRules, rules...)
		}
	}

	// Application tables last, so they can extend anything declared above
	if cfg.Schema != nil {
		if err := cfg.Schema(&scopedSchemaRegistry{inner: schemaRegistry, owner: appName}); err != nil {
			return nil, fmt.Errorf("application schema declaration failed: %w", err)
		}
	}

	// Freeze all catalogs and the schema registry
	hookCatalog.Freeze()
	tokenCatalog.Freeze()
	rateLimitCatalog.Freeze()
	permissionCatalog.Freeze()
	if err := schemaRegistry.Freeze(); err != nil {
		return nil, err
	}

	// The resolver is derived from the frozen registry, never authored
	// separately, so it is complete before any adapter or driver exists.
	resolver := migration.NewSchemaResolver()
	resolver.Freeze(migration.BuildSchemaResolverTable(schemaRegistry, migrationCfg))

	return &PreparedApp{
		Order:       order,
		AppName:     appName,
		Hooks:       hookCatalog,
		Tokens:      tokenCatalog,
		RateLimits:  rateLimitCatalog,
		RouteRules:  routeRules,
		Permissions: permissionCatalog,
		Schemas:     schemaRegistry,
		Resolver:    resolver,
		Migration:   migrationCfg,
		Custom:      cfg.Migrations,
		plugins:     plugins,

		SkipSecretVersions: cfg.SkipSecretVersions,
	}, nil
}

// Declared is what migration tooling converges the database on: every
// declared table plus the application's custom migrations.
func (a *PreparedApp) Declared() migration.Declared {
	return migration.Declared{Schemas: a.Schemas, Custom: a.Custom}
}

// BootConfig is everything Boot needs beyond the prepared app and the
// database. Only Crypto.Secrets is required; every other zero value means
// the documented default.
type BootConfig struct {
	Crypto crypto.Config

	// KV is optional. nil = sessions and rate-limit counters use the database.
	KV behemoth.KeyValueStorage

	// Telemetry is optional. Build it with telemetry.New. A nil field of a
	// struct literal is handled as New handles a nil argument. Without a
	// logger, Boot writes its own Warn lines to standard error, and every
	// other line is dropped. Without an audit recorder, Boot records audit
	// events in the audit_log table. Without a metrics sink or a tracer,
	// metrics and spans are dropped.
	Telemetry *telemetry.Telemetry

	// Hooks registers the application's own hook handlers, under the owner
	// name PreparedApp.AppName ("app" by default). It runs after every
	// plugin's Register, so the application can hook any declared point
	// without writing a plugin. Among handlers of equal priority with no
	// Before/After constraint between them, the application's run last.
	// HookOptions.Before/After may name the application like a plugin. Like
	// a plugin, it may register one handler per point. nil = the application
	// registers no handlers.
	Hooks func(reg core.HookRegistry) error

	// RateLimit changes the declared rate-limit rules by name, and says what
	// a rule does when its count fails or takes too long. The zero value
	// keeps every rule as declared, waits up to core.DefaultRateLimitTimeout
	// for each count, and refuses a request whose count failed or timed out
	// with an unavailable error (503 server_busy over HTTP). Boot fails on a
	// name or a value it doesn't know. It logs a warning while
	// RateLimit.Timeout is unset, and one that names the rules that are off
	// or fail open.
	RateLimit core.RateLimitConfig
	// Session sets the sessions' lifetimes, limits, and cache. Boot fails on
	// a value it doesn't know. It logs a warning at each start while KV is
	// set and Session.CacheFailureMode is core.FailOpen.
	Session core.SessionConfig
	// Token changes how long the tokens of a kind are valid, such as a magic
	// link's. Boot fails on a negative lifetime, and on a kind that is not
	// declared.
	Token core.TokenConfig

	// AllowUnenforcedForeignKeys lets Boot start on a database that does not
	// enforce the foreign keys its tables declare, which SQLite does not
	// unless the connection was opened with them on. Boot then logs a
	// warning instead of failing. Without enforced foreign keys, a session
	// can outlive a user that was deleted while the user signed in. Default
	// false: Boot fails.
	AllowUnenforcedForeignKeys bool

	// AllowMissingSecretVersions lists versions of the master secret that
	// Boot may start without. Boot refuses to start when a version that the
	// secret_versions table records, and that isn't retired, is missing
	// from the secret source, since values may still depend on it. A
	// listed version is let through, such as one whose secret is lost, so
	// that the instance can start and Instance.RetireVersion can retire it.
	// Remove the version from the list once it is retired. Boot logs a
	// warning at each start while the list isn't empty, and fails on a
	// version under 1. With PrepareConfig.SkipSecretVersions set, Boot
	// checks no version, and the list changes nothing. Default empty.
	AllowMissingSecretVersions []int

	// Services lists the services that may call Behemoth as themselves, by
	// name. Each has a key, which it sends as a bearer token, and the admin
	// permissions it may use. A name is lowercase snake case of at most 64
	// characters, and the audit log records it as the actor. Boot loads the
	// keys, and fails on a service whose name or settings
	// core.ServiceConfig refuses, on a malformed key, and on one key in two
	// services. With a service listed, Boot also mounts
	// POST /session/introspect (httpapi.IntrospectionRoutes). Default empty:
	// every service key is refused.
	Services map[string]core.ServiceConfig

	// Purge makes the instance delete old rows on a timer: ended sessions
	// and tokens, passed rate-limit windows, expired codes and reservations,
	// and, when asked, old audit events. Zero value = no timer; the
	// application calls Store.Purge itself.
	Purge PurgeConfig

	// Audit says what the audit events behemoth records hold. Zero value =
	// every event in full, the client's IP address and user agent included.
	// Where events go is Telemetry's audit recorder.
	Audit core.AuditConfig

	// JWT configures the JWTs behemoth issues. Naming an external audience
	// (Audiences[JWTExternal]) turns session tokens on: POST /session/token
	// and the key set route at JWKSPath are mounted. An empty Issuer is
	// RouterConfig.BaseURL. Zero value = session tokens off.
	JWT crypto.JWTConfig

	// Mail gives behemoth the application's mail sender, which plugins
	// that send messages need (magic link, email verification). Zero value
	// = no sender; such a plugin then fails Boot.
	Mail core.MailConfig

	// SMS gives behemoth the application's SMS sender, which plugins that
	// send text messages need (phone number). Zero value = no sender; such
	// a plugin then fails Boot.
	SMS core.SMSConfig

	// Outbound configures the client behemoth calls other services with,
	// AuthContext.HTTPClient: a timeout, whether redirects are followed, a
	// user agent, and a transport for a proxy of the application's own.
	// Every call is a span on Telemetry. Zero value = outbound's defaults:
	// a 10-second timeout, no redirects, and the proxy from the
	// environment.
	Outbound outbound.Options

	// Router configures behemoth's routes: base path, error mapping,
	// client-IP resolution, and how the session token travels over HTTP
	// (Carrier). Zero value = documented defaults.
	Router httpapi.RouterConfig

	// HTTP mounts behemoth's routes onto the application's framework
	// instance, e.g. ginadapter.New(engine). nil = routes are built and
	// checked but not served (workers, CLIs).
	HTTP httpapi.FrameworkDriver

	// CheckOnly makes Boot run every check of a start without its effects,
	// for a command that tells whether an application can start with its
	// settings, its secrets, and its database. Boot then writes nothing to
	// the database, and starts no watch, no purges, and no background work
	// of a plugin (core.BackgroundPlugin). It checks the versions of the
	// master secret against the secret_versions table and doesn't record
	// them: once recorded, a version that was only tried would have to stay
	// in the secret source.
	//
	// Boot still calls each plugin's Init. The plugins that come with
	// Behemoth write nothing there.
	//
	// Close the Instance after the check, and don't run the application on
	// it. Boot fails when HTTP is set too. Default false.
	CheckOnly bool
}

// IndexChecker is an optional interface of a Database on which a missing
// index goes unnoticed. Boot calls CheckIndexes once with every declared
// table, before anything is written, and fails when it returns an error.
//
// The MongoDB adapter implements it. MongoDB has no migration driver, so
// nothing creates the indexes a schema declares unless the application calls
// the adapter's EnsureIndexes, and without a unique index MongoDB stores the
// duplicates it was declared to refuse. The SQL adapters don't implement it:
// their indexes come with the tables their migration drivers create, and a
// missing table fails the first query.
//
// It is declared here and not next to behemoth.TransactionChecker because it
// names schema.Table, and the schema package imports behemoth.
type IndexChecker interface {
	// CheckIndexes returns an error when an index that enforces uniqueness
	// is missing. A missing index that only speeds reads up is returned as
	// a warning, one line per index, which Boot logs.
	CheckIndexes(ctx context.Context, tables []schema.Table) (warnings []string, err error)
}

// Boot turns a PreparedApp into a running [Instance], whose Auth holds the
// AuthContext. db must have been built with app.Resolver, otherwise
// application queries and migrations disagree on physical table and column
// names.
//
// ctx bounds Boot itself: the database checks and the first load of the
// secrets. The work Boot starts, such as the secret watch, keeps ctx's
// values but not its cancellation or its deadline: it runs until
// [Instance.Close]. A Boot that fails calls Close itself before it returns.
//
// Boot logs a Warn line for each setting that weakens a protection or looks
// like a mistake, at every start. Without a logger in cfg.Telemetry, it
// writes these lines to standard error.
func Boot(ctx context.Context, app *PreparedApp, db behemoth.Database, cfg BootConfig) (_ *Instance, err error) {
	if app == nil {
		return nil, errs.NewConfigurationError("Boot", "Boot requires the result of Prepare", nil)
	}
	if db == nil {
		return nil, errs.NewConfigurationError("Boot", "a Database is required", nil)
	}
	// Fail here instead of on the first hooked write (a sign-up) when the
	// database is deployed without transactions, e.g. a standalone MongoDB.
	if checker, ok := db.(behemoth.TransactionChecker); ok {
		if err := checker.CheckTransactions(ctx); err != nil {
			return nil, fmt.Errorf("database transaction check failed: %w", err)
		}
	}
	if cfg.CheckOnly && cfg.HTTP != nil {
		return nil, errs.NewConfigurationError("Boot", "BootConfig.CheckOnly is set together with BootConfig.HTTP: an instance that only checks can't serve requests", nil)
	}
	plugins, order := app.plugins, app.Order
	kv := cfg.KV

	tel := telemetry.OrDefault(cfg.Telemetry)
	bootLog := bootLogger(tel, os.Stderr)
	// Fail here instead of storing duplicates when the database has no way
	// to refuse them: on MongoDB a missing unique index is silent.
	if checker, ok := db.(IndexChecker); ok {
		warnings, err := checker.CheckIndexes(ctx, app.Schemas.All())
		if err != nil {
			return nil, fmt.Errorf("database index check failed: %w", err)
		}
		for _, w := range warnings {
			bootLog.Warn(ctx, "a declared index is missing; reads that use it scan the collection", behemoth.M{"index": w})
		}
	}
	// Fail here when a deleted user's session could outlive the user: on
	// SQLite a connection enforces foreign keys only if it was opened so.
	if checker, ok := db.(behemoth.ForeignKeyChecker); ok {
		if err := checker.CheckForeignKeys(ctx); err != nil {
			if !cfg.AllowUnenforcedForeignKeys {
				return nil, fmt.Errorf("database foreign key check failed: %w", err)
			}
			bootLog.Warn(ctx, "foreign keys are not enforced; a session can outlive a user deleted while signing in", behemoth.M{"reason": err.Error()})
		}
	}
	if !tel.AuditConfigured() {
		// Auditing is on unless the application says otherwise: events go
		// to the audit_log table. The recorder gets a store of its own,
		// without data hooks or an encryptor, because it is needed before
		// either exists and the table uses neither.
		tel.Audit = store.NewAuditRecorder(store.New(db, store.WithSchema(app.Resolver), store.WithTelemetry(tel)))
	}

	cryptoSuite, err := crypto.New(ctx, cfg.Crypto, tel)
	if err != nil {
		return nil, err
	}

	// Registration phase
	hookRegistry := dispatch.NewHookRegistry(app.Hooks)
	booted := make([]core.Plugin, 0, len(order))
	for _, name := range order {
		p := lookup(plugins, name)
		if p == nil {
			return nil, errs.NewConfigurationError("Boot", fmt.Sprintf("internal error: resolved plugin name %q not found", name), nil)
		}
		scoped := hookRegistry.For(name)
		if err := p.Register(scoped); err != nil {
			return nil, fmt.Errorf("plugin %q Register failed: %w", name, err)
		}
		booted = append(booted, p)
	}

	// The application registers last, like its schema is declared last. Its
	// handlers are ordered as if it were the last plugin to boot.
	hookOrder := order
	if cfg.Hooks != nil {
		if err := cfg.Hooks(hookRegistry.For(app.AppName)); err != nil {
			return nil, fmt.Errorf("application hook registration failed: %w", err)
		}
		hookOrder = append(append([]string{}, order...), app.AppName)
	}

	frozenChains, err := dispatch.FreezeChains(app.Hooks, hookRegistry, hookOrder)
	if err != nil {
		return nil, err
	}

	// Counters fire no data hooks, so they get a store of their own: the
	// one plugins use is built later, from the dispatcher this feeds.
	rateLimiter, err := ratelimit.NewDefaultRateLimiter(app.RateLimits, kv, store.New(db, store.WithSchema(app.Resolver), store.WithTelemetry(tel)), cfg.RateLimit, cfg.Audit, tel)
	if err != nil {
		return nil, err
	}
	// One client-IP configuration for sessions, route rate limiting, and audit
	// events, so that all of them see the same address for a request.
	ipCfg, err := httpapi.NewClientConfig(cfg.Router.TrustedProxies, cfg.Router.ClientIPHeader)
	if err != nil {
		return nil, err
	}
	dispatcher := dispatch.NewDefaultDispatcher(app.Hooks, frozenChains, rateLimiter, cfg.Audit, tel)

	origins, err := core.NewTrustedOrigins(cfg.Router.TrustedOrigins)
	if err != nil {
		return nil, errs.NewConfigurationError("Boot", "RouterConfig.TrustedOrigins", err)
	}
	// Built whatever the delivery, so a malformed BaseURL fails here.
	originCheck, err := httpapi.NewOriginCheck(cfg.Router.BaseURL, origins)
	if err != nil {
		return nil, errs.NewConfigurationError("Boot", "RouterConfig.BaseURL", err)
	}
	if err := cfg.Outbound.Validate(); err != nil {
		return nil, errs.NewConfigurationError("Boot", err.Error(), err)
	}
	if err := cfg.Purge.Validate(); err != nil {
		return nil, errs.NewConfigurationError("Boot", err.Error(), err)
	}
	if err := cfg.Router.Carrier.Validate(); err != nil {
		return nil, errs.NewConfigurationError("Boot", err.Error(), err)
	}
	if err := checkCookieAgainstBaseURL(cfg.Router.Carrier.WithDefaults(), cfg.Router.BaseURL); err != nil {
		return nil, errs.NewConfigurationError("Boot", err.Error(), err)
	}

	mailer := messaging.NewMailer(cfg.Mail, tel)
	sms := messaging.NewSMS(cfg.SMS, tel)
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	inst := &Instance{db: db, kv: kv, cancel: cancel, mail: mailer, sms: sms, plugins: booted, skipSecretVersions: app.SkipSecretVersions}

	defer func() {
		if err == nil {
			return
		}
		if cerr := inst.Close(ctx); cerr != nil {
			err = errors.Join(err, cerr)
		}
	}()

	ac := &core.AuthContext{
		DB:          db,
		KV:          kv,
		Dispatcher:  dispatcher,
		RateLimiter: rateLimiter,
		Crypto:      cryptoSuite,
		Telemetry:   tel,
		Origins:     origins,
		// One client for every outbound call, so each gets the same rules
		// (ADR-0003).
		HTTPClient: outbound.NewClient(cfg.Outbound, tel),
		// The session manager applies the same defaults to the same value.
		SessionConfig: cfg.Session.WithDefaults(),
		Mailer:        mailer,
		SMS:           sms,
		Public:        schema.NewPublicView(app.Schemas.All()), // the registry was frozen by Prepare
	}
	inst.Auth = ac

	if err := dispatch.CheckDataHookPoints(app.Hooks); err != nil {
		return nil, err
	}
	// Seal refuses a purpose that no owner lists, so that each sealed value
	// has an owner that can move it to another version of the master
	// secret (ADR-0016).
	purposes, err := sealPurposes(plugins, order)
	if err != nil {
		return nil, err
	}
	// The store's data hooks dispatch with ac, and the managers persist
	// through the store, so they are built in that order.
	ac.Store = store.New(db, store.WithHooks(dispatch.NewDataHooks(ac)), store.WithSchema(app.Resolver),
		store.WithEncryptor(cryptoSuite.AtRest), store.WithSealPurposes(purposes...), store.WithTelemetry(tel))
	ac.Codes = auth.NewCodeManager(ac.Store, cryptoSuite)
	if err := checkTokenConfig(app.Tokens, cfg.Token); err != nil {
		return nil, err
	}
	ac.TokenManager = auth.NewDefaultTokenManager(ac.Store, kv, app.Tokens, cryptoSuite, dispatcher, cfg.Token, ac)
	if err := cfg.Session.Validate(); err != nil {
		return nil, errs.NewConfigurationError("Boot", err.Error(), err)
	}
	ac.SessionManager = auth.NewSessionManager(ac.Store, kv, cryptoSuite, cfg.Session, dispatcher, tel, ac)
	ac.Access = auth.NewAccess(app.Permissions, ac.SessionManager.IsFresh)
	services, err := loadServices(ctx, cfg.Services, app.Permissions, tel)
	if err != nil {
		return nil, err
	}
	ac.Authenticator = auth.NewAuthenticator(ac.SessionManager, services.keys, tel)
	ac.CallerSessions = auth.NewCallerSessions(ac)
	ac.SessionIntrospector = auth.NewSessionIntrospector(ac)

	// JWTs: internal ones always, external ones and session tokens when an
	// external audience is named. The external keys are derived from the
	// master secret, so there is nothing to create first (ADR-0002).
	jwtCfg := cfg.JWT.WithDefaults()
	if jwtCfg.Issuer == "" {
		jwtCfg.Issuer = cfg.Router.BaseURL
	}
	if err := jwtCfg.Validate(); err != nil {
		return nil, errs.NewConfigurationError("Boot", err.Error(), err)
	}
	var externalKeys crypto.ExternalKeySet
	if jwtCfg.ExternalEnabled() {
		externalKeys = crypto.NewDerivedKeySet(cryptoSuite.Keys)
	}
	jwtProvider := crypto.NewJWTProvider(cryptoSuite.JWTSign, externalKeys, jwtCfg)
	ac.JWT = jwtProvider
	ac.SessionTokens = auth.NewSessionTokens(jwtProvider, dispatcher, ac, ac.SessionManager, jwtCfg)

	// Init before routing, so Routes() and Middlewares() may rely on
	// anything a plugin sets up in Init.
	for _, name := range order {
		p := lookup(plugins, name)
		if err := p.Init(ac); err != nil {
			return nil, fmt.Errorf("plugin %q Init failed: %w", name, err)
		}
	}

	// The route table is built and conflict-checked even without an HTTP
	// driver, so a misconfiguration surfaces the same way in every process.
	router := httpapi.NewRouter(cfg.Router, ac)
	var globalMiddleware []httpapi.Middleware
	// A bearer token is never sent by the browser on its own, so only the
	// cookie deliveries need the origin check and the refusal of form
	// bodies behind it. Both run before the plugins' middleware.
	if router.TokenCarrier().Config().Delivery.ReadsCookie() {
		globalMiddleware = append(globalMiddleware, originCheck.Middleware(), httpapi.RefuseFormContentTypes())
	}
	for _, name := range order {
		p, ok := lookup(plugins, name).(httpapi.Plugin)
		if !ok {
			continue // a plugin without routes
		}
		if err := router.Mount(name, p.Meta().MountPath, p.Routes()); err != nil {
			return nil, err
		}
		globalMiddleware = append(globalMiddleware, p.Middlewares()...)
	}

	// The routes on the caller's own session, which every client uses,
	// however its user signs in.
	if err := router.Mount(coreOwner, "", httpapi.SessionRoutes(ac.CallerSessions)); err != nil {
		return nil, err
	}

	// Only a service can call it, so without one, the routes are not mounted.
	if len(cfg.Services) > 0 {
		if err := router.Mount(coreOwner, "", httpapi.IntrospectionRoutes(ac.SessionIntrospector)); err != nil {
			return nil, err
		}
	}

	// Session tokens, when on: the exchange below the base path, and the
	// key set at its well-known path outside it.
	if jwtCfg.ExternalEnabled() {
		if err := router.Mount(coreOwner, "", httpapi.SessionTokenRoutes(ac.SessionTokens)); err != nil {
			return nil, err
		}
	}
	if err := router.MountAbsolute(coreOwner, httpapi.KeySetRoutes(externalKeys, jwtCfg.JWKSPath)...); err != nil {
		return nil, err
	}

	// Route-scoped rate limiting is baked in once, before any driver sees the routes.
	// Authentication wraps each route inside its rate limit, so that a refused
	// request costs no session lookup.
	router.ApplyAuthentication(ac.Authenticator, ipCfg)
	router.ApplyRateLimiting(rateLimiter, app.RouteRules, ipCfg)

	if cfg.HTTP != nil {
		if err := router.Build(cfg.HTTP, globalMiddleware...); err != nil {
			return nil, err
		}
	}
	// After every check that needs no database, so that a configuration
	// mistake writes nothing.
	if err := checkAllowedMissingVersions(cfg.AllowMissingSecretVersions); err != nil {
		return nil, err
	}
	var allowedMissing []int
	if !app.SkipSecretVersions {
		allowedMissing, err = checkSecretVersions(ctx, ac.Store, cryptoSuite.Keys, app.Resolver, cfg.AllowMissingSecretVersions)
		if err != nil {
			return nil, err
		}
	}
	if !app.SkipSecretVersions && !cfg.CheckOnly {
		// After the check, so that a start it refuses records nothing.
		if err := recordSecretVersions(ctx, ac.Store, cryptoSuite.Keys, app.Resolver, bootLog); err != nil {
			return nil, err
		}
		// Before the watch starts, so that no rotation goes unrecorded. Its
		// lines name the crypto component, next to the key manager's line
		// about the rotation.
		cryptoSuite.Keys.OnRotation(recordOnRotation(runCtx, ac.Store, cryptoSuite.Keys, tel.Named("crypto").Logger))
	}

	watchable := cryptoSuite.Watchable()
	logBootSummary(ctx, bootLog, order, backgroundPlugins(booted), len(router.Routes()), watchable, services, cfg, app.SkipSecretVersions, allowedMissing)
	if cfg.CheckOnly {
		return inst, nil
	}
	// The watches, the purges and the plugins' work start last, so that a
	// Boot that fails has started none.
	// A source that can't report new secrets doesn't get a new goroutine and
	// its Watch would return immediately.
	// The key manager logs a watch that stops, so its error is not needed here.
	if watchable {
		watchDone := make(chan struct{})
		inst.watchDone = watchDone
		go func() {
			defer close(watchDone)
			_ = cryptoSuite.Watch(runCtx)
		}()
	}
	if len(services.watched) > 0 {
		servicesDone := make(chan struct{})
		inst.servicesDone = servicesDone
		go func() {
			defer close(servicesDone)
			services.watch(runCtx, tel.Named("auth").Logger)
		}()
	}
	if cfg.Purge.Interval > 0 {
		purgeDone := make(chan struct{})
		inst.purgeDone = purgeDone
		go func() {
			defer close(purgeDone)
			runPurges(runCtx, ac.Store, cfg.Purge, tel.Named("purge").Logger)
		}()
	}
	inst.pluginWork = startPluginWork(runCtx, booted, tel.Named("background").Logger)
	return inst, nil
}

// checkCookieAgainstBaseURL reports a session cookie that does not fit the
// base URL, under the deliveries that set one. carrier has its defaults
// applied, and baseURL has been parsed by NewOriginCheck already, so its
// scheme is http or https.
//
//   - SameSiteNone needs a base URL. The browser then sends the cookie with
//     cross-site requests, the origin check is all that refuses a forged
//     one, and without a base URL the check compares with the Host header.
//   - CookieInsecure needs an http base URL. Over HTTPS a browser keeps a
//     Secure cookie, behind a proxy that terminates TLS too. There the
//     setting only lets the cookie travel over plain HTTP as well, and lets
//     a plain-HTTP response replace it. Without a base URL, Boot can't tell
//     which scheme the browser uses.
//   - An http base URL needs CookieInsecure, localhost included. A browser
//     drops a Secure cookie that arrives over plain HTTP, and Safari does on
//     localhost too. Every sign-in would then seem to succeed and leave no
//     session.
//   - CookieDomain has to be the base URL's host or a parent of it. A
//     browser drops a cookie whose Domain does not cover the host that set
//     it, and every sign-in would then seem to succeed and leave no session.
func checkCookieAgainstBaseURL(carrier httpapi.TokenCarrierConfig, baseURL string) error {
	if !carrier.Delivery.ReadsCookie() {
		return nil
	}
	if baseURL == "" {
		switch {
		case carrier.CookieSameSite == httpapi.SameSiteNone:
			return fmt.Errorf("RouterConfig.Carrier.CookieSameSite %q needs RouterConfig.BaseURL, which the origin check compares requests with", carrier.CookieSameSite)
		case carrier.CookieInsecure:
			return errors.New("RouterConfig.Carrier.CookieInsecure needs RouterConfig.BaseURL, set to the http address a browser reaches behemoth at, such as http://localhost:8080")
		}
		return nil
	}
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return fmt.Errorf("RouterConfig.BaseURL %q: %w", baseURL, err)
	}
	// url.Parse lowercases the scheme.
	switch plainHTTP := u.Scheme == "http"; {
	case carrier.CookieInsecure && !plainHTTP:
		return fmt.Errorf("RouterConfig.Carrier.CookieInsecure is set with the https RouterConfig.BaseURL %q, where a browser keeps a Secure cookie, behind a proxy that terminates TLS too; leave CookieInsecure off", baseURL)
	case !carrier.CookieInsecure && plainHTTP:
		return fmt.Errorf("RouterConfig.BaseURL %q is http, where a browser drops a Secure cookie, Safari on localhost too; set RouterConfig.Carrier.CookieInsecure for development over plain HTTP, or use the https address", baseURL)
	}
	domain := strings.ToLower(strings.TrimPrefix(carrier.CookieDomain, "."))
	if domain == "" {
		return nil
	}
	if host := strings.ToLower(u.Hostname()); host != domain && !strings.HasSuffix(host, "."+domain) {
		return fmt.Errorf("RouterConfig.Carrier.CookieDomain %q does not cover the host of RouterConfig.BaseURL %q, so a browser would drop the session cookie", carrier.CookieDomain, baseURL)
	}
	return nil
}

// bootLogger returns the logger Boot writes its own lines to: the logger of
// Boot's telemetry (tel), named "boot". When tel has no logger, it returns
// one that writes the Warn lines to w as text, and drops the Info line.
// Boot passes standard error as w, so that a setting that weakens a
// protection is reported even then.
func bootLogger(tel *telemetry.Telemetry, w io.Writer) telemetry.Logger {
	// telemetry.New, which OrDefault calls, sets NoOpLogger in place of a
	// nil logger.
	if _, none := tel.Logger.(telemetry.NoOpLogger); none {
		return telemetry.New(telemetry.NewTextLogger(w, slog.LevelWarn), nil, nil).Named("boot").Logger
	}
	return tel.Named("boot").Logger
}

// logBootSummary writes one Info line describing what Boot built, and one
// Warn line per configuration that is valid but probably a mistake, or that
// weakens a protection. It runs last, so a line means Boot succeeded.
// order holds the names of the plugins, and background those of the ones with
// background work. skipSecretVersions is PrepareConfig.SkipSecretVersions, and
// allowedMissing the versions of the master secret that
// cfg.AllowMissingSecretVersions let this start go on without
// (logSecretVersionWarnings).
func logBootSummary(ctx context.Context, log telemetry.Logger, order, background []string, routes int, secretWatch bool, services *callingServices, cfg BootConfig, skipSecretVersions bool, allowedMissing []int) {
	message := "behemoth booted"
	if cfg.CheckOnly {
		message = "behemoth can boot; BootConfig.CheckOnly is set, so nothing was recorded or started"
	}
	log.Info(ctx, message, behemoth.M{
		"plugins":            order,
		"background_plugins": background, // of those, the ones with background work (core.BackgroundPlugin)
		"routes":             routes,
		"routes_mounted":     cfg.HTTP != nil,             // false: built and checked, not served (a worker, a CLI)
		"kv":                 cfg.KV != nil,               // false: sessions and rate-limit counters use the database only
		"secret_watch":       secretWatch,                 // false: the secret source reports no new secrets; a rotation needs a restart
		"services":           services.names,              // those that may call with a key
		"services_watched":   services.watchedNames(),     // of those, the ones whose keys can change without a restart
		"purge_interval":     cfg.Purge.Interval.String(), // 0s: the instance purges nothing by itself
	})
	if cfg.Router.ClientIPHeader != "" && len(cfg.Router.TrustedProxies) == 0 {
		log.Warn(ctx, "RouterConfig.ClientIPHeader is set but TrustedProxies is empty; the header is ignored and every request is attributed to its direct peer",
			behemoth.M{"header": cfg.Router.ClientIPHeader})
	}
	// Only where routes are served with the session token in a cookie: a
	// worker or a CLI answers no request, and a bearer delivery sets no
	// cookie and runs no origin check. A check can't know which start it is
	// for, so it warns as one that serves.
	if (cfg.HTTP != nil || cfg.CheckOnly) && cfg.Router.Carrier.WithDefaults().Delivery.ReadsCookie() {
		if cfg.Router.BaseURL == "" {
			log.Warn(ctx, "RouterConfig.BaseURL is not set; the origin check compares each request's Origin with its Host header, which refuses browser requests behind a proxy that rewrites Host. If browsers reach behemoth over plain HTTP, set BaseURL to that http address and set RouterConfig.Carrier.CookieInsecure; otherwise a browser drops the Secure session cookie, Safari on localhost too, and a sign-in leaves no session", nil)
		}
		// CookieInsecure is for development over plain HTTP, so every start
		// says it is on.
		if cfg.Router.Carrier.CookieInsecure {
			log.Warn(ctx, "RouterConfig.Carrier.CookieInsecure is set; the session cookie has no Secure attribute and travels over plain HTTP, where anyone on the network path can read it and take over the session", nil)
		}
		// Only with an https base URL. With an http one, every page is served
		// over plain HTTP, which the CookieInsecure warning covers, and
		// without one Boot can't tell the scheme.
		if own, err := core.ParseOrigin(cfg.Router.BaseURL); err == nil && strings.HasPrefix(own, "https://") {
			if plain := plainHTTPOrigins(cfg.Router.TrustedOrigins); len(plain) > 0 {
				log.Warn(ctx, "RouterConfig.TrustedOrigins has plain-HTTP origins and RouterConfig.BaseURL is https; anyone on the network path can change a page served from one of them, and the origin check accepts the changed page's requests",
					behemoth.M{"origins": plain})
			}
		}
	}
	// A timeout nobody chose, and limits that are off or fail open, are
	// valid but weaken a protection, so every start says so. See ADR-0012.
	if cfg.RateLimit.Timeout == 0 {
		log.Warn(ctx, "RateLimitConfig.Timeout is not set; a rate-limit count waits up to the default before the rule's failure mode applies, so set a timeout measured against the counter storage",
			behemoth.M{"default": core.DefaultRateLimitTimeout.String()})
	}
	if weakened := weakenedRateLimits(cfg.RateLimit); len(weakened) > 0 {
		log.Warn(ctx, "rate limits are off or fail open; a request bound by a rule is not counted while the rule is off, and goes through when its count fails or times out", weakened)
	}
	// The parameters are valid, but under OWASP's minimum, as when they were
	// copied from a test that keeps hashing fast. Guessing a password from a
	// stolen hash also takes the pepper, which comes from the master secret.
	password := cfg.Crypto.Password.WithDefaults()
	if least := leastHashMemory(password.Iterations); password.Memory < least {
		log.Warn(ctx, "crypto.Config.Password is weaker than the least OWASP recommends for Argon2id; if the password hashes and the master secret leak, the passwords are faster to guess, so raise Memory to least_memory_kib",
			behemoth.M{"memory_kib": password.Memory, "iterations": password.Iterations, "least_memory_kib": least})
	}
	// Without a key-value storage there is no session cache to fail, so
	// the mode changes nothing. See ADR-0014.
	if cfg.KV != nil && cfg.Session.CacheFailureMode == core.FailOpen {
		session := cfg.Session.WithDefaults()
		ttl := session.UnversionedCacheTTL
		if _, ok := cfg.KV.(core.VersionedCache); ok {
			ttl = session.VersionedCacheTTL
		}
		log.Warn(ctx, "SessionConfig.CacheFailureMode is fail_open; a revoke or a user's deletion whose session cache write fails succeeds, and the cached copy keeps the session valid until it expires",
			behemoth.M{"cache_ttl": ttl.String()})
	}
	logSecretVersionWarnings(ctx, log, skipSecretVersions, cfg.AllowMissingSecretVersions, allowedMissing)
}

// plainHTTPOrigins returns the trusted origins (trusted, as in
// RouterConfig.TrustedOrigins) that a browser loads over plain HTTP from
// another machine: the http origins other than localhost and the loopback
// addresses. Each is written as core.ParseOrigin writes it. Boot logs them
// as a warning at startup when the base URL is https.
//
// An entry that is not an origin is skipped. Boot has refused it already.
func plainHTTPOrigins(trusted []string) []string {
	var plain []string
	for _, raw := range trusted {
		origin, err := core.ParseOrigin(raw)
		if err != nil || !strings.HasPrefix(origin, "http://") {
			continue
		}
		if u, err := url.Parse(origin); err == nil && !weburl.IsLoopback(u.Hostname()) {
			plain = append(plain, origin)
		}
	}
	return plain
}

// leastHashMemory returns OWASP's minimum memory, in KiB, for an Argon2id
// password hash with this many iterations. The Password Storage Cheat Sheet
// lists five settings that it counts as equally strong, each with less
// memory and one more pass than the one before. It lists none with less than
// 7 MiB, so more passes don't make up for less memory than that. All five
// have one lane. More lanes split the same memory, so their number plays no
// part here.
//
// https://cheatsheetseries.owasp.org/cheatsheets/Password_Storage_Cheat_Sheet.html#argon2id,
// read on 2026-12-24.
func leastHashMemory(iterations uint32) uint32 {
	const mib = 1024
	switch iterations {
	case 0, 1:
		return 46 * mib
	case 2:
		return 19 * mib
	case 3:
		return 12 * mib
	case 4:
		return 9 * mib
	}
	return 7 * mib
}

// weakenedRateLimits lists what the rate-limit config (cfg) turns off or
// lets fail open. Boot logs the list as a warning at startup. Its fields:
//
//   - "failure_mode": set to "fail_open" when every rule without a mode of
//     its own fails open
//   - "fail_open": the names of the rules set to fail open
//   - "disabled": the names of the rules that are turned off
//
// The list is empty when cfg weakens no rule.
func weakenedRateLimits(cfg core.RateLimitConfig) behemoth.M {
	fields := behemoth.M{}
	if cfg.FailureMode == core.FailOpen {
		fields["failure_mode"] = string(core.FailOpen)
	}
	var open, off []string
	for _, name := range slices.Sorted(maps.Keys(cfg.Rules)) {
		switch rule := cfg.Rules[name]; {
		case rule.Disabled:
			off = append(off, name)
		case rule.FailureMode == core.FailOpen:
			open = append(open, name)
		}
	}
	if len(open) > 0 {
		fields["fail_open"] = open
	}
	if len(off) > 0 {
		fields["disabled"] = off
	}
	return fields
}

// ResolvePluginOrder builds a dependency DAG from every plugin's declared
// PluginMeta.Dependencies, resolves it via utils.KahnSort, and returns
// plugins in an order where every hard dependency precedes its dependant.
func ResolvePluginOrder(plugins []core.Plugin) ([]string, error) {
	byName := make(map[string]core.Plugin, len(plugins))
	metas := make(map[string]core.PluginMeta, len(plugins))

	// Step 1: collect each plugin's declared metadata, reject duplicate names up front
	for _, p := range plugins {
		meta := p.Meta()
		if meta.Name == "" {
			return nil, errs.NewConfigurationError("ResolvePluginOrder", "a plugin returned an empty Meta().Name", nil)
		}
		if _, dup := byName[meta.Name]; dup {
			return nil, errs.NewConfigurationError("ResolvePluginOrder", fmt.Sprintf("plugin name %q registered more than once", meta.Name), nil)
		}
		byName[meta.Name] = p
		metas[meta.Name] = meta
	}

	// Step 2: validate hard dependencies exist before building the graph.
	// A missing optional dependency is skipped (simply no edge).
	for name, meta := range metas {
		for _, dep := range meta.Dependencies {
			if _, exists := metas[dep.Name]; !exists && !dep.Optional {
				return nil, errs.NewConfigurationError("ResolvePluginOrder",
					fmt.Sprintf("plugin %q requires %q, which is not registered", name, dep.Name), nil)
			}
		}
	}

	// Step 3: build the graph in KahnSort's expected dependant direction.
	// PluginMeta expresses dependencies the natural way (A lists that it
	// depends on B) and this loop inverts that into graph[B] = [A, ...]..
	// Getting this backwards would make KahnSort silently produce a valid-looking but wrong order
	// (dependants before their dependencies)
	graphMap := make(map[string][]string, len(metas))
	for name := range metas {
		if _, ok := graphMap[name]; !ok {
			graphMap[name] = nil // ensure every plugin appears as a key even with zero dependants, so KahnSort's allNodes collection sees it
		}
	}
	for name, meta := range metas {
		for _, dep := range meta.Dependencies {
			if _, exists := metas[dep.Name]; !exists {
				continue // optional and absent
			}
			graphMap[dep.Name] = append(graphMap[dep.Name], name) // dep.Name's dependants include name
		}
	}

	// Step 4: sort, and report a cycle if one exists
	alphabetical := func(a, b string) bool { return a < b }
	order, cyclePath, ok := utils.KahnSort(graphMap, alphabetical)
	if !ok {
		return nil, errs.NewConfigurationError("ResolvePluginOrder",
			fmt.Sprintf("circular plugin dependency: %s", strings.Join(cyclePath, " -> ")), nil)
	}

	// Step 5: translate the []string order back into []Plugin
	// resolved := make([]Plugin, len(order))
	// for i, name := range order {
	// 	resolved[i] = byName[name]
	// }
	return order, nil
}

// Owner-injection wrappers - Declare phase scoping
type scopedHookCatalog struct {
	inner core.HookCatalog
	owner string
}

func (s *scopedHookCatalog) Declare(def core.HookPointDef) error {
	def.Owner = s.owner // overwritten unconditionally — a plugin cannot misattribute a declaration
	return s.inner.Declare(def)
}
func (s *scopedHookCatalog) Lookup(point core.HookPoint) (core.HookPointDef, bool) {
	return s.inner.Lookup(point)
}

func (s *scopedHookCatalog) All() []core.HookPointDef {
	return s.inner.All()
}

type scopedTokenCatalog struct {
	inner core.TokenCatalog
	owner string
}

func (s *scopedTokenCatalog) Declare(def core.TokenKindDef) error {
	def.Owner = s.owner
	return s.inner.Declare(def)
}
func (s *scopedTokenCatalog) Lookup(kind models.TokenKind) (core.TokenKindDef, bool) {
	return s.inner.Lookup(kind)
}

type scopedRateLimitCatalog struct {
	inner core.RateLimitCatalog
	owner string
}

func (s *scopedRateLimitCatalog) DeclareHookRateLimitRule(rule core.HookRateLimitRule) error {
	rule.Owner = s.owner
	return s.inner.DeclareHookRateLimitRule(rule)
}
func (s *scopedRateLimitCatalog) RulesForHook(point core.HookPoint) []core.HookRateLimitRule {
	return s.inner.RulesForHook(point)
}
func (s *scopedRateLimitCatalog) DeclareRule(rule core.RateLimitRule) error {
	rule.Owner = s.owner
	return s.inner.DeclareRule(rule)
}
func (s *scopedRateLimitCatalog) Rule(name string) (core.RateLimitRule, bool) {
	return s.inner.Rule(name)
}
func (s *scopedRateLimitCatalog) HasRule(name string) bool { return s.inner.HasRule(name) }

// scopedSchemaRegistry injects the declaring owner into every table and
// contribution, the same way the catalog wrappers above do.
// scopedPermissionCatalog is the PermissionCatalog a declarer receives: it
// records the declarer as the owner of what it declares.
type scopedPermissionCatalog struct {
	inner core.PermissionCatalog
	owner string
}

func (s *scopedPermissionCatalog) Declare(def core.PermissionDef) error {
	def.Owner = s.owner
	return s.inner.Declare(def)
}
func (s *scopedPermissionCatalog) Lookup(p core.Permission) (core.PermissionDef, bool) {
	return s.inner.Lookup(p)
}
func (s *scopedPermissionCatalog) All() []core.PermissionDef { return s.inner.All() }

type scopedSchemaRegistry struct {
	inner schema.Registry
	owner string
}

func (s *scopedSchemaRegistry) Declare(model behemoth.Model, table schema.Table) error {
	table.Owner = s.owner
	return s.inner.Declare(model, table)
}
func (s *scopedSchemaRegistry) ExtendColumn(c schema.ColumnContribution) error {
	c.Owner = s.owner
	return s.inner.ExtendColumn(c)
}
func (s *scopedSchemaRegistry) ExtendIndex(c schema.IndexContribution) error {
	c.Owner = s.owner
	return s.inner.ExtendIndex(c)
}
func (s *scopedSchemaRegistry) ExtendForeignKey(c schema.ForeignKeyContribution) error {
	c.Owner = s.owner
	return s.inner.ExtendForeignKey(c)
}
func (s *scopedSchemaRegistry) Lookup(name string) (schema.Table, bool) {
	return s.inner.Lookup(name)
}
func (s *scopedSchemaRegistry) LookupModel(name string) (behemoth.Model, bool) {
	return s.inner.LookupModel(name)
}
func (s *scopedSchemaRegistry) All() []schema.Table { return s.inner.All() }

// Freeze is Prepare's alone; a declarer freezing the registry early would
// lock out every declarer after it.
func (s *scopedSchemaRegistry) Freeze() error {
	return errs.NewConfigurationError("SchemaRegistry.Freeze", fmt.Sprintf("%q cannot freeze the schema registry", s.owner), nil)
}

func newScopedInitContext(
	hooks *dispatch.DefaultHookCatalog,
	tokens *auth.DefaultTokenCatalog,
	rl *ratelimit.DefaultRateLimitCatalog,
	permissions *auth.DefaultPermissionCatalog,
	schemas schema.Registry,
	owner string,
) *core.PluginInitContext {
	return &core.PluginInitContext{
		Hooks:       &scopedHookCatalog{inner: hooks, owner: owner},
		Tokens:      &scopedTokenCatalog{inner: tokens, owner: owner},
		RateLimits:  &scopedRateLimitCatalog{inner: rl, owner: owner},
		Permissions: &scopedPermissionCatalog{inner: permissions, owner: owner},
		Schemas:     &scopedSchemaRegistry{inner: schemas, owner: owner},
	}
}

func DetectPluginNameConflicts(plugins []core.Plugin) error {
	var conflicts strings.Builder
	var conflictDetected bool

	seen := make(map[string]int, len(plugins))
	for _, p := range plugins {
		if _, exists := seen[p.Meta().Name]; exists {
			conflictDetected = true
		}
		seen[p.Meta().Name] += 1
	}

	if conflictDetected {
		conflicts.WriteString("\nConflicting plugin names: \n")
		for k, v := range seen {
			if v > 1 {
				fmt.Fprintf(&conflicts, "\t %s - used %d times.\n", k, v)
			}
		}
		return errs.NewConfigurationError("Router.Mount", conflicts.String(), nil)
	}

	return nil
}

// checkOwnerNames rejects names that would make two owners indistinguishable:
// an application named like core, or a plugin named like core or the
// application. Owner names attribute tables and hook points and order hook
// handlers, so each must mean one thing.
func checkOwnerNames(plugins []core.Plugin, appName string) error {
	if appName == coreOwner {
		return errs.NewConfigurationError("Prepare",
			fmt.Sprintf("AppName %q is reserved for behemoth's own declarations", coreOwner), nil)
	}
	for _, p := range plugins {
		switch name := p.Meta().Name; name {
		case coreOwner:
			return errs.NewConfigurationError("Prepare",
				fmt.Sprintf("plugin name %q is reserved for behemoth's own declarations", name), nil)
		case appName:
			return errs.NewConfigurationError("Prepare",
				fmt.Sprintf("plugin name %q is the application's name (PrepareConfig.AppName); rename one of them", name), nil)
		}
	}
	return nil
}

// lookup finds the Plugin matching name. O(n) scan at boot-time plugin
// counts (dozens at most), called a handful of times total, not per-request.
// A nil return should never happen for a name that came out of
// ResolvePluginOrder's own output; Boot treats a nil result as an internal
// invariant violation, not a recoverable condition.
func lookup(plugins []core.Plugin, name string) core.Plugin {
	for _, p := range plugins {
		if p.Meta().Name == name {
			return p
		}
	}
	return nil
}

// CoreDeclareHookPoints declares every hook point behemoth's own code fires:
// the flow points of sign-up, sign-in and sign-out, the session and token
// manager points, and the data points the store fires (dispatch.NewDataHooks).
// A point has one phase, so an operation with a before and an after side is
// two points. Dispatching a point missing from this list is a configuration
// error.
func CoreDeclareHookPoints(ic *core.PluginInitContext) error {
	points := []core.HookPointDef{
		{Point: hooks.HookSignUpBefore, Owner: coreOwner, Phase: core.BeforeHookPhase},
		{Point: hooks.HookSignUpAfter, Owner: coreOwner, Phase: core.AfterHookPhase, Audit: &core.AuditSpec{}},
		{Point: hooks.HookSignUpFailed, Owner: coreOwner, Phase: core.FailedHookPhase, Audit: &core.AuditSpec{}},

		{Point: hooks.HookSignInBefore, Owner: coreOwner, Phase: core.BeforeHookPhase},
		{Point: hooks.HookSignInCredentialsVerified, Owner: coreOwner, Phase: core.BeforeHookPhase}, // also Before; a distinct checkpoint, not signIn's "after"
		{Point: hooks.HookSignInAfter, Owner: coreOwner, Phase: core.AfterHookPhase, Audit: &core.AuditSpec{}},
		{Point: hooks.HookSignInFailed, Owner: coreOwner, Phase: core.FailedHookPhase, Audit: &core.AuditSpec{}},

		{Point: hooks.HookSignOutBefore, Owner: coreOwner, Phase: core.BeforeHookPhase},
		{Point: hooks.HookSignOutAfter, Owner: coreOwner, Phase: core.AfterHookPhase, Audit: &core.AuditSpec{}},

		// fired by the session manager
		{Point: hooks.HookSessionBeforeCreate, Owner: coreOwner, Phase: core.BeforeHookPhase},
		{Point: hooks.HookSessionAfterCreate, Owner: coreOwner, Phase: core.AfterHookPhase, Audit: &core.AuditSpec{}},
		{Point: hooks.HookSessionBeforeRevoke, Owner: coreOwner, Phase: core.BeforeHookPhase},
		{Point: hooks.HookSessionAfterRevoke, Owner: coreOwner, Phase: core.AfterHookPhase, Audit: &core.AuditSpec{}},

		// fired by the session token flow; not audited: a client asks for a
		// token every few minutes, and its session is audited when created
		{Point: hooks.HookSessionTokenBeforeIssue, Owner: coreOwner, Phase: core.BeforeHookPhase},
		{Point: hooks.HookSessionTokenAfterIssue, Owner: coreOwner, Phase: core.AfterHookPhase},
		{Point: hooks.HookSessionTokenIssueFailed, Owner: coreOwner, Phase: core.FailedHookPhase},

		// fired by the token manager
		{Point: hooks.HookTokenBeforeIssue, Owner: coreOwner, Phase: core.BeforeHookPhase},
		{Point: hooks.HookTokenAfterIssue, Owner: coreOwner, Phase: core.AfterHookPhase, Audit: &core.AuditSpec{}},
		{Point: hooks.HookTokenConsumed, Owner: coreOwner, Phase: core.AfterHookPhase, Audit: &core.AuditSpec{}},
		{Point: hooks.HookTokenFailed, Owner: coreOwner, Phase: core.FailedHookPhase, Audit: &core.AuditSpec{}},

		// data hooks the store fires (see dispatch.NewDataHooks)
		{Point: hooks.HookUserBeforeCreate, Owner: coreOwner, Phase: core.BeforeHookPhase},
		{Point: hooks.HookUserAfterCreate, Owner: coreOwner, Phase: core.AfterHookPhase, Audit: &core.AuditSpec{Type: telemetry.AuditUserCreated}}, // written in the write's transaction
		{Point: hooks.HookUserBeforeUpdate, Owner: coreOwner, Phase: core.BeforeHookPhase},
		{Point: hooks.HookUserAfterUpdate, Owner: coreOwner, Phase: core.AfterHookPhase, Audit: &core.AuditSpec{Type: telemetry.AuditUserUpdated}}, // written in the write's transaction
		// fired once the write's transaction has committed
		{Point: hooks.HookUserCreated, Owner: coreOwner, Phase: core.AfterHookPhase},
		{Point: hooks.HookUserUpdated, Owner: coreOwner, Phase: core.AfterHookPhase},
		// a delete: Store.DeleteUser, with the user's sessions, accounts and tokens
		{Point: hooks.HookUserBeforeDelete, Owner: coreOwner, Phase: core.BeforeHookPhase},
		{Point: hooks.HookUserAfterDelete, Owner: coreOwner, Phase: core.AfterHookPhase, Audit: &core.AuditSpec{Type: telemetry.AuditUserDeleted}}, // written in the delete's transaction
		{Point: hooks.HookUserDeleted, Owner: coreOwner, Phase: core.AfterHookPhase},
	}
	for _, p := range points {
		if err := ic.Hooks.Declare(p); err != nil {
			return err
		}
	}
	return nil
}

// CoreDeclareSchema declares the tables core itself owns. Plugins and the
// application may extend them (ExtendColumn); the models carry those
// columns in their Extension.
//
// A table added here or removed changes the name of an application's first
// migration, which TestLauncherRunsAnApplication checks: update it too.
func CoreDeclareSchema(ic *core.PluginInitContext) error {
	for _, d := range []struct {
		model behemoth.Model
		table schema.Table
	}{
		{&models.User{}, models.UserTableSchema()},
		{&models.Session{}, models.SessionTableSchema()},
		{&models.Token{}, models.TokenTableSchema()},
		{&models.Account{}, models.AccountTableSchema()},
		{&models.RateLimit{}, models.RateLimitTableSchema()},
		{&models.AuditLog{}, models.AuditLogTableSchema()},
		{&models.VerificationCode{}, models.VerificationCodeTableSchema()},
		{&models.ReservedValue{}, models.ReservedValueTableSchema()},
	} {
		if err := ic.Schemas.Declare(d.model, d.table); err != nil {
			return err
		}
	}
	return nil
}

// CoreDeclareSecretVersions declares secret_versions, core's table of the
// versions of the master secret, under owner "core". Prepare calls it after
// CoreDeclareSchema, unless PrepareConfig.SkipSecretVersions is set, which
// is why the table isn't in CoreDeclareSchema's list. Like a table added
// there, it changes the name of an application's first migration.
func CoreDeclareSecretVersions(ic *core.PluginInitContext) error {
	return ic.Schemas.Declare(&models.SecretVersion{}, models.SecretVersionTableSchema())
}

// CoreDeclarePermissions declares the permissions core's own flows require:
// one for each flow of CallerSessions, core.PermissionSessionTokenIssue for
// SessionTokens.Issue, and core.PermissionSessionIntrospect for
// SessionIntrospector.Introspect. The last two are declared whether or not
// session tokens are on and a service is configured, so that the catalog does
// not depend on BootConfig.
func CoreDeclarePermissions(ic *core.PluginInitContext) error {
	for _, def := range []core.PermissionDef{
		{Name: core.PermissionSessionRead, Kind: core.PermissionSelf, Description: "See this session and your user"},
		{Name: core.PermissionSignOut, Kind: core.PermissionSelf, Description: "Sign out of this session"},
		{Name: core.PermissionSessionTokenIssue, Kind: core.PermissionSelf,
			Description: "Get a short-lived token that proves your session to another service"},
		{Name: core.PermissionSessionIntrospect, Kind: core.PermissionAdmin,
			Description: "Ask whether a user's session is active, and whose it is"},
	} {
		if err := ic.Permissions.Declare(def); err != nil {
			return err
		}
	}
	return nil
}

// The names of core's limits per client address. Each is a hook rule on its
// flow's before point, keyed by core.KeyByClientIP, so it counts every call
// of the flow, over HTTP or another transport, and not the requests to one
// path. A call whose caller has no address, such as code in the process, is
// not counted. RateLimitConfig.Rules changes them by name.
const (
	// RuleSignInAddress limits sign-ins per client address and sign-in
	// method (hooks.HookValueMethod): each method, such as emailpassword or
	// magiclink, keeps a count of its own.
	RuleSignInAddress = "core.signin.address"
	// RuleSignUpAddress limits sign-ups per client address and method, as
	// RuleSignInAddress does.
	RuleSignUpAddress = "core.signup.address"
	// RuleSessionTokenAddress limits session token issues per client
	// address. A client asks again every few minutes, and a page with
	// several tabs asks once per tab, so the limit is higher than sign-in's.
	RuleSessionTokenAddress = "core.session_token.address"
)

// CoreDeclareRateLimitRules declares the limits core applies without being
// asked: ten attempts a minute per client address and method on sign-in,
// the same on sign-up, and thirty session token issues a minute per client
// address. Sign-in and sign-up count separately.
//
// The limits are per address and not per account. On sign-in that slows one
// client guessing passwords and does not let anyone lock a user out by
// failing on purpose. On sign-up it bounds how fast one client can create
// accounts and make the server hash passwords.
func CoreDeclareRateLimitRules(ic *core.PluginInitContext) error {
	perMinute := func(max int64) core.Limit { return core.Limit{Max: max, Window: time.Minute} }
	for _, rule := range []core.HookRateLimitRule{
		{Name: RuleSignInAddress, Point: hooks.HookSignInBefore, KeyFunc: core.KeyByClientIP(hooks.HookValueMethod), Limit: perMinute(10)},
		{Name: RuleSignUpAddress, Point: hooks.HookSignUpBefore, KeyFunc: core.KeyByClientIP(hooks.HookValueMethod), Limit: perMinute(10)},
		{Name: RuleSessionTokenAddress, Point: hooks.HookSessionTokenBeforeIssue, KeyFunc: core.KeyByClientIP(), Limit: perMinute(30)},
	} {
		if err := ic.RateLimits.DeclareHookRateLimitRule(rule); err != nil {
			return err
		}
	}
	return nil
}

// checkTokenConfig checks the token config (cfg) against the declared kinds
// (catalog). It returns a configuration error for a kind that is not
// declared, such as a mistyped one, whose lifetime would change nothing. It
// also returns one for a negative lifetime, which the token manager would
// take as no expiry.
func checkTokenConfig(catalog core.TokenCatalog, cfg core.TokenConfig) error {
	for _, kind := range slices.Sorted(maps.Keys(cfg.TTLOverrides)) {
		if _, declared := catalog.Lookup(kind); !declared {
			return errs.NewConfigurationError("Boot", fmt.Sprintf("TokenConfig.TTLOverrides names the kind %q, which no plugin in use declares", kind), nil)
		}
		if ttl := cfg.TTLOverrides[kind]; ttl < 0 {
			return errs.NewConfigurationError("Boot", fmt.Sprintf("TokenConfig.TTLOverrides[%q] is negative: %s", kind, ttl), nil)
		}
	}
	return nil
}
