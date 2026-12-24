# The service

Package `service` sets Behemoth up from one configuration file, without Go code of your own. `behemothd` is its program. It includes every Behemoth plugin, and the PostgreSQL and MySQL adapters.

Experimental: the file's keys can still change.

## Build the image

The image isn't published yet. Build it from a clone of the repository, at its root:

```bash
docker build -f service/Dockerfile -t behemothd .
```

It holds `behemothd` alone, as a static binary on a distroless base, which has no shell. The image is about 38 MB. It runs as user 65532, and `serve` on port 8080 is its default command. A command that reads the configuration file looks for it at `/etc/behemoth/config.yaml`, unless `-config` names another. The commands on this page run in the image as they do on a machine:

```bash
docker run --rm behemothd secret generate
docker run --rm -v "$PWD/config.yaml:/etc/behemoth/config.yaml:ro" behemothd config validate
```

The build compiles for the platform it is asked for, so `docker buildx build --platform linux/arm64` gives an arm64 image without emulation.

[`examples/service`](../../examples/service) runs the image with PostgreSQL under Docker Compose: a job runs `migrate -confirm`, and the service starts once it has succeeded. The service sends two hook points to a small receiver in JavaScript, as [Webhooks](webhooks.md) describes. The example's README makes the secrets, and the service runs as your user, so that it can read them.

The same example has manifests for Kubernetes, in `kubernetes/`: a Deployment with its probes and a Service, the migration as a Job, and the file as a ConfigMap whose name ends in a hash of the file, so that an edit rolls the pods. Run the Job, and wait for it, before you apply the Deployment: the service refuses to start on a database that lacks a table. [Its README](../../examples/service/README.md#run-it-on-kubernetes) has the commands.

## Write the file

The file is one YAML document. JSON works too. This one runs email and password sign-in with magic links, on PostgreSQL:

```yaml
version: 1

secrets:
  dir: /run/secrets/behemoth

database:
  adapter: postgres
  dsn:
    file: /run/secrets/database-dsn

router:
  base_url: https://auth.example.com
  trusted_origins: [https://app.example.com]

mail:
  url: https://messages.example.com/mail
  secret:
    file: /run/secrets/messages-webhook-secret

plugins:
  emailpassword:
    min_password_length: 12
    reset:
      link_url: https://app.example.com/auth/reset
  magiclink:
    link_url: https://app.example.com/auth/magic
```

These keys are required:

- `version`: the version of the file's format, which is `1`
- `secrets`: where the master secret is
- `database.adapter` and `database.dsn`: which database, and where its connection string is
- `router.base_url`: the address that browsers reach the service at

Every other key keeps its default when you leave it out. The sections are:

| Section | What it sets |
| --- | --- |
| `secrets` | [The master secret](configuration-files.md#the-master-secret) |
| `database` | [The database and its connection pool](configuration-files.md#open-the-database). `adapter` is `postgres` or `mysql`. |
| `key_value` | [A Redis server](#keep-counters-and-sessions-in-redis) for the rate-limit counters and copies of the sessions. Without the section, everything is in the database. |
| `migration` | [How the database gets its tables](#choose-a-migration-path) |
| `server` | [The listener](#set-the-listener): its address, its timeouts, and the time a stop may take |
| `log` | [The level of the log](#read-the-log) |
| `router` | [Router settings](configuration-files.md#router-settings), and how the session token travels |
| `session`, `token`, `jwt`, `rate_limit`, `password`, `password_limit`, `audit`, `outbound` | [Boot's options](configuration-files.md#set-boots-options). Without `password_limit.max_concurrent`, `serve` sets it from the container's memory limit: see [Fit the container's memory limit](#fit-the-containers-memory-limit). |
| `services` | [The services that may call](#let-another-service-call) with a key of their own |
| `purge` | [The removal of old rows](configuration-files.md#purge-old-rows). The service purges every hour unless you set `interval`, and `interval: 0s` turns the purges off. |
| `mail`, `sms` | [Where messages are posted](configuration-files.md#post-mail-and-sms-messages). A plugin that sends messages needs the section for them. |
| `plugins` | [A section for each plugin](configuration-files.md#write-the-file) that the service runs |

Two more keys sit at the top level:

- `allow_missing_secret_versions`: a list of the versions of the master secret that the service may start without. It sets `engine.BootConfig.AllowMissingSecretVersions`, which [The check at start](secrets.md#the-check-at-start) explains.
- `skip_secret_versions`: `true` leaves out the table that records the versions, and with it the check. It sets `engine.PrepareConfig.SkipSecretVersions`. A file can't set both keys.

Connection strings and secrets stay out of the file. A key such as `dsn` names a file, a directory, or an environment variable that holds the value, as it does for a [client secret](configuration-files.md#the-oauth-client-secret).

### Make the secrets

`behemothd secret generate` prints a new master secret, with `-webhook` a secret for the `mail` and `sms` sections and for the `webhooks` plugin, and with `-service` a key for the `services` section. It reads no configuration file. These commands fill a directory for `secrets.dir`, and write a file for `mail.secret.file`:

```bash
mkdir secrets
(umask 077; behemothd secret generate > secrets/1)
echo 1 > secrets/current
(umask 077; behemothd secret generate -webhook > messages-webhook-secret)
```

[Secrets](secrets.md) explains the files of the directory, and how to rotate the master secret. Give the webhook secret to the service that receives the messages too, as [Post messages to a URL](message-posting.md) shows.

### Let another service call

`services` lists the services that may call this one as themselves, by name:

```yaml
services:
  orders:
    key: {dir: /run/secrets/orders}
    permissions: ["session:introspect"]
```

`key` names the place of the service's key, and `permissions` the admin permissions that it needs. With `session:introspect`, the service can [ask about a user's session](service-keys.md#ask-about-a-users-session) on `POST /session/introspect`, which exists when the section lists a service. The other admin permissions are for a [build with a plugin of your own](#add-a-plugin-or-a-database-of-your-own) whose routes require them.

[Service keys](service-keys.md) shows how the service sends its key, and how to make a key and replace it without a restart. There, `BootConfig.Services` is this section. The [example](../../examples/service/README.md) has a service `orders` that asks about a session.

### Choose a migration path

`migration.path` has two values:

- `managed`, the default: Behemoth plans the migrations and applies them. Their history is in the database, and there are no migration files.
- `generate_only`: Behemoth writes each migration to `migration.folder` as a script and applies none. You run the scripts with a tool of your own. `folder` is required.

[Migrate the database](#migrate-the-database) shows the commands for both.

## Override a key with a variable

An environment variable can set any key of the file except `version`. Its name is `BEHEMOTH_CONFIG__` and the key's path in uppercase, with two underscores between the parts:

```bash
BEHEMOTH_CONFIG__DATABASE__ADAPTER=mysql
BEHEMOTH_CONFIG__ROUTER__TRUSTED_ORIGINS='[https://app.example.com, https://admin.example.com]'
BEHEMOTH_CONFIG__PLUGINS__MAGICLINK__TTL=10m
```

These rules apply:

- The value is YAML, so it can be a list or a map. It replaces the file's value whole.
- An empty value is an empty key: an option keeps its default, and `BEHEMOTH_CONFIG__PLUGINS__TWOFACTOR=` turns the `twofactor` plugin on.
- A variable for an option of a plugin needs the plugin's section, in the file or in another variable.
- When one variable sets a section and another sets a key in it, the key's variable wins.
- A key whose name has a character other than a letter, a digit, or an underscore, such as the rate-limit rule `core.signin.address`, has no variable of its own. Set the map that holds it, here `rate_limit.rules`.
- A variable whose path names no key is refused, as an unknown key in the file is. `BEHEMOTH_CONFIG__DATABASE__ADAPTOR` is a misspelling, and `BEHEMOTH_CONFIG__DATABASE_ADAPTER`, with one underscore, names a key `database_adapter`, which doesn't exist.

## Check the file

`behemothd config validate` reads the file and the variables, and checks them without a database and without the secrets. Run it before a deployment, for example in CI:

```bash
behemothd config validate -config config.yaml
```

Without `-config`, it reads `/etc/behemoth/config.yaml`. When the file has no problem, it lists the plugins and what it left unchecked:

```text
config.yaml: no problem found. Plugins: emailpassword, magiclink.
Not checked: the secrets, the database, the key-value storage, and what the service checks when it starts, such as whether a plugin has the mail sender it needs. Add -database to check them.
```

Otherwise it prints every problem it finds, one per line. Each line starts with the file or the variable to correct, and then names the key:

```text
BEHEMOTH_CONFIG__DATABASE__ADAPTER: database.adapter: no database is named "oracle" (known: mysql, postgres)
config.yaml: session: SessionConfig.FreshAge is negative: -1s
config.yaml: plugins.magiclink.ttl: want a duration such as "15m" or "72h", got 5
```

Some messages use the name of the Go field, as the second line does: `SessionConfig.FreshAge` is the key `fresh_age` in the `session` section.

Some problems show only after others are fixed:

- The sections are checked once the file is valid YAML, its version is right, and every key and value in it can be read.
- The token kinds in `token.ttl_overrides`, the rule names in `rate_limit.rules`, and the permissions in `services` are checked once the plugins have no problem, since the plugins declare them.

The exit code is 0 when there is no problem, 1 when there is one, and 2 for an unknown command or flag.

### Check the secrets and the database

A file without a problem can still be refused when the service starts. Add `-database` to run the checks of a start too, for example in a deployment, after `migrate` and before the new version starts:

```bash
behemothd config validate -config config.yaml -database
```

The command needs every secret that the file names, and checks these points:

- whether the secrets can be read, whether each service in `services` has a key in the right form and no other service has the same one, and whether the database can be reached
- whether the Redis server of `key_value` can be reached
- whether the certificate and the key of `server.tls` can be read, and make a pair. A certificate that has expired, isn't valid yet, or [expires soon](#watch-the-certificates-expiry) gives a warning, and the command still succeeds.
- whether the database has the tables and columns that the service needs
- whether the source of the master secret still has every version that [values can depend on](secrets.md#the-check-at-start)
- whether a plugin that sends mail or SMS has the `mail` or `sms` section it needs
- whether the session cookie's settings fit `router.base_url`: an `http` address needs `router.carrier.cookie_insecure`, and an `https` address refuses it

It writes nothing to the database, and a new version of the master secret isn't recorded. It sends no message, so it can't tell whether the `mail` and `sms` URLs answer. Warnings about the settings, such as a rate limit that is off, go to standard error.

## Migrate the database

Run the migration before you start a new version of the service, and after a change to the file that adds a plugin. The command needs the connection string. It doesn't read the master secret or the `mail` and `sms` secrets, so you don't have to give them to the job that runs it.

On the `managed` path, `migrate` does all of it:

```bash
behemothd migrate -config config.yaml            # show the next migration and its SQL, and change nothing
behemothd migrate -config config.yaml -confirm   # plan it again, and apply it
```

Several runs can start at the same time, for example one for each replica. One applies the migration, and the others find nothing left to do.

On the `generate_only` path, `generate -confirm` writes the next migration and its script to `migration.folder`. `generate` without `-confirm` only shows it. In a terminal, it asks its questions, and [elsewhere](cli.md#questions) it takes the answers from `-answer` or from `draft.json` in the folder.

### Answer a question

A change that can lose data, such as a shorter column, stops `migrate` before it changes anything. The command prints the question and its options. Run it again with an answer, which holds for that run:

```bash
behemothd migrate -config config.yaml -confirm -answer 'alter_column_users_plan=Apply alter'
```

To leave the column as it is on every run, for example in a job that nobody watches, put the question's ID in the file:

```yaml
migration:
  leave: [alter_column_users_plan]
```

These rules apply:

- `leave` never drops, renames, or shortens anything. An ID that a run doesn't raise is ignored.
- An ID names a column, so it also settles the question about a later change to that column. Each run prints the columns that differ from what Behemoth declares because they were left as they are. Read that list after an upgrade.
- An `-answer` comes before `leave`.
- `leave` is for the `managed` path. With `generate_only`, the answers are in `draft.json` in the folder, and a file that sets both is refused.

[Migrate without a migrations folder](cli.md#migrate-without-a-migrations-folder) explains the other questions and the limits of the `managed` path. `behemoth migrate` there is `behemothd migrate` here.

### Stop a migration

`SIGTERM` and Ctrl+C cancel the command, which then exits with code 1. On PostgreSQL, a canceled migration changes nothing. MySQL can't undo the statements that already ran, so the database can need a repair, as the [limits](cli.md#migrate-without-a-migrations-folder) describe. Give a migration job on MySQL enough time to finish.

## Serve requests

`behemothd serve` runs the service. It serves the routes of the file's plugins under `router.base_path`, which is `/api/auth` by default:

```bash
behemothd serve -config config.yaml
```

Before it serves, it makes the checks of [Check the secrets and the database](#check-the-secrets-and-the-database), and exits when one fails. A database that lacks a table or a column is one of them, so migrate the database before you start a new version.

### Set the listener

The `server` section sets the listener. These are its keys, with their defaults:

```yaml
server:
  address: ":8080"
  read_header_timeout: 5s
  read_timeout: 15s
  write_timeout: 30s
  idle_timeout: 2m
  max_body_bytes: 1048576
  shutdown_delay: 0s
  shutdown_timeout: 8s
```

- `address`: the host and the port to listen on. `:8080` listens on every interface. Port `0` picks a free port, which the log names.
- `read_header_timeout`: the time a client may take to send a request's headers.
- `read_timeout`: the time a client may take to send a whole request, its body included.
- `write_timeout`: the time from the end of a request's headers to the end of its response. A sign-in with an OAuth provider calls the provider twice, each call within `outbound.timeout`, so keep `write_timeout` above twice that.
- `idle_timeout`: how long a connection stays open between two requests. Behind a load balancer or an ingress, make it longer than the proxy's own idle timeout. Otherwise the proxy can send a request on a connection that the service is closing, and its client gets an error, often 502. AWS Application Load Balancers and ingress-nginx keep an idle connection for 60 seconds by default. Google Cloud's Application Load Balancers keep one for 600 seconds, so set `idle_timeout: 11m` behind them.
- `max_body_bytes`: the size of the largest request body, in bytes. See [Limit the size of a request body](#limit-the-size-of-a-request-body).
- `shutdown_delay`: how long the service goes on taking requests once a stop has begun, while `/readyz` answers 503.
- `shutdown_timeout`: the time that the rest of a stop may take.

[Stop the service](#stop-the-service) describes the two. Each duration has to be positive, except `shutdown_delay`, which can be 0, and `max_body_bytes` has to be positive. [Serve TLS](#serve-tls) describes the `tls` section.

### Serve TLS

Without a `tls` section, the service serves plain HTTP, for a load balancer or an ingress in front that ends TLS. To serve TLS itself, give it the files of a certificate and its private key, in PEM:

```yaml
server:
  tls:
    cert_file: /run/tls/tls.crt
    key_file: /run/tls/tls.key
    interval: 30s
```

- `cert_file`: the certificate, followed by the intermediate certificates that a client needs to verify it.
- `key_file`: the private key. As with the files of the master secret, a mode that lets other users read it, such as `0644`, is refused.
- `interval`: how often the service reads the two files again. Left out or `0s`, it is 30 seconds.

Set both files or neither, with absolute paths. The service accepts TLS 1.2 and 1.3, and serves HTTP/2 along with HTTP/1.1.

Before it opens the database, the service loads the pair, and exits when a file can't be read or the two don't make a pair. While it runs, it reads both files at each interval. When their content has changed, new connections get the new pair, and the log has a `certificate loaded` line with its expiry. A new pair that can't be used, such as a new certificate with the old key, gives a `certificate reload failed` line at the `WARN` level. The service then keeps serving the pair it has, and tries again at the next interval. A tool that writes one file and then the other can cause one such line.

On Kubernetes, a Secret of type `kubernetes.io/tls` holds the two files as `tls.crt` and `tls.key`. Mount it as [the master secret's Secret](secrets.md#mount-a-secret-on-kubernetes) is mounted:

```yaml
volumes:
  - name: tls
    secret:
      secretName: auth-tls
      defaultMode: 0440
```

- Set `defaultMode`, with `fsGroup` for a process that doesn't run as root. Without it, the key file has mode `0644`, and the service refuses it.
- Mount the whole Secret. Kubernetes doesn't update a file mounted with `subPath`, so a renewed certificate would never arrive.
- Kubernetes updates the files of a running pod within the kubelet's sync period, one minute by default, plus the delay of its cache. A renewed certificate reaches the service after that, and up to one `interval` later. cert-manager renews a certificate when a third of its lifetime is left, by default, so the delay doesn't matter.
- Set `scheme: HTTPS` in the pod's probes. The kubelet doesn't verify the certificate of a probe.

#### Watch the certificate's expiry

The service goes on serving a certificate that has expired, and clients that verify it refuse to connect. The log warns you with one of these lines, at the `WARN` level:

- `the certificate expires soon`: less than a sixth of the certificate's lifetime is left, and less than 14 days. A certificate of 90 days gets the line from 14 days before its expiry, and one of 6 days from a day before.
- `the certificate has expired`
- `the certificate isn't valid yet`: its first day is in the future, or the machine's clock is wrong.

The line is logged when the service loads the certificate or when the state changes, and then once a day while it holds. Its fields are `certificate`, which is the subject or the DNS names, `valid_from`, and `expires`. The intermediate certificates in `cert_file` are checked too.

cert-manager renews a certificate earlier than that by default, so if you use it, `the certificate expires soon` means that the renewal isn't working. The lines stop once the files hold a new certificate, without a restart.

### Keep counters and sessions in Redis

Without a `key_value` section, the service counts rate-limited attempts in the database, and reads the session there for each request that has one. With the section, the counters are in Redis, and so is [a copy of each session](sessions.md#the-session-cache) that most requests are checked against:

```yaml
key_value:
  adapter: redis
  url:
    file: /run/secrets/redis-url
```

The file `redis-url` holds a URL such as `redis://:PASSWORD@redis:6379/0`:

- `rediss://` connects over TLS. The service checks the server's certificate against the system's authorities, or against the file that the variable `SSL_CERT_FILE` names.
- The number at the end is the database number. Give each service that shares a Redis server a number of its own. Two services with the same number would add their rate-limit counts together.
- Percent-encode the special characters of the password, such as `%2F` for `/` and `%23` for `#`.
- The query sets options of the client, such as `?pool_size=20`, under the names that [go-redis](https://pkg.go.dev/github.com/redis/go-redis/v9#ParseURL) gives them.

The service connects to one server. It doesn't support Redis Cluster or Sentinel.

The sessions stay in the database, so nobody is signed out when Redis loses its data. The rate limits then count from zero.

The service needs Redis while the section is there:

- It doesn't start when Redis doesn't answer.
- While Redis is down, `/readyz` answers 503. A request that a rate limit covers, such as a sign-in, gets 503 too, and so does a sign-out. `rate_limit.failure_mode` and `session.cache_failure_mode` can let them through instead: see [Choose what happens when counting fails](hooks.md#choose-what-happens-when-counting-fails) and [When the session cache is down](sessions.md#when-the-session-cache-is-down).
- When Redis hangs and its connections stay open, each request that has a session waits for `session.cache_timeout`, half a second by default. The service then checks the session in the database. See [When the session cache doesn't answer](sessions.md#when-the-session-cache-doesnt-answer).

Change the section on every replica at once. A replica without Redis doesn't update the copy of a session that it revokes, so a replica with Redis can accept that session for up to `session.versioned_cache_ttl`, 5 minutes by default.

### Limit the size of a request body

A request whose `Content-Length` is over `server.max_body_bytes` gets `413`, and the route doesn't see it:

```json
{"error": "request body too large", "code": "request_too_large"}
```

The answer carries a request ID in the header that `router.request_id_header` names, as the routes' answers do.

A body sent without a `Content-Length`, in chunks, is cut off at the limit. The route can't read it as JSON then, and answers `400` with `request_validation_error`.

The default of 1 MiB is far above the size of the JSON bodies that Behemoth's routes take.

### Let a front end on another origin call the service

A front end on another origin than the service, such as `https://app.example.com` for a service at `https://auth.example.com`, makes cross-origin requests. They carry a JSON body, so the browser sends each one only after the service has answered its CORS preflight, and lets the front end read an answer only when it has CORS headers. List the front end's origin in `router.trusted_origins`:

```yaml
router:
  base_url: https://auth.example.com
  trusted_origins: [https://app.example.com]
```

The origin check accepts the state-changing requests of the same origins, so the two checks agree. A front end on the service's own origin, behind one proxy, needs none of this.

- A preflight from a trusted origin gets `204`, with the methods of the routes, the request headers `Content-Type`, `Authorization` and the request ID header, and `Access-Control-Max-Age: 7200`. A browser keeps the answer for up to two hours.
- The answers to a trusted origin have `Access-Control-Allow-Origin` with that origin, and expose `Set-Auth-Token`, `Retry-After` and the request ID header to its scripts.
- Under the `cookie` and `both` deliveries, the answers allow credentials. Call the service with `credentials: "include"`, so that the browser sends the session cookie and keeps the one that a sign-in sets. Under `header` and `body`, they don't: leave `credentials` out, and send the token as a bearer token.
- A preflight from an origin that isn't listed gets `403` with `{"error": "request from an untrusted origin", "code": "untrusted_origin"}`, and the browser doesn't send the request.
- Every answer has `Vary: Origin`, so that a cache in between keeps one answer for each origin.
- An origin matches exactly: its scheme, its host, and its port when it isn't the scheme's own. `https://app.example.com` doesn't cover `https://www.app.example.com`, and there are no wildcards.

The session cookie's `SameSite` decides whether the browser sends the cookie at all. `app.example.com` and `auth.example.com` are on the same site, so the default, `lax`, works. A front end on another site, such as `https://app.example.org`, needs `router.carrier.cookie_same_site: none`, and a browser that blocks third-party cookies drops the cookie even then. Use the `header` delivery for such a front end.

### Fit the container's memory limit

A password hash holds `password.memory_kib` while it runs, 64 MiB by default, and `password_limit.max_concurrent` bounds how many hashes run at once. At its start, `serve` reads the memory limit of its container and sizes two settings to it:

- When the file leaves `password_limit.max_concurrent` out, the running hashes hold at most half of the limit. The bound is the limit divided by twice the memory of one hash, at least 1 and at most `GOMAXPROCS`. With a 1 GiB limit and the default 64 MiB, the bound is 8, or `GOMAXPROCS` when that is lower.
- When the variable `GOMEMLIMIT` isn't set, Go's memory limit is 90% of the container's, so that the garbage collector frees the memory of finished hashes before the container runs out. `GOMEMLIMIT=off` leaves Go without a limit.

The limit comes from cgroup v2: the smallest `memory.max` of the process's cgroup and of those above it, under `/sys/fs/cgroup`. In Kubernetes it is the container's `resources.limits.memory`, and a memory request alone sets none. `GOMAXPROCS` follows the container's CPU limit, and without one it is the number of CPUs on the node. Without a memory limit, or without cgroup v2, the service sets no memory limit for Go. The bound then comes from `GOMEMLIMIT` the same way, half of it for the hashes, and is `GOMAXPROCS` without the variable. The library does the same for an application that embeds Behemoth.

When the limit is under twice the memory of one hash, a line at the `WARN` level says so, since a single hash can then take memory that the rest of the process needs. Raise the limit, or lower `password.memory_kib`, but not under [the least that OWASP recommends](emailpassword.md#set-the-strength-of-the-password-hashes). The log also names the limit and the values that the service set: see [Read the log](#read-the-log).

### Check the health

Two routes answer a container's platform. They are at the root of the listener, outside `router.base_path`:

| Route | Answer |
| --- | --- |
| `GET /healthz` | `200` with `{"status": "ok"}`, whenever the service serves. |
| `GET /readyz` | `200` with `{"status": "ok"}` when the service can read its database, and its Redis server when it has one. `503` with `{"error": "the service isn't ready", "code": "not_ready"}` when it can't, and once a stop has begun. |

```yaml
livenessProbe:
  httpGet: {path: /healthz, port: 8080}
readinessProbe:
  httpGet: {path: /readyz, port: 8080}
```

- Point the liveness probe at `/healthz`. A liveness probe on `/readyz` would restart every replica during a database outage, and the restarts wouldn't bring the database back.
- `/readyz` looks up a user who doesn't exist. A missing table or a refused permission fails the check, as a database that doesn't answer does. The check gives up after 800 milliseconds, under the one second that Kubernetes gives a probe by default.
- The answer doesn't say why the service isn't ready, since anyone who reaches the listener can ask. The log says it: see [Read the log](#read-the-log).
- A route at `GET /healthz` or `GET /readyz`, such as the key set's under `jwt.jwks_path: /healthz`, stops the start with an error.
- No rate limit covers the probes. An ingress that forwards only `router.base_path` keeps them out of the internet's reach. With `base_path: /`, anyone who reaches the service can call them.

### Stop the service

`SIGTERM` and Ctrl+C stop the service. A container's platform sends `SIGTERM` to stop a container. The service then does these steps:

1. `/readyz` answers 503. The service closes its idle connections, and each of the others after its next answer, so that a client's next request opens a new connection. It goes on taking requests for `shutdown_delay`.
2. It stops taking connections, and finishes the requests in progress.
3. It stops the [background work](plugin-background-work.md) of its plugins, and waits for the mail and SMS messages that are still queued to be sent.
4. It sends the traces and metrics that it still holds, when it [sends them](#send-traces-and-metrics).
5. It closes its connections to Redis and to the database.

Steps 2 to 5 share `shutdown_timeout`, which starts once the delay has ended. When it runs out, the service closes the connections that are left, the messages that are still queued are lost, and the exit code is 1.

The delay is for a load balancer that sends requests after the stop has begun. A pod that Kubernetes stops leaves its Service's endpoints at once, and the cluster's proxies learn of it a few seconds later, so set `shutdown_delay: 5s` there. A load balancer that checks `/readyz` itself learns of the stop at a later check: make the delay longer than its interval times the number of failed checks it waits for. With no load balancer in front, keep the default of 0.

The platform's wait has to cover the delay and the stop together. Docker kills a container 10 seconds after `docker stop`, unless `stop_grace_period` in Compose sets another wait. Kubernetes kills a pod after its `terminationGracePeriodSeconds`, which is 30 by default.

### Read the log

The service writes its log to standard output, one JSON object per line. `log.level` sets the lowest level of the lines it keeps:

```yaml
log:
  level: info
```

The level is one of these:

- `debug`: also the requests that the service refused, such as a sign-in with a wrong password, and the text of each SQL statement, without its arguments. Turn it on to find a problem, and off again: it writes a line for each refused request.
- `info`, the default: also the lines of the table below.
- `warn`: also what needs a look, such as a readiness probe that fails.
- `error`: only what failed.

A problem of the file is at the `ERROR` level, so it is in the log at every level. `BEHEMOTH_CONFIG__LOG__LEVEL=debug` sets the level for one run without a change to the file.

At the `INFO` level, these lines report the start, the stop, the certificate, and the changes of `/readyz`:

| `msg` | When |
| --- | --- |
| `sized to the memory limit` | The service found its container's memory limit, in bytes, in the `memory_limit` field. `password_max_concurrent` and `go_memory_limit` are the bound on password hashes and Go's memory limit that it set. Each is left out when the file or `GOMEMLIMIT` sets it. See [Fit the container's memory limit](#fit-the-containers-memory-limit). |
| `no memory limit found` | The service found no memory limit, and the `reason` field says why, such as `memory.max is max: the cgroup has no memory limit`. `password_max_concurrent` is the bound that the service set: from `GOMEMLIMIT` when the variable is set, `GOMAXPROCS` otherwise. It is left out when the file sets the bound. |
| `a password hash needs more than half of the memory limit` | At the `WARN` level, with `memory_limit` and `password_memory_kib`. |
| `serving` | The service takes requests. Its `address` field is the address it listens on. |
| `not ready` | At the `WARN` level, `/readyz` answered 503 after it had answered 200. The `error` field says why, such as `database: context deadline exceeded`. |
| `ready again` | `/readyz` answered 200 after it had answered 503. |
| `certificate loaded` | The service loaded the pair of `server.tls`, at the start or after the files changed. Its `expires` field is the certificate's expiry, such as `2027-03-21T09:12:44Z`. |
| `certificate reload failed` | At the `WARN` level, the files of `server.tls` changed, and the new pair can't be used. The `error` field says why. The service keeps the pair it has. |
| `the certificate expires soon`, `the certificate has expired`, `the certificate isn't valid yet` | At the `WARN` level, once a day while it holds. See [Watch the certificate's expiry](#watch-the-certificates-expiry). |
| `stopping` | A signal started the stop. |
| `stopped` | Every step of the stop finished. The exit code is 0. |
| `go-redis reported a problem` | At the `WARN` level, the Redis client met a problem, such as a connection that it couldn't open. The `error` field says which. The `component` field is `go-redis`. |
| `opentelemetry failed` | At the `WARN` level, OpenTelemetry couldn't do something in the background, such as a send of traces or metrics. The `error` field says why. The `component` field is `opentelemetry`. |
| `the traces and metrics weren't all sent` | At the `WARN` level, the stop couldn't send what was left. The `error` field says why. The exit code doesn't change. |

A problem of the file, a start that failed, and a stop that didn't finish are lines at the `ERROR` level, and the exit code is then 1. A wrong flag goes to standard error, with the exit code 2.

A line written during a request has the request ID, in the `request_id` field. It also has the IDs of a trace and a span, in `trace_id` and `span_id`, when the service [sends traces](#send-traces-and-metrics) or the request carries [its caller's trace](#continue-a-callers-trace), so you can go from a trace to its lines and back.

### Send traces and metrics

The service sends its traces and metrics over OTLP, to an OpenTelemetry Collector or to a backend that takes OTLP, such as Jaeger. The standard variables of OpenTelemetry set it up, and the file has no section for it. Set the address of the collector to send both:

```bash
OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector:4318
```

Each signal, the traces or the metrics, is sent when one of these is set:

- `OTEL_EXPORTER_OTLP_ENDPOINT`, for both signals
- `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` or `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`, for one signal, such as the traces for Jaeger, which takes no metrics
- `OTEL_TRACES_EXPORTER=otlp` or `OTEL_METRICS_EXPORTER=otlp`, which sends to the default address, `http://localhost:4318`, for a collector in the same pod

`OTEL_EXPORTER_OTLP_PROTOCOL` chooses the protocol: `http/protobuf`, the default, usually on port 4318, or `grpc`, usually on port 4317. `OTEL_TRACES_EXPORTER=none` and `OTEL_METRICS_EXPORTER=none` keep a signal from being sent, and `OTEL_SDK_DISABLED=true` keeps both.

The service refuses to start when one of these variables has a value that it can't use, and `config validate` reports it, with the variable's name:

- an exporter other than `otlp` or `none`, such as `prometheus`: to scrape the metrics, send them to a collector that exports them to Prometheus
- the protocol `http/json`: the metrics can't be sent as JSON, and every OTLP/HTTP receiver takes `http/protobuf`
- an endpoint that isn't a URL with the scheme `http` or `https`: use `http://` for a collector without TLS, also with `grpc`
- an `OTEL_SDK_DISABLED` other than `true` or `false`

The service also refuses to start when `OTEL_RESOURCE_ATTRIBUTES` can't be read. `config validate` doesn't check that one.

The exporters of OpenTelemetry read the other variables, such as these:

- `OTEL_EXPORTER_OTLP_HEADERS`: headers for each send, such as the key of a hosted backend. Set it from a Kubernetes Secret, since it holds a credential.
- `OTEL_EXPORTER_OTLP_CERTIFICATE`: the CA that the collector's certificate is checked with.
- `OTEL_EXPORTER_OTLP_TIMEOUT` and `OTEL_EXPORTER_OTLP_COMPRESSION`.
- `OTEL_TRACES_SAMPLER` and `OTEL_TRACES_SAMPLER_ARG`: which traces are kept. The default keeps every trace.
- `OTEL_METRIC_EXPORT_INTERVAL`: how often the metrics are sent, every 60 seconds by default.

The traces and metrics name the service `behemothd`. `OTEL_SERVICE_NAME` sets another name, and `OTEL_RESOURCE_ATTRIBUTES` adds attributes, such as `service.version=1.4.0,deployment.environment.name=production`.

[Telemetry](telemetry.md#tracing) lists the spans and the metrics of Behemoth. With the metrics, the service also sends those of the Go runtime, such as `go.memory.used`, `go.memory.limit`, and `go.goroutine.count`.

A send that fails is a line at the `WARN` level, and the service goes on serving. The stop sends what is left within `shutdown_timeout`. The log doesn't go over OTLP: it stays on standard output, where the platform's log collector reads it.

#### Continue a caller's trace

A request whose `traceparent` header names a trace, as in [W3C Trace Context](https://www.w3.org/TR/trace-context/), continues that trace. Its span, `behemoth.request`, is a child of the caller's span, and is of the kind server, so a trace viewer that draws a graph of the services links the caller to the service. The service reads `tracestate` with it. It reads no other format, such as B3.

The service reads the header also when it sends no traces. The log lines of the request then carry the caller's trace ID in `trace_id`, and the caller's span ID in `span_id`, so you can go from the caller's trace to the lines.

The default sampler follows the caller: a request whose `traceparent` says that the caller doesn't record its trace isn't recorded either. A client can set the header itself. To have the service decide which traces are kept, set `OTEL_TRACES_SAMPLER=traceidratio`, which ignores the caller's decision, and `OTEL_TRACES_SAMPLER_ARG` to the share of traces to keep, such as `0.1`.

## Upgrade the service

An upgrade is a new image, a change to the file, or both. Run each step with the new image and the new file, since the tables come from the plugins of both:

1. Check the file with `behemothd config validate`, for example in CI.
2. Run `behemothd migrate` without `-confirm`, and read the SQL it prints.
3. Run `behemothd migrate -confirm`. It plans again, so it runs other SQL if the database changed after step 2.
4. Run `behemothd config validate -database` to make the checks of a start.
5. Roll out the new version.

[The Kubernetes example](../../examples/service/README.md#run-it-on-kubernetes) runs steps 2 and 3 as Jobs before it applies the Deployment.

### Keep the previous version running

During a rolling upgrade, replicas of the previous version keep serving on the migrated database, and one of them can restart. `serve` checks only that the tables and columns it needs exist, and ignores the others, so the previous version starts on a database that the new version's migration added to. Behemoth's own releases add a column as nullable or with a default, so the previous version's inserts still succeed. They remove a column only in a release after the one that stopped using it.

A question of `migrate` is the exception, since its answer can shorten, rename, or drop a column that the previous version uses. Until no replica of the previous version runs, take the answer that keeps what the database has:

- For a shorter column, `Leave as-is`.
- For a renamed column, `Keep <old>, add <new>`. The new column starts empty.
- A column that the new version no longer declares stays, with its data, unless you answer to drop it.

`migration.leave` takes the first two by ID, so that a migration job doesn't stop on them. A rename with several possible pairs of columns still needs an answer. Once the previous version is gone, run `migrate -confirm` with the answer that changes the column, and take its ID out of `leave`. [Answer a question](#answer-a-question) shows both.

One question has no answer that keeps both versions running: a column that the new version no longer declares, which is `NOT NULL` without a default. Every insert of the new version fails while it stays, and the previous version needs it. Stop the previous version, then migrate and start the new one.

A rollback follows the same rule: the previous image starts on the migrated database as long as no column it declares was dropped, renamed, or shortened.

## Handle a hook point

You can write a [hook](hooks.md) handler without building the service yourself: it runs in a service of its own, in any language. The `webhooks` plugin posts the hook points that you choose to it. The handler can refuse or change an operation, such as a sign-up, or learn that something has happened, such as a new user:

```yaml
plugins:
  webhooks:
    callouts:
      - point: auth.signUp.before
        url: https://hooks.example.com/sign-up
        secret: { file: /run/secrets/hooks }
```

[Webhooks](webhooks.md) has the options, the requests, and the answers.

## Add a plugin or a database of your own

`service.Main` is the whole program. It takes the plugins, the databases, and the key-value storages that a file can name. `service.Builtin` returns those of `behemothd`, and a program of your own adds to them:

```go
package main

import (
	"github.com/go-behemoth/behemoth/service"

	"example.com/myservice/crm"
)

func main() {
	parts := service.Builtin()
	parts.Plugins = append(parts.Plugins, crm.Factory())
	service.Main(parts)
}
```

`crm.Factory` returns the `core.PluginFactory` of your plugin. [Write a factory for your own plugin](configuration-files.md#write-a-factory-for-your-own-plugin) shows how to write one. A plugin of your own can't have the name `app`, which Behemoth keeps for the application.

[`examples/custom-service`](../../examples/custom-service) is such a program, with a plugin that lets users sign up only with an email address at the domains that its section of the file lists. Copy it to start your own: [its README](../../examples/custom-service/README.md#build-your-own) has the steps, and its Dockerfile builds the image of your program.

Don't write to the database in your plugin's `Init`. `config validate -database` calls it too, and is meant to change nothing.

To set an option that only code can set, replace the plugin's entry in `parts.Plugins` with a factory that sets it. [Options a file can't set](configuration-files.md#options-a-file-cant-set) lists these options.
