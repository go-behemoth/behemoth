# The service: configuration

This page holds the decisions about the configuration file, its overrides, and the checks of a start. [`service.md`](service.md) explains how the file becomes a running service, and [`../../api/service.md`](../../api/service.md) lists the keys.

## `-config` reads `/etc/behemoth/config.yaml` by default

**Context:** Every command but `secret generate` reads the file. A container runs a command without a flag unless its spec adds one.

**Options considered:**

- *No default.* A Job or a Deployment that leaves the flag out would fail with an error about the flag.
- *`config.yaml` in the working directory.* The path would depend on the base image in a container, and on where the command runs in a terminal.
- *A path under `/etc`, as other daemons use.* The examples mount the file there, and a command needs no flag.

**Decision:** `/etc/behemoth/config.yaml`. The Compose and Kubernetes examples and `tests/image` mount the file at that path.

## No address guard on the file's URLs

**Context:** ADR-0003 named URLs from a configuration file as the time to build a guard that refuses private addresses, and the service reads its `mail`, `sms`, OAuth, and key set URLs from its file.

**Decision:** no guard. The person who writes the file runs the service, and a receiver of the `mail` posts is often at a private address in the same cluster. [`../http/outbound.md`](../http/outbound.md) has the options and the reasoning, under *No address guard for the URLs of a configuration file*.

## The service purges by default

**Context:** In the library, `PurgeConfig.Interval` is 0 by default, so nothing is purged: an application can run `Store.Purge` from a schedule of its own.

**Decision:** one hour. The service has no application beside it to run the purge. It is the only default that differs from the library's, and `defaultConfig` is the place for such a difference.

## The prefix of the overrides ends in two underscores

**Context:** Kubernetes sets variables such as `BEHEMOTH_PORT` and `BEHEMOTH_SERVICE_HOST` in each pod beside a Service named `behemoth`.

**Decision:** `BEHEMOTH_CONFIG__`. With the prefix `BEHEMOTH_`, those variables would be read as keys, and the service would refuse to start because of the name of a Kubernetes object. Keys contain single underscores, so two separate the parts of a path.

## An override can't turn a plugin on by its option

**Context:** A plugin runs when it has a section. A variable for an option of a plugin could create the section.

**Decision:** the variable is refused when the plugin has no section. Otherwise a variable left behind would keep a plugin running, with its routes, after its section was removed from the file. `BEHEMOTH_CONFIG__PLUGINS__TWOFACTOR=` says openly that it turns the plugin on, and works.

## The check of a start is `Boot` itself

**Context:** `config validate -database` tells whether the service can start. `Boot` records the versions of the master secret it holds, and refuses a later start that lacks one.

**Options considered:**

- *The checks alone, called from the service.* They would be a second list beside `Boot`'s, and a check added to `Boot` could be missing from it.
- *A normal `Boot`, closed at once.* A secret that was only validated would be recorded, and the service in production would refuse to start without it.
- *An option of `Boot` that leaves out its effects.* One more field in `BootConfig`.

**Decision:** the option, `BootConfig.CheckOnly`. It also starts no secret watch, no purges, and no background work of a plugin. A plugin's `Init` still runs. The first-party plugins write nothing there, and a plugin of a custom build has to keep to that for the check to change nothing.

## The file can list questions to leave

**Context:** A migration that can lose data stops and asks. An answer is a flag of one run, and a job that a platform starts has the same arguments every time.

**Options considered:**

- *Flags only.* Somebody who wants to keep a longer column has to pass the answer on every run.
- *Answers in the file.* An answer such as `Apply alter` would outlast the change it was written for, and could shorten the column again at a later upgrade.
- *A list of questions to leave.* It can't lose data.

**Decision:** the list, as `migration.leave`. An ID also settles a later change to the same column, so each run prints the columns that were left. `generate_only` keeps its answers in the folder's `draft.json`, and refuses the key.

## A key-value storage that is down stops the start

**Context:** with a `key_value` section, the rate-limit counters and the copies of the sessions are in Redis. Under the default settings, the service refuses a request that a rate limit covers while Redis is down.

**Decision:** `start` fails when the storage doesn't answer, as it does for the database, chosen by the user on 2026-12-22. A service without its counters refuses every sign-in, and a wrong URL then shows at the first start. `migrate` and `generate` don't open the storage, so their job needs no secret for it.
