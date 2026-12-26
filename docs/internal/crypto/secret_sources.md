# Secret sources

This page explains where the master secret and single secrets, such as an OAuth client secret, are read from. [ADR-0015](../decisions/0015-reading-secrets-from-files-or-the-environment.md) has the design, and [`keys.md`](keys.md) explains what is derived from the master secret.

`crypto` reads no file and no environment variable. It has two sources: `StaticSecretSource`, a fixed map the application fills, and `PollingWatcher`, which makes another source watchable. Package `secretsource` holds the sources that read what a platform mounts or sets, as [ADR-0015](../decisions/0015-reading-secrets-from-files-or-the-environment.md) decides:

| Source | Reads | Watchable |
| --- | --- | --- |
| `Dir` | a directory with one file per version, named by its number, and `current`, which holds the current version's number | yes: its `Watch` loads it every `Interval`, 30 seconds by default, through a `PollingWatcher` |
| `Env` | two variables the caller names: the versions, as `1:<hex>,2:<hex>`, and the current version's number | no: the environment doesn't change while the process runs |
| `File` | one file, as version 1 | no |
| `Variable` | one variable, as version 1 | no |

Each source reads at each `Load`, and returns what it read. The key manager checks a master secret's encoding and length, so those rules stay in one place. The sources share these rules:

- A wrong setting, a missing file or variable, and an empty value are configuration errors. An error names the file or the variable, and the version or the entry's position. It never holds any part of a secret: `Dir` doesn't quote `current`, and `Env` doesn't quote an entry it can't read, since a secret may have been written there by mistake.
- One trailing `\n` or `\r\n` is removed from a file's content.
- `Dir` and `File` refuse a file whose mode lets other users read it, checked on the file a link leads to. Windows has no such mode, and the check is skipped there.
- A version is a positive integer in plain decimal, with no sign and no leading zero.

`Dir` reads `current` before the versions. Every change in a rotation adds a version, or moves `current` to a version the directory already holds, so an update that lands between the reads only adds versions. `Dir` skips the names that start with a dot, such as Kubernetes' `..data`, and refuses any other name that is neither a version nor `current`.

`Decode` is the function a composition root passes to `config.With` for a key that holds a `crypto.SecretSource`, such as an OAuth provider's `client_secret`. It takes a map with exactly one key: `{file: <path>}` gives a `File`, `{dir: <path>}` a `Dir`, and `{env: <variable>}` a `Variable`. Each consumer decides what to do with a directory's versions: the OAuth plugin and `database.Open` use the current one, and a `webhook.Poster` signs under all of them, so that its receiver can change secrets at another time (ADR-0017). The path has to be absolute, and the name made of ASCII letters, digits and underscores, not starting with a digit; [`Decode` and `Config` check the form of a path and a name](#decode-and-config-check-the-form-of-a-path-and-a-name) below says why. Nothing is read until the source's first `Load`, which the OAuth plugin makes at `Init`, so a missing file fails there. A string is refused, since it could be the secret itself written into the file. The errors show no value from the file, and no key but those three, because YAML reads `{<secret>}` as a map whose key is the secret.

`Config` is the section of a configuration file that names the master secret's source, a `Dir` or an `Env`. `File` and `Variable` are left out, since a master secret in one of them can't be rotated. `Validate` checks the section without I/O, by the rules of `Decode` for a path and a name, and its errors show neither. `Source` runs the same checks, so a section that names nothing can't become an `Env` without names. It takes the telemetry of the composition root: a `Dir` without one logs no failed read, and `Decode`, which has none to give, leaves it nil. That does no harm for a single secret, whose consumer loads it at each use and returns the error.

`behemoth secret generate` prints a new master secret: 32 bytes from `crypto/rand`, as 64 hex characters and a newline. That line is a file's content for `Dir` and `File`, which remove the newline, or the secret of an entry in `Env`. The secret has 32 bytes, the floor, so an application that raises `MinSecretBytes` needs a longer one, made another way. Package `internal/secretcmd` holds the command, and [`../migrations/cli.md`](../migrations/cli.md) describes how `cli` and the launcher run it. The standalone service runs it too, as `behemothd secret generate`. With `-webhook` it prints a secret that signs webhooks (ADR-0017), which is no master secret: the key manager refuses it, since it is not hex.

When the first load fails, the key manager's error ends with the source's error, which names what an operator has to fix.

[`docs/api/secrets.md`](../../api/secrets.md) is the guide for applications: choosing a source, mounting a directory on Kubernetes or Docker Compose, and rotating step by step. Its *Retire a version* section gives the steps of a routine retirement and of a compromised version's, the check at `Boot` with `BootConfig.AllowMissingSecretVersions`, and describes `Reseal`, `VersionUsage`, and `RetireVersion` (ADR-0016). [`docs/api/plugin-secrets.md`](../../api/plugin-secrets.md) is the page for plugin authors on `core.SealedValuesPlugin` and `core.HashedValuesPlugin`.

## Design decisions

### `Decode` and `Config` check the form of a path and a name

**Context:** `Decode` refused a secret written straight under `client_secret`, and its errors showed no value. A secret written one level down, as `{env: <secret>}` or `{file: <secret>}`, passed, since any string could be a name or a path. The source's first load then failed, at the OAuth plugin's `Init`, and its error named the variable or the file, which was the secret. `Boot` returned that error, and an application logs it.

**Options considered:**

- *Refuse an `env` value that isn't a portable name of a variable* (`[A-Za-z_][A-Za-z0-9_]*`), with an error that doesn't show it. A secret with a `-`, a `.` or a `/`, such as Google's `GOCSPX-...`, is caught, and so is one that starts with a digit. A secret of letters, digits and underscores that starts with a letter is not. Kubernetes accepts names with `-` and `.`, which this refuses.
- *Refuse a `file` value that isn't an absolute path.* A secret rarely starts with `/`, so nearly every pasted secret is caught. Mounted secrets have absolute paths. A relative path also depends on the process's working directory, though a development setup may use one.
- *Leave the checks out,* and say in the API guide that the value under `env` or `file` is where the secret is, and that a failed load's error names it.

**Decision:** Both checks, in `Decode` and in `Config`. A path on Windows may also start with a slash or a backslash, on the current drive, so that a path such as `/run/secrets/google` is accepted on every platform. The API guide states both rules and the secrets that still pass as a name.

**Revisit if:** a deployment needs a variable whose name has a `-` or a `.`, or a relative path.
