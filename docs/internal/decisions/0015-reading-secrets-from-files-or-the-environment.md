# 0015. Read secrets from mounted files or the environment

- **Status:** Accepted
- **Date:** 2026-12-12
- **Affects:** `secretsource` (new), `crypto` (`PollingWatcher`, the doc of `StaticSecretSource`), `plugins/oauth` (its `client_secret` key, through `config.With`), `cli` (`behemoth secret generate`), and `examples/init`

## Context and problem

Behemoth derives every symmetric key from one master secret per version, which it gets from a `crypto.SecretSource` (`crypto.Config.Secrets`). The only source is `StaticSecretSource`, a map that the composition root fills itself: `examples/init` reads `BEHEMOTH_SECRET` and wraps it. An OAuth client secret is a `SecretSource` too, built the same way. The OAuth plugin loads it for every request to a token or revocation endpoint (`currentSecret` in `plugins/oauth/protocol.go`).

A standalone service has no application code to build either one. Its platform delivers secrets in two forms:

- Files. Kubernetes mounts each key of a Secret as a file in a directory, and Docker mounts each secret as a file at a path the service names.
- Environment variables, which every platform can set.

The key manager already enforces what a rotation must keep (`crypto/key_manager.go`):

- Every load names a current version among its versions, and each version is hex of at least 32 bytes.
- A version's secret never changes. An update that gives a version another secret is refused whole.
- An update only adds versions. A version leaves at a restart without it, or through `RemoveVersion`.

A rotation reaches a running process only through a `WatchableSecretSource`. `PollingWatcher` makes any source one by loading it every interval. Today it skips a failed load and logs nothing.

The platforms add four constraints:

- Kubernetes updates a mounted Secret in place, so a process can pick up a rotation without a restart. Each key's file is a link into `..data`, itself a link that the kubelet points at a new directory in one step. A process that reads several files can still read some before the swap and some after it.
- The update reaches each pod within the kubelet's sync period, a minute by default, plus a cache delay. Replicas see a change at different times.
- Kubernetes mounts a Secret's files with mode `0644` unless the volume sets `defaultMode`, so every user in the container can read them.
- A process's environment can't change while it runs. Child processes inherit it, and `/proc/<pid>/environ` and `docker inspect` show it.

The guideline *Core reads no environment, file, or flag* (`service_ready_components.md`) leaves environment variables to the composition root. A variable that a component reads on its own is a setting the file doesn't show and a test can't set per case.

[ADR-0013](0013-building-plugins-from-a-configuration-file.md) gave `oauth.ProviderConfig.ClientSecret` the key `client_secret`, decoded through a function the composition root passes with `config.With`, and left that function to this record. Until it exists, a file can't configure Google or GitHub.

This record leaves out two parts of the release plan's *Secret sources*:

- Retiring a version. Today it loses the two-factor enrollments and stored provider tokens sealed under that version. The fix gets a record of its own.
- Sources in AWS, Google Cloud, Azure, and Vault, and envelope encryption for a KMS that never hands out a key.

## Decision drivers

In priority order:

1. A source never puts any part of a secret in an error, a log line, or a panic.
2. A secret file that other users can read is refused.
3. A rotation needs no restart, and no replica signs with a version that another replica doesn't hold yet.
4. A load that overlaps an update of the files gives a state that is safe to apply, or an error that the next load clears.
5. The composition root or the configuration file names what a source reads, and a test can set it per case.
6. A load that fails shows in the logs.
7. Each platform's own way of delivering secrets works, without a sidecar or a script.

## Options considered

### Where the sources live

- *In `crypto`, next to `StaticSecretSource`.* `crypto` would read files and the environment. Today it only computes, and its tests need no file system.
- *In the service module.* A library application on Kubernetes would write its own source.
- *In a new package, `secretsource`,* in row 7 of the layout, next to `keysource`. `crypto` keeps the contracts, as it does for key sets.

### The directory's layout

- *One file per version, named by its number, and a file named `current`.* Each file holds one secret, which is how Kubernetes and Docker mount them. A load reads several files, so it can overlap an update.
- *One file that holds every version, in the environment format.* One read gives one state. Adding a version means rewriting the others, and a slip while doing so changes a version's secret, which the key manager refuses. With Docker, whose secrets can't be edited, each rotation is a new secret that holds all the versions.

### How the current version is chosen

- *The highest version.* There is no `current` file. A new version becomes current on each replica as soon as that replica sees it. The replicas that haven't seen it yet refuse what it signed, for up to the kubelet's delay plus the poll interval.
- *Named in a file or a variable of its own.* A rotation takes two changes: add the version, wait until every replica holds it, then make it current.

### A secret file that other users can read

- *Read it.* Kubernetes' default mode works. On a host shared with other users, they can read the secret too.
- *Refuse it, with a relaxed setting that allows it and a Warn line at every start.* An example that turns the setting on gets copied into production.
- *Refuse it, with no way around it.* The error names the file, its mode, and the fix. A platform that can't set a file's mode can't use the file sources.

### How a change is noticed

- *The composition root wraps the source in `PollingWatcher`.* A root that forgets it gets no rotation, and only the `secret_watch` field of the boot summary shows it.
- *The directory source implements `Watch`, and polls on its own.*
- *File system events (inotify).* A change is seen at once. The events need a dependency or code for each operating system. A watch on a file that Kubernetes replaces ends with the file, and some network file systems send no events.

### Reporting a failed load

- *As today: skip it.* A rotation that never arrives leaves no line.
- *Pass the error to `onUpdate`.* The contract of `WatchableSecretSource` changes a second time, and every source reports through the key manager.
- *Log it in the watcher, through a telemetry the watcher is given.* `NewPollingWatcher` gets a parameter.

### The environment format

- *One variable per version, such as `BEHEMOTH_SECRET_1`.* The source would list the environment to find them, and read variables nobody named.
- *Two variables that the composition root names.* One holds `1:<hex>,2:<hex>`, and the other the current version.

### `client_secret` in a file

- *A string that names a variable,* as in the example of `docs/api/configuration-files.md`. A reader can't tell a variable's name from a path, or from the secret itself pasted in, which would then sit in the file and in version control.
- *A map with one key, `file` or `env`.*

## Decision

Chosen - a new package, `secretsource`, with four sources and the `Decode` function for `client_secret`. The directory source polls on its own and refuses files that other users can read. The current version is always named, and `PollingWatcher` logs each failed load.

```go
package secretsource

// Dir reads versioned secrets from a directory: one file per version,
// named by its number, and a file named current. It implements
// crypto.WatchableSecretSource.
type Dir struct {
	Path      string
	Interval  time.Duration        // zero: 30 s
	Telemetry *telemetry.Telemetry // nil: the default
}

// Env reads versioned secrets from two variables the caller names.
type Env struct {
	Secrets string                      // the variable that holds "1:<hex>,2:<hex>"
	Current string                      // the variable that holds the current version
	Lookup  func(string) (string, bool) // nil: os.LookupEnv
}

// File and Variable each hold one secret, as version 1: an OAuth client
// secret, or a master secret that is never rotated.
type File struct{ Path string }

type Variable struct {
	Name   string
	Lookup func(string) (string, bool) // nil: os.LookupEnv
}

// Decode builds a File from {file: <path>} or a Variable from
// {env: <name>}, for config.With.
func Decode(value any) (crypto.SecretSource, error)
```

Every source:

- Reads at each `Load`, and nothing before. A wrong setting, such as an empty path or name or a negative interval, is a configuration error from the first `Load`. `crypto.New` makes that load in `Boot`, and so does the OAuth plugin's `Init`, so the error stops the start.
- Refuses a missing file, an unset variable, and an empty value. Each error names the file or the variable, and the version when there is one. It never holds any part of a value.
- Removes one trailing `\n` or `\r\n` from a file's content, and trims nothing else.
- Leaves the checks of a master secret's encoding and length to the key manager, so those rules stay in one place.

A version is a positive integer in plain decimal, such as `3`, with no sign and no leading zero.

The directory source:

- Reads `current` first, then lists the directory and reads each version's file.
- Skips names that start with a dot, such as Kubernetes' `..data`. Any other name that is neither a version nor `current` is an error that names it.
- Refuses a file that holds a secret when its mode lets other users read it (`o+r`). It checks the file a link leads to, since Kubernetes mounts each key as a link. The error names the file and its mode, and asks for `0400`, or `0440` with a group the process belongs to. Windows has no such mode, and the check is skipped there.
- Implements `Watch` through a `PollingWatcher` with its `Interval` and `Telemetry`.

`File` applies the same check of the mode. `Env` and `Variable` can't be watched, because a process's environment doesn't change.

In `Env`, a comma separates the entries, and spaces around an entry are ignored. A duplicate version is an error. An entry without a version is named by its position, such as `BEHEMOTH_SECRETS: entry 2 has no version`.

`NewPollingWatcher(source, interval, tel)` takes a telemetry, nil meaning the default. Each failed load logs a Warn line with the error, as the key manager already logs a refused update at every poll.

`Decode` takes a map with exactly one key, `file` or `env`. It refuses a string, and a map with both keys, with neither, or with any other key. Its errors never quote a string from the file.

`behemoth secret generate` prints 32 random bytes as 64 hex characters: the content of a version's file, or the secret of an entry in `Env`.

## Rationale

`secretsource` keeps file and environment reads out of `crypto`, as [ADR-0003](0003-remote-jwt-verification-and-outbound-calls.md) kept network calls out of it with `keysource`. In the service module, every library application on Kubernetes would write the same code again.

One file per version matches what the platforms mount, which meets driver 7. A rotation adds a file and leaves the others alone, so it can't change a version's secret by mistake. With Docker, a rotation adds one secret.

Reading `current` before the versions meets driver 4. Each change in a rotation adds a version, or moves `current` to a version the files already hold. An update that lands between the reads can only add versions, so the load holds the current version it read, and the key manager accepts the state. The exception is an update that removes the old current version in the same change, which the rotation procedure never does. That load fails, and the next poll reads the new state whole.

A named current version meets driver 3. With the highest number as current, a replica that sees a new version first signs with it while the others still lack it, and they refuse its sessions and tokens for a minute or more. Staging the version first costs a second change and a wait.

Refusing files that other users can read meets driver 2. OpenSSH refuses a private key file with such a mode for the same reason. The fix is one line on every platform, and the error states it. A relaxed setting can be added later without breaking anyone, and removing one would break whoever set it.

A source that watches on its own means a composition root can't forget the watch. Polling reads a few small files each interval, works on every file system, and needs no dependency. An interval of 30 seconds keeps the wait in a rotation close to the kubelet's own delay.

Logging in the watcher meets driver 6, and leaves the contract of `WatchableSecretSource` as it is. One line per failed load matches what the key manager does for a refused update.

The environment sources read only the variables the composition root names, so the configuration shows each one. `Lookup` lets a test set them per case, as the guideline asks. Variables leak more easily than files, so the API guide presents them as the second choice.

A map for `client_secret` says what the value is. Its key names a place to read from, so the secret itself never goes in the file.

## Consequences

- **Gains:**
  - A service, or a library application, reads its master secret and client secrets from what Kubernetes and Docker mount, or from the environment, with no code of its own.
  - A directory picks up a rotation without a restart.
  - A file can configure Google and GitHub.
  - A load that fails shows in the logs.
- **Costs and risks:**
  - A Kubernetes Secret mounted with the default mode is refused, so every deployment sets `defaultMode`. Docker Compose mounts a file secret with the mode the file has on the host.
  - A platform that mounts secrets readable by everyone, with no setting for the mode, can't use `Dir` or `File`. `Env` and `Variable` still work there.
  - A process that doesn't own the file needs mode `0440` and a group it belongs to, such as the pod's `fsGroup` on Kubernetes.
  - The directory holds only the source's files. When the Kubernetes Secret holds other keys, its volume lists the source's keys under `items`.
  - A rotation takes two changes, with a wait between them as long as the slowest replica's delay.
  - A directory that stays broken logs a Warn line every interval until someone fixes it.
  - Rotating a secret in the environment takes two rollouts of every replica: one that adds the version, then one that makes it current.
  - Editing a version's file is easy. A running replica refuses the change, and logs it at every poll. A replica that starts afterward loads the new secret and disagrees with the others.
  - Removing a version's file removes the version at the next restart, with what was sealed under it, until the record on retiring a version is built.
  - `NewPollingWatcher` gets a parameter, which breaks its callers.
  - The OAuth plugin reads the client secret's file or variable at each token request.
- **Follow-up work:** in this order:
  1. The telemetry of `PollingWatcher` and its Warn line.
  2. `secretsource` with its four sources, listed in `layout_test.go` and the coverage targets. The tests cover the formats, the mode check, the order of the reads, and errors without values. One test rotates a file, and the key manager signs with the new secret and still verifies with the old one.
  3. `Decode`, and a `BuildPlugins` test that builds Google from a file.
  4. `behemoth secret generate`.
  5. Docs: a new `docs/api/secrets.md` (choosing a source, setting it up, and rotating step by step), `keys.md`, `configuration-files.md`, `oauth.md`, `service_ready_components.md`, `package_layout.md`, the doc of `StaticSecretSource`, and the CHANGELOG. `examples/init` uses `Env` and `Variable`.
  6. A record on retiring a version. Until it is built, the API guide says to keep every version.
  7. The master secret's source in the service's file, with step 4 of the standalone service. `Decode` can take those forms then.

## Invariants

- No error, log line, or panic from a source holds any part of a secret.
- Outside Windows, `Dir` and `File` never return the content of a file whose mode lets other users read it.
- Every source names its current version. A source that took the highest version would let a replica sign with a version the others lack.

## Revisit when

- A platform that users need can't set the mode of a secret file. Add the relaxed setting then.
- A rotation needs to land faster than polling allows.
- The Warn lines of a long failure crowd the logs. Then log the start and the end of a run of failures instead.
- The first KMS or secret manager module is built. Envelope encryption needs its own decision then.

## References

- `crypto/contracts.go`: `SecretSource` and `WatchableSecretSource`
- `crypto/key_manager.go`: `decodeAndValidate`, `applyUpdate`, and `RemoveVersion`
- `crypto/polling_watcher.go` and `crypto/secret_source.go`
- `plugins/oauth/protocol.go` (`currentSecret`) and `plugins/oauth/builtin.go` (`ProviderConfig.ClientSecret`)
- `config/config.go`: `With`
- [`../crypto/keys.md`](../crypto/keys.md): *Rotation*
- [ADR-0029](0029-refusing-weak-settings.md): *A version's secret never changes*
- [ADR-0003](0003-remote-jwt-verification-and-outbound-calls.md): `keysource`, and `crypto` without network calls
- [ADR-0013](0013-building-plugins-from-a-configuration-file.md): the `client_secret` key and `config.With`
- [`../guidelines/service_ready_components.md`](../guidelines/service_ready_components.md): *Core reads no environment, file, or flag*
- Kubernetes, [Secrets](https://kubernetes.io/docs/concepts/configuration/secret/): files from a Secret, `defaultMode`, and how a mounted Secret is updated
- The Compose specification, [`secrets` of a service](https://compose-spec.github.io/compose-spec/05-services.html#secrets): `target` and the mode of a file secret
