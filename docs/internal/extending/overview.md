# Add a part to Behemoth

These pages explain how to add a database, a router, a plugin, or another part to this repository. Each page names the interface to implement, the existing code to read as a model, the tests to run, and the lists that have to name the new part.

An application can implement the same interfaces in its own code. The steps about this repository's modules, tests, and lists don't apply to it.

## Choose the page

| To add | Read | Model |
| --- | --- | --- |
| A database, or another library for one of today's databases | [`database.md`](database.md) | `storage/adapters/postgres` |
| Migrations for a database | [`migration_driver.md`](migration_driver.md) | `storage/adapters/postgres` |
| A key-value storage | [`key_value_storage.md`](key_value_storage.md) | `storage/adapters/redis` |
| A router | [`router.md`](router.md) | `plugins/adapters/chi` |
| A plugin | [`plugin.md`](plugin.md) | `plugins/magiclink` |
| A telemetry backend, a secret source, a key source, an OAuth provider, or a message sender | [`other_parts.md`](other_parts.md) | named there |
| A core table, a hook point, a rate-limit rule, a permission, or a token kind | [`other_parts.md`](other_parts.md) | named there |
| A gateway for the scenario tests | [Add a component](../testing/scenario_tests.md#add-a-component) | `tests/lab/gateway.go` |

## Before you start

Read the guideline that fits the part:

- [`http_contract.md`](../guidelines/http_contract.md), when the part has a route, an error code, or a response header
- [`transport_neutral_flows.md`](../guidelines/transport_neutral_flows.md), when it has a flow or a hook handler
- [`service_ready_components.md`](../guidelines/service_ready_components.md), when it has options, background work, or a table

Record a design decision that affects more than one package in an ADR. [`decisions/README.md`](../decisions/README.md) says when to write one.

## Add a Go module

An adapter that needs a third-party library is a module of its own, so that an application downloads only the libraries it uses. Put it in `storage/adapters/`, `plugins/adapters/`, or `telemetry/adapters/`. The release script, the vulnerability check, Dependabot, and the CI job that tests each module find the modules in these folders without a change.

1. Create the module's `go.mod`. Copy the versions from a neighboring module:

   ```text
   module github.com/go-behemoth/behemoth/storage/adapters/NAME

   go 1.26.0

   require github.com/go-behemoth/behemoth v0.2.0

   replace github.com/go-behemoth/behemoth => ../../../
   ```

   `NAME` is the folder's name.
2. Add the module to `tests/go.mod`, with a `require` line and a `replace` line.
3. Add a line to `scripts/coverage_targets.txt`: 90 for a router adapter, 80 for a storage or telemetry adapter. Only the coverage job of CI notices a missing line.
4. Add the folder to `service/Dockerfile.dockerignore`, unless `behemothd` imports the module.

When `behemothd` imports the module, these files need it too:

- `service/go.mod`, `examples/custom-service/go.mod`, and `tests/go.mod`: a `replace` line
- `service/Dockerfile`: a `COPY` line for the module's `go.mod` and `go.sum`

A module in any other folder stops `scripts/release.sh` until `PUBLISHED_GLOBS` or `UNPUBLISHED_GLOBS` in the script covers it. `.github/dependabot.yml` needs the folder too.

## Add a package

`TestPackageLayout` in `layout_test.go` checks which packages may import which. A package in `plugins/`, `storage/adapters/`, or `telemetry/` is covered by a pattern there. Any other new package needs a row in `layoutRows` and in [`package_layout.md`](../plans/package_layout.md). An import within a row, such as one plugin that imports another, needs an entry in `sameRow`.

Every published package needs a line in `scripts/coverage_targets.txt`. The comment at the top of that file says which packages have 90.

## Update the docs

Change these in the same commit as the code:

- `docs/api/`: a page for a plugin, or a row or section in the page that covers the part, such as `routers.md`
- `docs/internal/`: a page that explains the design and its limits
- `README.md`: the tables of the supported parts and of the guides
- `CHANGELOG.md`: an entry under "Unreleased"

[`docs_style_guide.md`](../../docs_style_guide.md) has the writing rules.

## Check the change

Run these commands from the repository's root:

```sh
go test ./...                       # the root module, with the check of the imports
(cd MODULE_DIR && go test ./...)    # the new module
(cd service && go test ./...)       # when behemothd offers the part
(cd tests && go test ./... -short)  # everything that needs no container
```

`MODULE_DIR` is the folder of the new module. Without `-short`, the last command also starts the databases in containers. To run one package against one database, see [`testing.md`](../testing/testing.md).

The scenario tests run the whole system on the parts you choose. After the new part is on their list, run them on it:

```sh
cd tests
go test ./lab -db sql/postgres -router chi -kv redis
```
