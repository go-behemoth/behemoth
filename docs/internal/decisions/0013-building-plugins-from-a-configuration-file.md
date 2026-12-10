# 0013. Build plugins from a configuration file through factories

- **Status:** Accepted
- **Date:** 2026-12-08
- **Affects:** a new package `config`, `core` (a new `PluginFactory` and `FactoryInput`, tags on `Limit`), `engine` (a new `BuildPlugins`), and every first-party plugin (tags on its options, a `Validate` method on them, and a new `Factory`)

## Context and problem

A standalone service is planned: behemoth configured by a YAML or TOML file, with no application code in the process (see [`service_ready_components.md`](../guidelines/service_ready_components.md)). The file names the plugins and sets their options, and the service's `main` turns it into the calls to `Prepare` and `Boot` that an application writes by hand. The plugins can't be built that way today:

- Each plugin is built with `New(Options)` in the application's code. Nothing maps a name in a file to a plugin.
- No options struct has tags, so a decoder would use Go's field names as keys.
- Durations are `time.Duration`. `encoding/json` reads a number of nanoseconds into one, and refuses `"15m"`.
- Five fields can't come from a file:
  - `emailpassword.Options.ValidatePassword` and `ValidateEmail`: functions
  - `oauth.Options.CustomProviders`: an interface
  - `oauth.Options.HTTPClient`: an `*http.Client`
  - `oauth.ProviderConfig.ClientSecret`: a `crypto.SecretSource`
- `username.New` and `phonenumber.New` also take the application's `*emailpassword.Plugin`.
- `New` never fails. Each plugin checks its options in `Init`, which runs during `Boot`, and `Boot` needs a database. A tool that checks a file without a database can't reach those checks.

Plugins also come from outside the root module. A first-party plugin that brings a dependency gets a separate module, as the router adapters do, and applications write their own plugins. Go links statically, so a binary runs only the plugins compiled into it.

## Decision drivers

In priority order:

1. An option set in a file means what it means in code: the same default, and the same checks at `Boot`.
2. A mistake in the file fails at start, and can be found without a database.
3. A library application's code doesn't change.
4. A plugin from another module is configured the same way, with nothing to register and no change to behemoth.
5. The root module gains no dependency.

## Options considered

### How a key is named

- *Go's field names,* such as `LinkURL`. They need no tags. The keys then follow Go's capitalization, and renaming a field renames a key.
- *A `json` tag.* Go developers know it. In this codebase, though, a `json` tag marks JSON sent over HTTP, and `encoding/json` would still refuse `"15m"`, so the tag would suggest a compatibility that isn't there.
- *A `config` tag,* in snake case like the HTTP body keys. A plugin's author has one more tag to learn.

### Who decodes

- *`encoding/json`, after the service converts the document to JSON.* Durations would need a type defined by behemoth in place of `time.Duration`, which breaks every application that sets a TTL to `15 * time.Minute`. Fails driver 3.
- *`mapstructure`, in a separate module.* It's widely used, and has a hook for durations. The service module would then own the decoding rules, and a library application that reads its own file would pick its own decoder and rules.
- *A decoder in a new root package, `config`.* Behemoth maintains it. It only has to handle the few kinds of value that options use, it needs no dependency, and its errors can name the key.

### The function options

- *Data forms now:* lists of email domains for `ValidateEmail`, and a breached-password check for `ValidatePassword`. The check calls a service over the network, so it needs a timeout and a decision on what happens when the service fails.
- *Code-only for now.* A custom build sets them through the factory, and a file can't.

### The dependency between plugins

- *A plugin lookup in `AuthContext`,* used at `Init`. `New` would take only options. `AuthContext` holds the services that every plugin shares. A lookup there would let any plugin reach any other, and `New`'s signature would no longer show the dependency.
- *The factory resolves it by name.* The factory lists the plugins it needs, they're built before it, and it passes the built plugin to `New`.

### Where the options are checked

- *In `Init`, as today.* Nothing changes. Finding a mistake in a file then needs `Boot`, and `Boot` needs a database. Fails driver 2.
- *In `New`, which would return an error.* Every application that calls `New` breaks. Fails driver 3.
- *In an `Options.Validate` method that `Init` and the factory both call.* Each options struct gains an exported method, and each plugin's checks are split between `Validate` and `Init`.

### How the service learns its plugins

- *Each plugin registers a factory from `init()`,* through a blank import. A registry in a package variable is shared by every application in the process, parallel tests included. [`request_routing.md`](../http/request_routing.md) rejects it for the router adapters.
- *Plugins loaded at runtime,* with Go's `plugin` package or as separate processes. The `plugin` package loads only a plugin built with the binary's exact toolchain and dependency versions, and runs only on Linux, macOS and FreeBSD. A separate process can't join the transaction a data hook writes in.
- *A list of factories that `main` builds.* A plugin that the official image doesn't ship then needs a custom build, whose list has one more entry.

## Decision

Chosen - one option for each question above:

- how a key is named: a `config` tag, in snake case
- who decodes: a decoder in a new root package, `config`
- the function options: code-only for now
- the dependency between plugins: the factory resolves it by name
- where the options are checked: an `Options.Validate` method, for the checks that need no `AuthContext`
- how the service learns its plugins: a list of factories that `main` builds

```go
// PluginFactory builds a plugin from its section of a configuration file.
type PluginFactory struct {
	Name  string   // the plugin's name, and the key of its section
	Needs []string // the plugins Build gets through FactoryInput.Plugin
	Build func(in FactoryInput) (Plugin, error)
}

// FactoryInput is what Build gets from the composition root.
type FactoryInput struct {
	Decode func(options any) error  // fills options from the plugin's section
	Plugin func(name string) Plugin // a plugin of Needs, built before this one
}
```

- Every exported field of a first-party options struct has a `config` tag. `config:"-"` marks the four fields that only code sets: `ValidatePassword`, `ValidateEmail`, `CustomProviders` and `HTTPClient`.
- `config.Decode` fills a struct from the `map[string]any` that a YAML, TOML or JSON library produces:
  - An unknown key fails.
  - A duration is text in Go's syntax, such as `15m` or `72h`. A number fails, since its unit would be a guess.
  - An integer field takes any whole number, and fails on a fraction or an overflow.
  - A missing key or a null leaves the zero value, so the option keeps its default.
  - A type that implements `encoding.TextUnmarshaler` decodes from a string.
  - An interface field, such as a `crypto.SecretSource`, decodes through a function the caller passes. Without one, setting its key fails.
  - An error names the key's path, such as `magiclink.ttl`.
- A `core.Limit` is written `{max: 3, window: 1h}`.
- `config.Keys` lists the keys of an options struct, and fails on an exported field without a tag. Each plugin's tests compare the list with a saved copy, so a renamed key shows up in review.
- Each plugin exports `Factory(adjust ...func(*Options)) core.PluginFactory`. Its `Build` decodes the options, applies `adjust`, calls `Validate`, and calls `New`. A custom build sets the code-only fields through `adjust`.
- Each first-party options struct has a `Validate() error` method for the checks that need neither the `AuthContext` nor I/O: required fields, ranges, URLs, and options that contradict each other. It reads a zero value as its default, as `New` does. Two callers run it:
  - `Init` calls it first, so a library application gets the same errors at `Boot` as before.
  - `Build` calls it, so `BuildPlugins` reports a mistake in a plugin's options without a database.

  The checks that need the `AuthContext` stay in `Init`, such as whether a mail sender is set, and so do the checks that load something, such as reading an OAuth client secret.
- `engine.BuildPlugins` takes the factories, the file's plugin sections by name, and the decoder's options. It builds a plugin for each section, even an empty one, after the plugins its `Needs` names. It fails on:
  - two factories with one name
  - a section that no factory builds. The error names the plugins the binary has.
  - a plugin that needs a plugin the file doesn't name
- `ProviderConfig.ClientSecret` has the key `client_secret`, and decodes through a function the composition root passes. The secret source that reads files and the environment, planned next, supplies that function.
- The errors of `Validate` and `Init` keep naming Go fields, such as `Options.Providers[0].ClientID`. Each plugin's API page gives the file key next to the field.
- The options that set a rule's limit, such as `magiclink.Options.RequestLimit`, stay. An entry in `RateLimitConfig.Rules` still overrides them.

## Rationale

The `config` tag keeps the file's keys separate from the HTTP contract. A `json` tag would suggest that `encoding/json` can decode the options, and it can't decode a duration written as `15m`. Snake case matches the body keys a client already sees. Go's field names would tie the keys to Go's capitalization, and a renamed field would break deployed files.

The decoder meets drivers 2 and 5: it runs before `Boot`, and needs no dependency. Options use few kinds of value, so it stays small, and its errors can name the key. Converting to JSON would need a duration type defined by behemoth, which fails driver 3. `mapstructure` would work, but the decoding rules would belong to the service, and a library application that reads its own file would follow different ones.

The function options stay code-only because each useful data form is a feature that needs a design. The breached-password check calls a service, so it needs the decision that [ADR-0012](0012-failing-closed-when-a-rate-limit-count-fails.md) made for the rate limits: what happens when the service fails. The domain lists are small, and wait for an application that asks for them.

Resolving the dependency in the factory keeps `New(passwords, opts)` as it is (driver 3), with the dependency in its signature. A lookup in `AuthContext`, which every plugin shares, would make any plugin reachable from any other.

`Validate` meets driver 2 and leaves `New` as it is. A `New` that returned an error would break every application, which driver 3 rules out. Because `Init` calls `Validate`, each check exists once, and a file can't be checked differently from code (driver 1).

`Build` takes one struct, so that a field can be added later without breaking a plugin from another module that wrote a `Build` (driver 4). The decoding rules come with `FactoryInput.Decode`, so such a plugin only tags its options and writes a `Factory`.

A list in `main` meets driver 4 without global state. Runtime loading would spare an operator a build, but the `plugin` package needs a matching build anyway, and a separate process can't take part in a data hook's transaction.

## Consequences

- **Gains:**
  - The service can build every first-party plugin from its file, and an operator who runs only these writes no Go.
  - A wrong key, type or duration fails at start, with the key's path.
  - A mistake in a plugin's options shows at `BuildPlugins`, before `Boot`, so a check of the file needs no database.
  - A plugin from another module needs only tags and a `Factory`.
  - A library application keeps calling `New`, and sees no change.
- **Accepted Costs and Risks:**
  - The file keys become a contract with operators, like the HTTP body keys, and renaming one breaks deployments. apidiff doesn't see tags, so the saved key lists are what catch a rename.
  - Behemoth maintains a decoder.
  - Each first-party options struct has one more exported method, and each plugin's checks are split between `Validate` and `Init`.
  - A file can't set `ValidatePassword` or `ValidateEmail`. An operator who needs them makes a custom build.
  - Until the secret source that reads files and the environment exists, a file can't configure Google or GitHub, since both need a client secret. OIDC public clients work.
  - The errors of `Validate` and `Init` name Go fields, so an operator maps them to file keys through the API pages.
  - Seven rules can have their limit set in two places: the plugin's option, and the rule's entry in `RateLimitConfig.Rules`, which wins.
  - A plugin the official image doesn't include needs a custom build: a `main` that adds its factory to the list.
- **Follow-up work:**
  - Data forms for `ValidateEmail`, as domain lists, and for `ValidatePassword`, as a breached-password check.
  - The decoding function for secrets, with the secret source that reads files and the environment.
  - The service module: the file's format, the list of first-party factories, and a `main` that takes the list, so that a custom build adds a plugin in a few lines.
  - A tool that writes a custom build from a list of module paths, once third-party plugins exist.

## Invariants

- Every exported field of an options struct has a `config` tag, `-` included. Without one, `config.Keys` fails, and so do the plugin's tests.
- `config.Decode` leaves a field whose key is missing at its zero value, like code that doesn't set it, and `New` fills in the default. A default applied by the decoder would make a file and code disagree.
- `Init` calls `Options.Validate`, so a library application and a file get the same checks. `Validate` needs no `AuthContext` and does no I/O, so it can run before anything starts.
- Nothing registers a factory from `init()`. A registry in a package variable would be shared by every application in the process.
- A released file key doesn't change. A rename breaks every deployment whose file uses the key.

## Revisit when

- An option needs a type the decoder can't express.
- The service's file format can't carry a plugin's section as a map.
- Operators need Google or GitHub from a file before the secret source exists.
- Third-party plugins appear. Build the tool that writes a custom build then.
- A factory needs more from the composition root. Add a field to `FactoryInput` then.

## References

- `core/plugins.go`: `Plugin`, `PluginMeta`
- `engine/init.go`: `Prepare`, `DetectPluginNameConflicts`, the order of plugins by `PluginMeta.Dependencies`
- `plugins/*`: each plugin's `Options`, `New`, and `Init`, whose checks that need no `AuthContext` move to `Validate`
- [`../guidelines/service_ready_components.md`](../guidelines/service_ready_components.md): an option is data, the zero value is the default, a wrong value fails at start, and state lives on a value
- [`../http/request_routing.md`](../http/request_routing.md): why the router adapters don't register themselves
- [ADR-0012](0012-failing-closed-when-a-rate-limit-count-fails.md): `RateLimitConfig.Rules`
