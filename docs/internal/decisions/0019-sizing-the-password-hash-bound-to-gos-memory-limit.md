# 0019. Size the default bound of password hashes to Go's memory limit

- **Status:** Accepted
- **Date:** 2026-12-22
- **Affects:** `crypto` (`PasswordLimit`, `NewArgon2idHasher`), and `service` (`fitMemory`)

## Context and problem

[ADR-0010](0010-bounding-concurrent-password-hashes.md) bounds the password hashes that run at once in a process, and `PasswordLimit.MaxConcurrent` defaults to `runtime.GOMAXPROCS(0)`. Since Go 1.25, `GOMAXPROCS` follows a container's CPU limit. Many Kubernetes deployments set a CPU request and no CPU limit, and the container then sees every CPU of its node. On a 64-CPU node the default allows 64 hashes of 64 MiB: 4 GiB of live hash memory, in a pod that may have 1 GiB.

`behemothd serve` reads its container's memory limit from cgroup v2 and sizes the bound to it (`service/memory.go`). The library can't do the same: [`service_ready_components.md`](../guidelines/service_ready_components.md) says that core reads no environment variable, file, or flag. An application that embeds Behemoth keeps the default unless its `main` sets the bound, and `docs/api/emailpassword.md` tells it to.

The Go runtime has a memory limit of its own. `GOMEMLIMIT` sets it when the process starts, and `debug.SetMemoryLimit` sets it later. Go 1.27 doesn't set it from a container's limit. A deployment can derive it from the container's limit, through the Kubernetes downward API or a library that reads cgroups.

## Decision drivers

In priority order:

1. The default doesn't let the running hashes outgrow the memory that the process may use, where the process knows that memory.
2. Core reads no environment variable and no file of the system.
3. An application that sets `MaxConcurrent` keeps its value.
4. No new API to keep.

## Options considered

### Option A: keep the default and the advice

`docs/api/emailpassword.md` tells an application in a container without a CPU limit to set `MaxConcurrent`.

- **Pros:** No change.
- **Cons:** Each application has to read the advice and compute the bound.
- **Fails when:** an application sets `GOMEMLIMIT` from the pod's limit and sets no CPU limit. The process knows its memory, and the default still ignores it.

### Option B: a package that reads the container's limit

A package of the root module reads cgroup v2 as `service/memory.go` does, and returns the bound. The application's `main` calls it.

- **Pros:** The same reading as `behemothd`. Core still reads nothing until the application asks.
- **Cons:** A new exported package, whose output depends on the files of the system, to keep in step with cgroup changes. An application has to know to call it.
- **Fails when:** the application doesn't call it, which is the case the default exists for.

### Option C: cap the default

`min(GOMAXPROCS, 8)`, for example.

- **Pros:** One line.
- **Cons:** The cap is arbitrary. It wastes CPUs on a large machine with plenty of memory.
- **Fails when:** the container is small. 8 hashes of 64 MiB hold 512 MiB, and about twice that at the default `GOGC`, which is more than a 512 MiB pod has.

### Option D: follow the Go runtime's memory limit

When `MaxConcurrent` is zero and the runtime has a memory limit, the default is the limit divided by twice `Params.Memory`, at least 1 and at most `GOMAXPROCS`. Without a limit it stays `GOMAXPROCS`. The hasher reads the limit with `debug.SetMemoryLimit(-1)` when it is built.

- **Pros:** No new API. The rule is the one `behemothd` applies to its container's limit. It reads the state of the process, which the application controls.
- **Cons:** The default changes for an application that sets a memory limit: it can be lower than before. It does nothing where no memory limit is set.
- **Fails when:** the application sets the memory limit after `Boot`. The hasher has read it already.

## Decision

Chosen - Option D. `NewArgon2idHasher` reads the runtime's memory limit and `GOMAXPROCS` when it is built. A test passes them in, so that no test of the formula changes the limits of the process.

`behemothd serve` keeps its own rule when it finds a container limit, and applies the same rule to the runtime's limit when it doesn't, so that a `GOMEMLIMIT` set without a container limit counts there too. It sets the bound itself in both cases, so that its log line names the number.

## Rationale

Option D meets driver 1 wherever the process knows its memory, and drivers 2 to 4 at once. A memory limit is process state, like `GOMAXPROCS`, which the default reads already. Core reads no variable for either: the runtime reads `GOMEMLIMIT` and `GOMAXPROCS` when the process starts, and the hasher asks the runtime.

Option A leaves the case of driver 1 open, where the application set the memory limit and the default ignores it. Option B fails driver 4, and protects only an application that knows to call it. Option C fails driver 1 on small containers, which are the ones at risk.

Half of the limit goes to the hashes, as in `behemothd`. At the default `GOGC` the heap grows to twice what is live before a collection runs, and a memory limit makes the collector run sooner as the heap nears it. The other half is for the rest of the process and for finished hashes that the collector hasn't freed yet.

In `behemothd`, the container's limit counts before the runtime's. The process is killed at the container's limit, while the runtime's limit only makes the collector run sooner.

## Consequences

- **Gains:** An application that sets `GOMEMLIMIT`, or calls `debug.SetMemoryLimit` before `Boot`, gets a default bound that fits it. `behemothd` follows `GOMEMLIMIT` where it finds no container limit.
- **Costs and risks:**
  - The default bound can be lower than before for an application with a memory limit. A sign-in burst that fit before can now wait, or get `503` after `MaxWait`. Setting `MaxConcurrent` restores any bound.
  - A process with no memory limit keeps `GOMAXPROCS`, and with it the risk that ADR-0010 names for a container without a CPU limit.
  - A memory limit set after `Boot` doesn't change the bound.
- **Follow-up work:** none.

## Revisit when

- Go sets its memory limit from a container's limit by default. The library's default then fits every container, and `behemothd` could stop reading cgroups.
- A second hash algorithm is added whose cost is not mostly memory. The rule assumes that one hash holds `Params.Memory`.
- Measurements show that half of the limit is too much or too little for the rest of a process.

## References

- [ADR-0010](0010-bounding-concurrent-password-hashes.md): the bound itself.
- `crypto/password_hasher.go`: `defaultMaxConcurrent` and `currentProcessLimits`.
- `service/memory.go`: `fitMemory`.
- [`../crypto/passwords.md`](../crypto/passwords.md) and [`../service/service.md`](../service/service.md).
