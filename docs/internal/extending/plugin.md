# Add a plugin

A plugin adds a feature: flows that Go code can call, the routes that lead to them, and what they need, such as tables, hook points, and rate limits. This page builds a small plugin that lets a signed-in user choose a nickname. Read `plugins/magiclink` for a complete one.

An application can keep a plugin in its own code. `examples/custom-service` has the smallest one, `emaildomains`.

## Choose the interfaces

Every plugin implements `core.Plugin`. The other interfaces are optional, and `engine` finds them with a type assertion:

| Interface | Methods | For |
| --- | --- | --- |
| `core.Plugin` | `Meta`, `Version`, `Declare`, `Register`, `Init` | every plugin |
| `httpapi.Plugin` | `Routes`, `Middlewares` | a plugin with routes |
| `httpapi.RouteRulesPlugin` | `RouteRateLimitRules` | limits on its routes |
| `core.BackgroundPlugin` | `RunBackground` | work that runs until the process stops |
| `core.SealedValuesPlugin` | `SealPurposes`, `Reseal` | values that the plugin encrypts |
| `core.HashedValuesPlugin` | `CountHashed`, `DropHashed` | values that the plugin hashes with the master secret |

`docs/api/plugin-background-work.md` and `docs/api/plugin-secrets.md` explain the last three.

`Prepare` calls `Declare`. `Boot` then calls `Register`, `Init`, and `Routes`, in this order. `Declare` runs without a database, because the `behemoth` command calls it to generate migrations.

## Write the plugin

A plugin has a folder in `plugins/` with two files: `NAME.go` and `factory.go`. `NAME` is the plugin's name.

### Set the options

Options are data, so that a configuration file can hold them. Each field has a `config` tag, and a field that only code can set has `config:"-"`. `Validate` checks what it can without a database:

```go
type Options struct {
	// MaxLength is the longest nickname, 30 characters by default.
	MaxLength int `config:"max_length"`
}

func (o Options) Validate() error {
	if o = o.withDefaults(); o.MaxLength < 1 || o.MaxLength > 64 {
		return errs.NewConfigurationError("nickname.Options.Validate",
			fmt.Sprintf("Options.MaxLength is %d: the column holds 1 to 64 characters", o.MaxLength), nil)
	}
	return nil
}
```

`New` takes the options and returns the plugin. It can't return an error, so `Init` calls `Validate` too.

### Declare what the plugin adds

`Declare` gets a catalog for each kind of thing. This plugin adds a column to `users`, a permission, three hook points, and a rate limit:

```go
var Column = schema.Field[string]{Table: models.UserTable, Name: "nickname"}

func (p *Plugin) Declare(ic *core.PluginInitContext) error {
	if err := ic.Schemas.ExtendColumn(Column.Contribution(schema.Column{
		Type: schema.ColTypeString, Length: 64, Nullable: true, Public: true,
	})); err != nil {
		return err
	}
	if err := ic.Permissions.Declare(core.PermissionDef{
		Name: PermissionSet, Kind: core.PermissionSelf, Description: "Choose your nickname",
	}); err != nil {
		return err
	}
	for _, def := range []core.HookPointDef{
		{Point: HookSetBefore, Phase: core.BeforeHookPhase},
		{Point: HookSetAfter, Phase: core.AfterHookPhase, Audit: &core.AuditSpec{}},
		{Point: HookSetFailed, Phase: core.FailedHookPhase},
	} {
		if err := ic.Hooks.Declare(def); err != nil {
			return err
		}
	}
	return ic.RateLimits.DeclareHookRateLimitRule(core.HookRateLimitRule{
		Name: RuleSet, Point: HookSetBefore,
		KeyFunc: core.KeyByValues(hooks.HookValueUserID), Limit: core.Limit{Max: 10, Window: time.Hour},
	})
}
```

A table of the plugin's own goes through `ic.Schemas.Declare`, and a token kind through `ic.Tokens.Declare`. The names follow these conventions:

- hook points: `auth.<flow>.before<Verb>`, `after<Verb>`, and `<verb>Failed`
- permissions: `<what it is about>:<verb>`, such as `email:change`, and `user:<verb>` for an admin operation
- rate-limit rules: `<plugin>.<flow>.<what it counts by>`, such as `magiclink.request.email`

Renaming a hook point later breaks every handler on it. See [Names](<../hooks/2. Hook Taxonomy.md#names>).

### Register hook handlers

`Register` adds the plugin's handlers to hook points of core or of another plugin. This plugin has none and returns nil.

### Keep the `AuthContext`

`Init` gets the services in a `core.AuthContext`. Store it, and wrap each flow with its hook points:

```go
func (p *Plugin) Init(ac *core.AuthContext) error {
	if err := p.opts.Validate(); err != nil {
		return err
	}
	p.ac = ac
	p.set = core.WithLifecycle(ac.Dispatcher, HookSetBefore, HookSetAfter, HookSetFailed, p.setBody)
	return nil
}
```

`Init` must not write to the database or start a goroutine: `behemothd config validate -database` calls it too, and is meant to change nothing.

### Write the flow

A flow is a method that takes a context and a request, and holds every rule. It checks the caller, then runs the body between the hook points:

```go
func (p *Plugin) Set(ctx context.Context, req SetRequest) (*models.User, error) {
	if p.ac == nil {
		return nil, errs.NewConfigurationError("nickname.Set", "the plugin is not initialized; pass it to Prepare and Boot first", nil)
	}
	userID, err := p.ac.Access.RequireUser(ctx, PermissionSet)
	if err != nil {
		return nil, err
	}
	hctx := &core.HookContext{Ctx: ctx, Auth: p.ac, Values: core.NestedHookValues(ctx)}
	hctx.Values[hooks.HookValueUserID] = userID
	return p.set(hctx, req)
}

func (p *Plugin) setBody(hctx *core.HookContext, req SetRequest) (*models.User, error) {
	name := strings.TrimSpace(req.Nickname)
	if name == "" || len([]rune(name)) > p.opts.MaxLength {
		return nil, errs.NewInvalidInputError("nickname.Set", Column.Name,
			fmt.Sprintf("nickname must have 1 to %d characters", p.opts.MaxLength), nil)
	}
	changes, err := Column.Update(name)
	if err != nil {
		return nil, err
	}
	userID, _ := hctx.Values[hooks.HookValueUserID].(string)
	return hctx.Auth.Store.UpdateUser(hctx.Ctx, userID, changes)
}
```

`Access` also has `RequireFreshUser`, for a change that needs a recent sign-in, and `RequireAdmin`.

### Add the route

A handler decodes the request, calls one flow, and encodes the result. `Public.Of` leaves out every column that isn't declared public:

```go
func (p *Plugin) Routes() []httpapi.Route {
	return []httpapi.Route{{Method: http.MethodPost, Path: PathSet, Handler: p.handleSet}}
}

func (p *Plugin) handleSet(rctx *httpapi.RequestContext) error {
	var req SetRequest
	if err := json.NewDecoder(rctx.Request.Body).Decode(&req); err != nil {
		return errs.NewValidationError("nickname.Set", "request", err)
	}
	user, err := p.Set(rctx.Ctx, req)
	if err != nil {
		return err
	}
	view, err := rctx.Auth.Public.Of(user)
	if err != nil {
		return err
	}
	return rctx.Response.JSON(http.StatusOK, behemoth.M{"user": view})
}
```

A route that signs a user in answers with `httpapi.WriteSignIn`, which also sets the cookie. An error that a flow returns becomes a response through the error mapper, so a handler doesn't write one.

### Export a factory

`factory.go` has a `Factory` function, which returns the `core.PluginFactory` that builds the plugin from a configuration file. Copy the one in `plugins/magiclink`. A plugin that needs another plugin names it in `Needs`, as the username plugin does, and in `Meta().Dependencies`. [Write a factory for your own plugin](../../api/configuration-files.md#write-a-factory-for-your-own-plugin) describes the fields.

### Import only the contracts

A plugin doesn't import `auth`, `dispatch`, `ratelimit`, or `messaging`. It reaches them through the interfaces on the `AuthContext`, and `TestPackageLayout` fails on an import. A plugin that imports another plugin needs an entry in `sameRow`.

## Test the plugin

In the plugin's folder, copy these tests from `plugins/magiclink`:

- `factory_test.go`: the factory builds the plugin and refuses wrong options
- `options_keys_test.go`: the keys of the configuration file
- `options_validate_test.go`: each option that `Validate` refuses

Test the flows and the routes in `tests/plugins/NAME_test.go`, on a real SQLite database. Prepare the plugin with `engine.Prepare`, create its tables with `testutils.MigrateApp`, and start it with `testutils.Boot`. To call a flow without a request, put a caller on the context:

```go
ctx := identity.WithCaller(context.Background(), identity.System("test").For(userID))
```

## Register the plugin

Two lists fail a check until they name the plugin:

- `Plugins` in `service/builtin.go`, with a section in `service/builtin_test.go`. `TestBuiltinHasEveryPluginOfTheRepository` compares it with the folders in `plugins/`.
- `scripts/coverage_targets.txt`, with 90. The coverage job of CI checks it.

The shared tests have lists of their own. Nothing fails when the plugin is missing from one of these, and the test then doesn't cover it:

| List | What it tests |
| --- | --- |
| `newPlugins` in `tests/plugins/plugin_contract_test.go` | the plugin returns the error of a failed declaration, and its flows refuse to run before `Boot` |
| `bootFaultApp` in `tests/plugins/faults_test.go` | the flows return an error when the database or a hook handler fails |
| `factories` and the file in `tests/engine/build_plugins_test.go` | the plugin is built from a file together with the others. The names in the expected error change too |
| the plugins in `TestNoEventHoldsACredential`, in `tests/plugins/webhook_events_test.go` | no webhook event carries a secret |
| `newPlugins` in `tests/lab/system.go`, with the calls in `flows.go` and a part in `TestFlows` | the plugin works on every database, router, and gateway |

A plugin with hook points also changes the webhooks plugin:

1. Add the prefix of its points to `pointOwners` in `plugins/webhooks/webhooks.go`. An error about a missing point then names the plugin that declares it.
2. Add each after point to `eventResults` in `tests/plugins/webhook_events_test.go`.
3. Add an after point that runs inside a transaction to `committedPoints`.

[Change the plugin](../plugins/webhooks.md#change-the-plugin) explains these lists.

## Write the docs

A new plugin has two pages of its own, and appears in these others:

- `docs/api/NAME.md`: the setup, the options, the routes and their errors, the hook points, and the limits
- `docs/internal/plugins/NAME.md`: how the plugin works, and why
- `docs/api/configuration-files.md` and `docs/api/service.md`: the options that a file can't set, if there are any
- `docs/api/hooks.md` and `docs/api/telemetry.md`: the hook points, and the audit events
- `README.md` and `CHANGELOG.md`
