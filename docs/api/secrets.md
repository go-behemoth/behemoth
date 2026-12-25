# Secrets

Behemoth derives every key it uses from a master secret: the keys that hash passwords and tokens, sign session tokens, and encrypt the values it stores. This page covers choosing where Behemoth reads the master secret from, setting that up on Kubernetes or Docker Compose, and rotating the secret.

## Versions

Each master secret has a version, a positive number such as `2`, and the source names one version as current. Behemoth hashes, signs, and encrypts new values with the current version, and keeps the other versions to check and open what they produced. A rotation adds a version and makes it current.

A master secret is at least 32 random bytes, written in hex. `behemoth secret generate` prints one, as 64 hex characters; see [`secret generate`](cli.md#secret-generate). If your `crypto.Config` raises `KeyManager.MinSecretBytes`, make a secret of that many bytes another way, such as `openssl rand -hex 64` for 64.

Behemoth gets the versions from `crypto.Config.Secrets`, a `crypto.SecretSource`.

## Choose a source

| Source | Reads | Rotation |
| --- | --- | --- |
| `secretsource.Dir` | a directory with one file per version, and a file named `current` | without a restart: it reads the directory again every 30 seconds by default |
| `secretsource.Env` | an environment variable with the versions, and one with the current version | at a restart |
| `secretsource.File`, `secretsource.Variable` | one file, or one environment variable, as version 1 | none. They suit a secret without versions, such as an OAuth client secret |
| `crypto.StaticSecretSource` | the versions your program passes | at a restart |
| a `crypto.SecretSource` of your own | anywhere, such as a secrets manager | at a restart, or without one when `crypto.NewPollingWatcher` wraps it |

Use `Dir` wherever the platform can mount files, as Kubernetes and Docker can. The environment leaks more easily: child processes inherit it, and `docker inspect` and `/proc/<pid>/environ` show it.

## Read a directory

```go
import (
	"github.com/go-behemoth/behemoth/crypto"
	"github.com/go-behemoth/behemoth/secretsource"
)

cryptoCfg := crypto.Config{
	Secrets: secretsource.Dir{
		Path: "/run/secrets/behemoth",
	},
}
```

The directory holds:

- one file per version, named by its number, such as `1`, with that version's secret
- a file named `current`, with the current version's number

One newline at the end of a file is removed. `Dir` skips names that start with a dot, and refuses any other name.

A version's file must not let other users read it. `Dir` refuses a mode such as `0644`, with an error that asks for `0400`, or `0440` with a group the process is in. Windows has no such mode, and the check is skipped there. The process still has to read the file, as its owner or through its group. `current` holds no secret, and any mode the process can read works.

To make the directory on your machine:

```bash
mkdir secrets
(umask 077; behemoth secret generate > secrets/1)
echo 1 > secrets/current
```

`engine.Boot` reads the directory, and stops with an error if it can't. While the process runs, `Dir` reads the directory again every `Interval`, 30 seconds by default, so a new version or a new `current` takes effect without a restart. A read that fails changes nothing: the process keeps the secrets it holds, logs the error at Warn, and tries again at the next interval. The line goes to `BootConfig.Telemetry`, unless you set `Dir.Telemetry`.

### Mount a Secret on Kubernetes

Keep the master secret in a Secret of its own, with a key for each version and the key `current`:

```bash
(umask 077; behemoth secret generate > 1)
kubectl create secret generic behemoth-secrets --from-file=1 --from-literal=current=1
rm 1
```

Mount the Secret as a directory, in the pod's `spec`:

```yaml
securityContext:
  runAsUser: 65532
  fsGroup: 65532
containers:
  - name: app
    image: registry.example.com/app
    volumeMounts:
      - name: behemoth-secrets
        mountPath: /run/secrets/behemoth
        readOnly: true
volumes:
  - name: behemoth-secrets
    secret:
      secretName: behemoth-secrets
      defaultMode: 0440
```

- Kubernetes gives a Secret's files mode `0644` unless the volume sets `defaultMode`, and `Dir` refuses `0644`. YAML reads `0440` as octal. In JSON, write the decimal `288`.
- The files belong to root. `fsGroup` gives them that group, adds read for the group to their mode, and adds the group to the container's processes, so a process that doesn't run as root can read them. A process that runs as root can use `defaultMode: 0400` without `fsGroup`.
- Mount the whole Secret. Kubernetes doesn't update a file mounted with `subPath`, so a rotation would never arrive.
- If the Secret holds other keys, list `current` and each version under `items`, so that the directory holds nothing else. Adding a version then changes `items` in the pod's spec, which replaces the pods.

When the Secret changes, Kubernetes updates the files of a running pod within the kubelet's sync period, one minute by default, plus the delay of its cache.

### Mount a directory with Docker Compose

```yaml
services:
  app:
    image: registry.example.com/app
    user: "1000:1000"
    volumes:
      - ./secrets:/run/secrets/behemoth:ro
```

The files keep the owner and the mode they have on the host. Run the service as the user that owns them, with the numbers that `id -u` and `id -g` print for that user, or give the files mode `0440` and a group that the service's user is in, through `group_add`. A new file in `./secrets` appears in the running container, so a rotation needs no restart.

Compose mounts its own secrets, under the top-level `secrets` key, with their file's owner and mode too. Outside Swarm mode, it ignores their `uid`, `gid`, and `mode`.

## Read the environment

```go
cryptoCfg := crypto.Config{
	Secrets: secretsource.Env{
		Secrets: "BEHEMOTH_SECRETS",
		Current: "BEHEMOTH_SECRET_CURRENT",
	},
}
```

```bash
export BEHEMOTH_SECRETS="1:$(behemoth secret generate)"
export BEHEMOTH_SECRET_CURRENT=1
```

The first variable holds the versions, each as its number and its secret: `1:<hex>,2:<hex>`. Spaces around an entry are ignored. A version's number has no sign and no leading zero, and a version can't appear twice. The second variable holds the current version's number. An error of `Env` names the variable, and the entry's version or its position, and never shows a value.

A process's environment doesn't change while it runs, so `Env` is read once, at `Boot`, and a new version takes a restart. In a test, set `Lookup` to give each case its own variables.

## Name the source in a configuration file

`secretsource.Config` is a section of a configuration file that names a `Dir` or an `Env`:

```yaml
secrets:
  dir: /run/secrets/behemoth
```

[The master secret](configuration-files.md#the-master-secret) lists its keys, and shows how to pass the source to `engine.Boot`.

## One secret: `File` and `Variable`

`File` reads one file, and `Variable` one environment variable, as version 1. They suit a secret without versions, such as an OAuth client secret:

```go
providers := []oauth.ProviderConfig{
	{
		Kind:         oauth.KindGoogle,
		ClientID:     "1234567890-abc123def456.apps.googleusercontent.com",
		ClientSecret: secretsource.File{Path: "/run/secrets/google-client-secret"},
	},
	{
		Kind:         oauth.KindGitHub,
		ClientID:     "Iv1.8a61f9b3a7aba766",
		ClientSecret: secretsource.Variable{Name: "GITHUB_CLIENT_SECRET"},
	},
}
```

A file follows the rules of a version's file in a directory: one newline at the end is removed, and a mode that lets other users read it is refused.

The OAuth plugin reads its client secret for each request to the provider's token or revocation endpoint, so a new secret written into the file takes effect at the next request. A new value of a variable takes a restart. A configuration file names the file, the variable, or a directory with versions under `client_secret`; see [The OAuth client secret](configuration-files.md#the-oauth-client-secret).

A configuration file names the database's DSN the same way, under `dsn`. `database.Open` reads it once, so a new database password takes a restart. The URL of a Redis server works the same way, under `url`, with `keyvalue.Open`. See [Open the database](configuration-files.md#open-the-database) and [Open a key-value storage](configuration-files.md#open-a-key-value-storage).

The secret that signs posted mail and SMS messages can be in a `File` or a `Variable` too, or in a `Dir`. It has a form of its own, `whsec_` and base64, which `behemoth secret generate -webhook` prints. The senders read it for each message. The [`webhooks`](webhooks.md) plugin signs its requests with a secret of the same form. See [Rotate the signing secret](message-posting.md#rotate-the-signing-secret).

The key of a service that calls Behemoth can be in any of the three. Only a `Dir` lets you replace it without a restart: it is read again every `Interval`, and every key in it works. See [Service keys](service-keys.md).

A master secret in a `File` or a `Variable` can't be rotated, since it is always version 1 and a version's secret never changes. To rotate it later, move it to a directory or to `Env` as version 1, then add version 2.

## Rotate the master secret

A rotation takes two changes: the first adds the new version, and the second makes it current. Between the two, wait until every replica holds the new version. A replica that made a version current before the others held it would hand out sessions and tokens that they refuse.

Each replica logs `secret rotation applied` at Info for each change it takes, with the current version in `newCurrent`.

### Rotate on Kubernetes

1. Add the new version to the Secret, and leave `current` as it is:

   ```bash
   (umask 077; printf '{"stringData":{"2":"%s"}}' "$(behemoth secret generate)" > patch.json)
   kubectl patch secret behemoth-secrets --type=merge --patch-file=patch.json
   rm patch.json
   ```

2. Wait until every replica has logged `secret rotation applied` with `newCurrent` 1. That takes up to the kubelet's sync period and its cache's delay, plus 30 seconds.
3. Make the new version current:

   ```bash
   kubectl patch secret behemoth-secrets --type=merge -p '{"stringData":{"current":"2"}}'
   ```

4. Keep version 1 in the Secret.

### Rotate in a directory

With Docker Compose, or any directory you write yourself:

1. Write the new version's file under a name that starts with a dot, which `Dir` skips, then rename it, so that the file appears whole:

   ```bash
   (umask 077; behemoth secret generate > secrets/.2) && mv secrets/.2 secrets/2
   ```

2. Wait until every replica has logged `secret rotation applied` with `newCurrent` 1, which takes up to 30 seconds.
3. Make the new version current the same way:

   ```bash
   echo 2 > secrets/.current && mv secrets/.current secrets/current
   ```

4. Keep `secrets/1`.

### Rotate in the environment

With `Env`, each change is a restart of every replica. First add `2:<hex>` to `BEHEMOTH_SECRETS`. Once every replica runs with it, set `BEHEMOTH_SECRET_CURRENT` to `2`.

A deployment with a single replica can make both changes without waiting between them. To undo a rotation, make the previous version current again, and keep the new one: what was produced under it still needs it.

Never give an existing version a new secret. A running process that reads the change refuses it, keeps the secret it holds, and logs `rejected invalid secret rotation update` at Error at every read until the file is back as it was. A process that starts after the change refuses to start, as [The check at start](#the-check-at-start) describes. Add a new version instead.

## Retire a version

Keep every version in the source until you retire it. Retiring a version moves what can move to the current version, drops what can't, and marks the version retired in `secret_versions`. You can then remove it from the source.

### What a missing version takes with it

A process that starts without a version can't check or open what that version hashed, signed, or encrypted, and loses:

- the two-factor enrollments made under it: those users can't pass the second step with their authenticator app or a recovery code
- the OAuth provider tokens stored under it
- the passwords hashed under it, of users who haven't signed in since the rotation
- the sessions not used since the rotation, and the links, codes, and session tokens issued under it

A session, link, or code made under a version the process doesn't hold is refused as one that doesn't match, and the user signs in again or asks for a new one. A session is answered `401` with `session_invalid`, and a cookie delivery removes the cookie. A link or a code gets the answer its flow gives a wrong one. The metric `behemoth.session.validated` counts such a session with the reason `unknown_key_version`. For a recovery code, the `auth.twoFactor.verifyFailed` audit event has `unknown_key_version` as `causeCode`.

### Retire a version after a rotation

Some values move to the current version as they are used: a session when its user makes a request, and a password hash when its user signs in. The rest move when you reseal them, or are dropped when you retire the version.

1. [Rotate the master secret](#rotate-the-master-secret), and wait until every replica has the new version as current. A replica that still seals under the old version writes values under it after you count.
2. Give the values time to move, as long as your policy allows. A user who signs in during the wait keeps their password. Call `VersionUsage` to see what is left. Tokens of a kind kept in the key-value storage aren't counted, so wait out the longest time to live among them.
3. Run `Reseal`, with `DryRun` first if you want the count. A value in the report's `Failed` didn't open, and it keeps the version from retiring: the Warn line `sealed values didn't open, and stay under their version of the master secret` names it by table, primary key, and column. Behemoth doesn't change such a value: compare it with its row.
4. Run `RetireVersion`. Without `Drop`, it refuses while sessions, tokens, codes, or hashes are left, and its error counts them. With `Drop`, it drops them and marks the version retired. The returned counts say how many users lost their password: tell them to reset it.
5. Remove the version from the source. Each replica stops holding it at its next start.

Run the calls from one process that boots your application, such as an admin command, on one replica:

```go
// retireVersion moves what can move off version, then retires it and
// drops what is left.
func retireVersion(ctx context.Context, inst *engine.Instance, version int) error {
	report, err := inst.Reseal(ctx, version, store.ResealOptions{})
	if err != nil {
		return err
	}
	if len(report.Failed) > 0 {
		return fmt.Errorf("%d values under version %d didn't open", len(report.Failed), version)
	}
	usage, err := inst.RetireVersion(ctx, version, engine.RetireOptions{Drop: true})
	if err != nil {
		return err
	}
	for _, h := range usage.Hashed {
		log.Printf("dropped %d hashes in %s.%s", h.Count, h.Table, h.Column)
	}
	return nil
}
```

### Retire a compromised version

Whoever holds a compromised version can sign session tokens that every replica accepts while it holds the version. Retire it with the same calls, without the waits:

1. Add a new version and make it current in one change. Until every replica holds the new version, a session or token that one replica hands out can be refused by another, and its user signs in again.
2. Once every replica has logged `secret rotation applied` with the new version as current, run `Reseal`, then `RetireVersion` with `Drop`. Users who haven't signed in since the rotation lose their password and their unused recovery codes: tell them to reset the password.
3. Remove the version from the source, and restart every replica. A running process keeps the version until it restarts. Signed session tokens aren't stored, so `RetireVersion` can't end them, and a replica accepts them until it restarts or they expire.

A reseal doesn't protect a copy of the database taken while the version was compromised: whoever has both can open the provider tokens and TOTP secrets sealed in it. Treat those as exposed.

### The check at start

Behemoth records each version a process holds, with a fingerprint of its secret, in the core table `secret_versions`, at every start and after each rotation the process applies. The secret can't be computed from the fingerprint. The table needs a migration: see [Secret versions](core-tables.md#secret-versions).

At every start, `Boot` compares the table with the source, and refuses to start in two cases. Its error names every version concerned (see [Errors](#errors)), and the refused start writes nothing:

- A version that the table records, and that isn't retired, is missing from the source. Put the version back, and retire it before you remove it.
- A version, retired or not, has a different secret than when the table recorded it. Put the recorded secret back, and give the new secret a new version.

The second case happens when a secret was edited in place, or when the database comes from another deployment, such as a copy of production in a test environment. Don't give the test environment production's secrets. Give its own secret a version number that the table doesn't record, and list the recorded versions in `AllowMissingSecretVersions`, as shown below.

The first start with the table records a fingerprint of each secret it finds. `Boot` can't tell that a secret changed before that.

To run this check without starting the application, set `engine.BootConfig.CheckOnly`. `Boot` then makes every check, records no version, and starts no secret watch, no purges, and no background work of a plugin. Close the instance afterwards. A version that you only tried stays out of the table, so you can remove it again.

Removing a version's file or entry changes nothing in a running process. The version is gone at the next start.

To start without a version you can't put back, such as one whose secret is lost, list it in `engine.BootConfig.AllowMissingSecretVersions`:

```go
inst, err := engine.Boot(ctx, app, db, engine.BootConfig{
	Crypto:                     crypto.Config{Secrets: source},
	AllowMissingSecretVersions: []int{1},
})
```

Leave the version out of the source, and give a new secret a new number. The values that depended on the version are lost, as [What a missing version takes with it](#what-a-missing-version-takes-with-it) describes. Retire the version with `RetireVersion`, then remove it from the list. `RetireVersion` refuses the version while values are still sealed under it, and they can't be resealed without its secret, so keep the version in the list until then. `Boot` logs a warning at every start while the list isn't empty, and fails on a version under 1.

## Reseal, count, and retire a version

The `*engine.Instance` that `Boot` returns has three methods for taking a version out of use. [Retire a version](#retire-a-version) gives the order to call them in. Call them once the rotation has reached every replica: a replica that still has the old version as current keeps writing values under it.

### `Reseal`

`Reseal(ctx, version, opts)` moves the values sealed under `version` to the current version: the stored OAuth provider tokens, then the values of each plugin that seals some, such as the two-factor TOTP secrets. A value keeps its content. It returns a `store.ResealReport`, whose fields are:

- `Resealed`: the values moved
- `Changed`: the values another write replaced while the reseal ran, such as a refreshed token. The newer value stays.
- `Failed`: the values that didn't open. Each stays under its version, named by table, primary key, and column.
- `Left`: the values still under the version at the end, those in `Failed` included

With `opts.DryRun` set, it moves nothing and counts the values in `Left`. `opts.BatchSize` is the number of rows read at a time, 500 by default.

It refuses a version under 1, the current version, a version the key manager doesn't hold, and a negative batch size. An owner's error stops the run, and the returned error names the owner. Running `Reseal` again is safe, as is running it in two processes at once, since it reads only the values still under the version.

### `VersionUsage`

`VersionUsage(ctx, version)` counts what still depends on `version`, and changes nothing. It returns an `engine.VersionUsage`:

- `Sealed`: the values sealed under the version, one count per owner: the store first, with an empty `Owner`, then each plugin
- `Hashed`: the hashes made under the version, such as password hashes and two-factor recovery codes, one count per plugin and column
- `Rows`: the sessions, tokens, and one-time codes made under the version that can still be used, with the time the last one expires
- `Held`: whether the key manager holds the version

It counts any version from 1, including the current one and one already removed from the source. It doesn't count tokens of a kind kept in the key-value storage. Each of those has a time to live, so wait out the longest after the rotation.

### `RetireVersion`

`RetireVersion(ctx, version, opts)` retires `version`. Once it returns without an error, nothing stored depends on the version, and you can remove it from the source. Each replica stops holding it at its next start without it. It returns the counts of `VersionUsage`, taken before it drops anything, also when it refuses.

It refuses, and changes nothing, when:

- the version is under 1, or is the current version
- values are still sealed under the version. Run `Reseal` first. A value that doesn't open keeps the version here.
- without `opts.Drop`, sessions, tokens, one-time codes, or hashes made under the version are left. The error counts them.

With `opts.Drop`, it drops them first:

- It ends the sessions through the session manager, with the reason `key_version_retired`, and their users sign in again.
- It deletes the tokens and one-time codes, such as unused reset links. A user who still needs one asks for a new one.
- It deletes the credential accounts whose password hash was made under the version. Sign-in answers those users as it answers a wrong password until a password reset creates the account again, so tell them to reset their password.
- It deletes the unused two-factor recovery codes made under the version. The user's other methods keep working, and `RegenerateRecoveryCodes` makes a new set.

The first error stops it, and the version isn't marked. Running it again finishes the work.

Last, it marks the version retired in `secret_versions`. With `PrepareConfig.SkipSecretVersions` set, it marks nothing.

`Reseal` and `RetireVersion` record the audit events `crypto.secret.resealed` and `crypto.secret.retired`, with counts and no value. A dry run, a refusal, and a failed count record none. See [Telemetry](telemetry.md).

## What the logs show

- `behemoth booted` (Info), which `Boot` logs once, has a `secret_watch` field: `true` when `Boot` follows the source for changes, as with `Dir`, and `false` when a change takes a restart.
- `secret rotation applied` (Info) for each change a process takes, with the current version in `newCurrent`. Each is also recorded as the audit event `crypto.secret.rotated`.
- `secret source load failed; trying again at the next poll` (Warn) for a read of the directory that failed, with the error, which names the directory.
- `rejected invalid secret rotation update` (Error) for a change that the process refused, with the reason, such as a version whose secret changed or a secret that is too short.
- `the keys of a service changed` (Info) for each change to the keys of a [service](service-keys.md#replace-a-key), with its name in `service` and the number of its keys in `keys`.
- `rejected an invalid update of a service's keys; the service keeps the keys it had` (Error), with `service` and the reason, at every read until the update is corrected.
- `the watch of a service's keys stopped; a change to them will require a restart` (Warn), with `service` and the error, when a source of your own stops reporting changes.
- `the current version of the master secret was retired; its mark is removed, since new values depend on it` (Warn) when a version that `secret_versions` marks retired is current at a start, or becomes current at a rotation, with the version in `version`. Keep that version in the source.
- `BootConfig.AllowMissingSecretVersions is set; Boot starts without the versions of the master secret it lists, although values may still depend on them. Retire each with Instance.RetireVersion, then remove it from the setting` (Warn), at every start while the list isn't empty, with the listed versions in `versions` and those missing from the source at this start in `missing`. Remove a version from the list once it is retired.
- `PrepareConfig.SkipSecretVersions is set; Boot records no version of the master secret, and a start without a version that values still depend on, or with a different secret for it, goes unnoticed` (Warn), at every start with the table off.
- `versions of the master secret have a different secret here than in the process that recorded them first, so other replicas can't open or check what this process makes under them. Put the recorded secret back in this process's source, then restart it` (Error), with `versions` and `current`, after a rotation in which the replicas got different secrets for a new version. If you see it after the first change of a [rotation](#rotate-the-master-secret), correct the source before you make the version current.
- `recording the versions of the master secret after a rotation failed; the next start records the versions it holds` (Error), with `versions`, `added`, `current`, and the error. The rotation stays in place.
- `a rotation made a version of the master secret current, and removing its retired mark failed` (Error), with `version` and the error.
- `values sealed under a version of the master secret were resealed` (Info), for each run of `Reseal`, with `version`, `current`, `dryRun`, `resealed`, `changed`, `failed`, and `left`. A run that an owner's error stopped logs `the reseal of a version of the master secret stopped on an error; running it again is safe` (Error) instead, with `stoppedAt` and the error.
- `sealed values didn't open, and stay under their version of the master secret` (Warn), with the first 100 of them in `values`, as `table/primary key/column`, and their number in `failed`.
- `a version of the master secret was retired; it can be removed from the secret source` (Info), for each run of `RetireVersion` past its refusals, with `version`, `current`, `drop`, `marked`, `sessions`, `tokens`, `codes`, and `hashes`. A run that an error stopped logs `the retirement of a version of the master secret stopped on an error; running it again is safe` (Error) instead, with `stoppedAt` and the error.
- `the password hash was not replaced; the next sign-in tries again` (Warn), from the `emailpassword` plugin, for a sign-in that couldn't move the user's password hash to the current version, with `user_id` and the error. See [Stored hashes move at sign-in](emailpassword.md#stored-hashes-move-at-sign-in).

[Telemetry](telemetry.md) covers the loggers and the audit events.

## Errors

When the first read fails, or the key manager refuses a secret, `engine.Boot` stops with the error. It names the file, the variable, or the version, and never shows a secret:

```text
KeyManager.Load: initial secret load failed: secretsource.Dir: /run/secrets/behemoth/2 has mode 0644, which lets other users read it: set 0400, or 0440 with a group the process is in
KeyManager.Load: initial secret load failed: secretsource.Dir: /run/secrets/behemoth/1: permission denied
KeyManager.Load: initial secret load failed: secretsource.Dir: /run/secrets/behemoth/current names version 2, which has no file in /run/secrets/behemoth
KeyManager.Load: initial secret load failed: secretsource.Env: BEHEMOTH_SECRETS is not set
KeyManager.Load: version 1 is 32 bytes, need >= 64
KeyManager.Load: version 0 is under 1: versions of the master secret are numbered from 1
```

`permission denied` means the process can't read the file: compare the file's owner, group, and mode with the user and the groups the process runs as.

When the table `secret_versions` is missing, `Boot` stops with a configuration error that names it:

```text
Boot: the table secret_versions doesn't exist: generate and apply the migration that creates it before this version of Behemoth starts, or set PrepareConfig.SkipSecretVersions to run without it
```

Apply the migration before you deploy, as [Secret versions](core-tables.md#secret-versions) describes.

When the source lacks a version that `secret_versions` records and that isn't retired, `Boot` stops with a configuration error that names every such version:

```text
Boot: the secret source lacks versions of the master secret that the table secret_versions records and that aren't retired: 1. Values sealed, hashed, or signed under them may still depend on them. Put each back in the source, and retire it with Instance.RetireVersion before you remove it. To start without one, such as one whose secret is lost, list it in BootConfig.AllowMissingSecretVersions, then retire it
```

When a version has a different secret than when `secret_versions` recorded it, `Boot` stops with a configuration error that names every such version:

```text
Boot: these versions of the master secret have a different secret than when the table secret_versions recorded them: 1. Values sealed, hashed, or signed with the recorded secret can't be opened or checked with this one. Put the recorded secret back, and add a new secret as a new version. If you don't have the recorded secret, as with a copy of another deployment's database, take its version out of the source, and list it in BootConfig.AllowMissingSecretVersions
```

See [The check at start](#the-check-at-start).
