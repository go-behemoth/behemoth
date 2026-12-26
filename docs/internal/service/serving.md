# The service: serving and stopping

```
serve
  prepare             the same as config validate
  fitMemory           password_limit.max_concurrent and Go's memory limit, from memory.max
  planExport          the OTEL_* variables, with the problems of prepare
  loadCertificates    server.tls, when the file has it
  net.Listen          server.address
  startExporting      the providers of the traces and the metrics, when the variables ask for them
  probes.register     GET /healthz and GET /readyz on a ServeMux
  start               the routes on the same mux, through the nethttp adapter, whose methods routeMethods keeps
  continueTrace       in front of everything: the caller's trace from traceparent
  cors                in front of the limit: router.trusted_origins
  limitBodies         between cors and the mux: server.max_body_bytes
  certificates.background   reads the files of server.tls again, until serve returns
  serveUntil
    http.Server.Serve   with the timeouts of the server section, or ServeTLS with server.tls
    once ctx ends:
      keep-alives off, /readyz fails, and the server serves for server.shutdown_delay
      Shutdown          no new connection, and the requests in progress finish
      running.close     the instance, which sends the queued messages, then the traces and metrics, then the database
```

`serve` loads the certificate and takes the port before `start`, so that a pair that can't be used or a port in use stops the start before the database is opened or `Boot` records a version of the master secret. `config validate -database` loads the certificate too, as a check of the start.

`certificates` holds the served pair in an atomic pointer, which `tls.Config.GetCertificate` reads at each handshake. Its watch reads both files at `server.tls.interval`, and compares the bytes of each with the served pair's. A renewal can change the certificate alone, since cert-manager reused the private key by default before v1.18. A new pair that can't be used is logged at Warn at each interval while the files hold it, as a failed read of the master secret's directory is, and the served pair stays. The key file is read by `secretsource.File`, which refuses a mode that lets other users read it. The watch runs on `serve`'s context, so it ends when the stop begins, and `serve` waits for it before it returns.

Each read of the files also checks the validity of the served certificate and of the intermediate certificates after it (`warnOfExpiry`), since the files of a certificate that nothing renews don't change. The check logs at Warn when its result changes, and again after a day while it holds. `use` clears the last result, so a new certificate with the same problem gets a line of its own.

`ServeTLS`, with the certificate in `TLSConfig`, turns HTTP/2 on as net/http does by default. Turning keep-alives off makes an HTTP/2 connection send GOAWAY once its streams are done, but one that is idle at that moment stays open until `Shutdown` (Go issue 26303). Its client keeps sending requests on it during `server.shutdown_delay`, which still get answers.

`fitMemory` reads `/proc/self/cgroup` for the process's cgroup v2, then `memory.max` in its directory under `/sys/fs/cgroup` and in each one above it, and keeps the smallest. In a container with a cgroup namespace of its own, the default on cgroup v2, that directory is `/sys/fs/cgroup` itself. Without one, as under `--cgroupns=host` or for a systemd unit, the walk up finds a limit set on a parent, such as a slice's `MemoryMax`. It skips a directory without `memory.max`, such as the root of the hierarchy. `serve` gets the root of the file system from `Main` as an `fs.FS`, so the tests give it the files of a cgroup. When the file leaves `password_limit.max_concurrent` out, `fitMemory` sets it. When no limit was found, it applies the same rule to Go's memory limit, which `serve` reads with `debug.SetMemoryLimit(-1)` and passes in, and uses `GOMAXPROCS` when Go has none. That is the library's own default ([ADR-0019](../decisions/0019-sizing-the-password-hash-bound-to-gos-memory-limit.md)), and setting it in `serve` puts the number in the log line. It calls `debug.SetMemoryLimit` only when the environment that `Main` passes has no `GOMEMLIMIT`. As in the runtime, the first entry of the name counts, and an empty value counts as unset. One log line names the values it set, or the reason it found no limit, before the certificate is loaded.

The probes are on the mux before `start` mounts the routes. The mux panics on a second pattern that matches the same requests, and `nethttp`'s `Mount` returns that panic as an error, so a route at `GET /healthz` or `GET /readyz` fails the start. A plugin's route can be there under `base_path: /`, and the key set's route is at `jwt.jwks_path`, which the file sets. Registered after `Boot`, a probe would make `serve` panic instead.

`/readyz` calls `Instance.Ready` with a deadline of 800 milliseconds, under the one second that Kubernetes gives a probe by default. The answer has no reason, since the error can hold the text of a database error. The log has it, once when the answer turns to 503 and once when it turns back: during an outage, a probe every few seconds would otherwise add a line every few seconds. An atomic flag holds the last answer. Once a stop has begun, `/readyz` answers 503 without a check.

`limitBodies` answers 413 to a request whose `Content-Length` is over `server.max_body_bytes`, before the mux, and doesn't read its body. The answer is in the shape of every error, with `errs.CodeRequestTooLarge`, and carries a request ID as the router's answers do: the request's own when `telemetry.ValidRequestID` accepts it, else a new one, in `router.request_id_header`. The router logs a rejection at Debug, and so does `limitBodies`. Every other body goes through `http.MaxBytesReader`. A body sent in chunks has no `Content-Length`, so the limit only cuts it off: the route's decoder fails there, and the route answers 400 (L89).

`cors` comes before the limit, so that a script on a trusted origin can read a 413. It trusts what `Instance.Auth.Origins` trusts, the validator that `Boot` built from `router.trusted_origins` for the origin check and the redirects, so CORS parses nothing of its own after the start. A preflight lists the methods of the routes that `Boot` mounted, which `routeMethods` collected on their way to the nethttp driver, so a route with a new method needs no change here.

The answers to a trusted origin echo its `Origin` as the browser sent it, since the browser compares the two byte for byte. They allow credentials under the deliveries that read a cookie (`Carrier.WithDefaults().Delivery.ReadsCookie()`), the ones the origin check is installed for. Every answer gets `Vary: Origin`, also the answers to a request without `Origin`: the key set's answer is public for five minutes, and a shared cache could otherwise give one origin's answer to another. A preflight from another origin gets 403 with `untrusted_origin` through `refuse`, as the 413 does, and a line at Debug that quotes the first 256 bytes of its `Origin`.

`Main` cancels the context on `SIGTERM`. `serveUntil` then turns keep-alives off, which closes the idle connections at once and each of the others after its next response. `/readyz` fails, and the listener takes connections for `server.shutdown_delay`. A load balancer that sends a request in that time still gets an answer. The stop then gets a context of its own, with `server.shutdown_timeout` for the rest of its steps, and keeps the values of the first. When the requests in progress outlast it, `Shutdown` gives up, `Server.Close` cuts their connections, and `running.close` runs with a context that has ended: the instance names what didn't finish, and the database is closed all the same. A handler that is still running can then fail on the closed database. The process exits right after, with code 1.

Once its flags are read, `serve` writes every line as JSON to standard output: the problems of the file, `Boot`'s own lines, net/http's errors (a `log.Logger` over the same handler, with the component `net/http`), and the result of the stop. A platform then reads one stream, in one format. The handler's level is an `slog.LevelVar`, at Info until `prepare` returns and at `log.level` after. The problems of the file are at Error, so they show at every level. The key takes the four names of slog's levels in lowercase, and not what `slog.Level.UnmarshalText` takes (`DEBUG`, `warn+2`): four names are easy to list in an error, and the numbers between them mean nothing to an operator. The lines `serving`, `stopping`, and `stopped` are constants, which `tests/service` waits for. `serving` names the address that the listener got, so a test can listen on port 0.

`tests/service` checks the order of the stop from outside the process: it sends `SIGTERM` while a sign-in is still sending its body and a mail is held by the receiver. During the delay, `/readyz` answers 503, and another sign-in gets its answer with `Connection: close`. The first sign-in gets its answer after the delay, and the process exits only after the receiver has answered the mail.

## Design decisions

### Every timeout of the server section is positive

**Context:** To net/http, a timeout of 0 means none, or the value of another timeout: an `IdleTimeout` of 0 takes `ReadTimeout`'s value. Every key of the section has a default, so a 0 has to be written in the file.

**Decision:** `checkServer` refuses a timeout that isn't positive. A proxy keeps an idle connection for 60 seconds or more, and an `idle_timeout` of 0 would close it after `read_timeout`, 15 seconds by default, so the proxy would answer some requests with 502. A 0 for the other timeouts would leave a slow client unbounded, and a `shutdown_timeout` of 0 would drop the requests in progress and the queued messages.

`shutdown_delay` isn't a timeout. Its 0 means no delay, which is right without a load balancer in front, and it is the default. A negative delay is refused.

### The probes share the listener of the routes

**Context:** A platform checks a container over HTTP. The probes can be on the listener of the routes, or on a port of their own.

**Options considered:**

- *The same listener.* A deployment has one port. A probe that answers shows that the listener the clients use takes connections. An ingress that forwards only `router.base_path` keeps the probes out of the internet's reach, but with `base_path: /` anyone can call them, and no rate limit covers them.
- *A port of their own.* The ingress never reaches them. It is one more key and one more port in every deployment, and a probe can answer there while the listener of the routes is stuck.

**Decision:** the same listener, as step 4 of the standalone service in `docs/plans.md` decided. M56 in `docs/ongoing.md` records that anyone who reaches `/readyz` can make it read the database.

**Revisit if:** a second port comes anyway, such as the pprof listener that the performance plan considers.

### The delay comes before `shutdown_timeout`

**Context:** During `shutdown_delay`, the service serves as before and waits. The work of the stop comes after.

**Options considered:**

- *The delay is part of `shutdown_timeout`.* The platform's wait covers one value. A delay of 5 seconds would leave 3 of the default 8 to the requests in progress and the queued messages, and a longer delay would take time from them without a word.
- *The delay comes first.* `shutdown_timeout` keeps its meaning whatever the delay, and the platform has to wait for the two together.

**Decision:** the delay comes first. The API page says to keep the two together under the platform's wait.

### A body over the limit gets 413 only when its length is known

**Context:** Each plugin decodes its own body with `json.NewDecoder`, and turns any error into `request_validation_error` (400). A limit in front of the mux sees the `Content-Length`, when there is one, and otherwise only the bytes as they come.

**Options considered:**

- *Read each body in front of the mux, up to the limit and one byte, and pass the bytes on.* A body in chunks gets 413 too. The service then reads every body before the route's rate limits, including the bodies of requests that a limit refuses.
- *A decoder in `httpapi` that the plugins share.* It would turn an `*http.MaxBytesError` into 413 in every route, for a library application too. That changes each plugin and the error mapper, which has no category for 413.
- *413 for a `Content-Length` over the limit, and the cut-off alone for a body in chunks.* A client that sends a large body in chunks gets 400, with the code of a body that isn't JSON.

**Decision:** the third, as *Running it* in step 4 of the standalone service in `docs/plans.md` accepts. A client that builds a JSON body in memory, as a browser's `fetch` does, sends its `Content-Length`. L89 in `docs/ongoing.md` records the shared decoder.

### CORS trusts the origins of the origin check

**Context:** A front end on another origin needs CORS answers, and the origin check already has a list of the origins it accepts state-changing requests from.

**Options considered:**

- *A key of its own, such as `server.cors_origins`.* An origin could be allowed to read without being trusted to write, or the reverse. Under a cookie delivery, a front end that can't do both doesn't work, and the two lists can drift.
- *`router.trusted_origins`.* One list for the origin check, the redirects, and CORS.

**Decision:** `router.trusted_origins`, with no new key, as step 4 of the standalone service in `docs/plans.md` planned.

### A preflight's answer is kept for two hours

**Context:** Every route takes a JSON body, so each cross-origin call needs a preflight unless the browser kept an earlier answer. Without `Access-Control-Max-Age`, a browser keeps one for 5 seconds.

**Decision:** `Access-Control-Max-Age: 7200`, the most that Chrome keeps an answer, with no key. A long time costs little: the browser checks `Access-Control-Allow-Origin` again on the answer to the request itself, so an origin removed from the list can't read anything once the service restarts.

### A preflight from another origin gets 403

**Context:** An answer without CORS headers already makes the browser give up. The status is what a person sees in the browser's tools.

**Options considered:**

- *204 without CORS headers.* It reads as a success.
- *The mux's answer.* `ServeMux` answers 405 to an `OPTIONS`, which points at the method and not at the origin.
- *403 with `untrusted_origin`.* The answer of the origin check for the same origin.

**Decision:** 403 with `untrusted_origin`.

### TLS takes two plain paths

**Context:** The service can serve TLS itself, without a proxy in front. The secrets of the file are given as `{file: ...}`, `{dir: ...}` or `{env: ...}`.

**Options considered:**

- *The forms of the secrets.* A variable can't change while the process runs, so a renewal would need a restart. A directory of the secrets section holds the versions of one secret, and a pair isn't one.
- *Two paths, `cert_file` and `key_file`.* A Kubernetes TLS Secret mounts as two files, and Go's `ListenAndServeTLS` and most servers take two paths.

**Decision:** two paths. The key file still follows the rule of the secret files on its mode.

### The files are read again at an interval, with a key

**Context:** A renewed certificate has to be served without a restart. A mounted Secret changes on disk up to a minute or more after the Secret itself, and a certificate is renewed weeks before it expires.

**Options considered:**

- *A watch through inotify.* It is instant, but it needs a dependency. Kubernetes changes the files by replacing a link, which a watch on the files themselves misses, and some file systems, such as NFS, don't report changes.
- *A reload on `SIGHUP`.* Kubernetes doesn't send one when a Secret changes.
- *A fixed interval.* Reading two small files every 30 seconds costs nothing, and a key can be added later.
- *An interval with a key, `server.tls.interval`.* The operator can choose it, as `secrets.interval` chooses the master secret's.

**Decision:** an interval with a key. Left out or `0s`, it is 30 seconds, as for `secrets.interval`. The key can't be removed once it ships: if the files are ever watched for changes, it stays as the interval of a fallback poll, or is accepted and documented as unused.

### An expired certificate gets a warning

**Context:** When a renewal stops, the files keep the old certificate, and the service serves it past its expiry. Until 2026-12-25 the log gave the expiry once, at Info, and the first sign was the clients' failures.

**Options considered:**

- *Refuse to start with an expired certificate.* A restart would then take the service down for every client, including the probes, which don't verify the certificate.
- *A metric with the expiry.* It needs an alert that the operator sets up. cert-manager exports the expiry of the certificates it manages.
- *A warning in the log, a fixed time before the expiry.* Let's Encrypt issues certificates of 6 days, which would get a warning a week before their expiry from their first day on.
- *A warning in the log, from a share of the lifetime.*

**Decision:** the last one: a sixth of the lifetime, and 14 days at most. cert-manager renews when a third is left by default, so a renewal that works gives no line, and one that fails has had at least half of that time to try again. The line repeats once a day. At each read, it would repeat 2,880 times a day with the default interval.

### The service sizes the password hashes to the container's memory

**Context:** `crypto.PasswordLimit.MaxConcurrent` defaults to `GOMAXPROCS`, which follows a container's CPU limit since Go 1.25. Many Kubernetes deployments set a CPU request and no CPU limit, and the container then sees every CPU of its node: 64 hashes of 64 MiB on a 64-CPU node, in a pod that may have 1 GiB. Core reads no file of the system, as [`service_ready_components.md`](../guidelines/service_ready_components.md) requires, so the library can't do it, and ADR-0010 left it to the service's `main`.

**Options considered:**

- *A cap on the library's default, such as `min(GOMAXPROCS, 8)`.* It is arbitrary on a large machine, and still too high for a small container.
- *The bound from the container's memory limit, in `serve`.* It reads cgroup v2 files, which a program may do.
- *Only the documentation.* Every operator would have to compute the bound.

**Decision:** the bound from the memory limit. The running hashes get at most half of the limit, at least one hash and at most `GOMAXPROCS`. The other half is for the rest of the process and the garbage of finished hashes. `serve` also sets Go's memory limit to 90% of the container's: at the default `GOGC` the heap grows to twice what is live before a collection, and the hashes alone could reach the container's limit. A value that the file or `GOMEMLIMIT` sets stays, so there is no key to turn this off. Only cgroup v2 is read, since Kubernetes has kept cgroup v1 in maintenance mode since 1.31. A process on cgroup v1 keeps the library's default, and the log line says why.

Since 2026-12-22, that default follows Go's memory limit when one is set (ADR-0019). Where `serve` finds a container limit, the container's limit counts before `GOMEMLIMIT`, since the process is killed at the container's limit and Go's limit only makes the collector run sooner.
