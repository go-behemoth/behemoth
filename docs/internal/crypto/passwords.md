# Password hashing

This document covers the password hasher: how a hash is made and checked, and how the hasher bounds the hashes that run at once. The pepper's key comes from the key manager, which [`keys.md`](keys.md) covers. [ADR-0010](../decisions/0010-bounding-concurrent-password-hashes.md) records why the bound is built this way.

## Where it sits

| Piece | File | Role |
| --- | --- | --- |
| `PasswordHasher` | `crypto/contracts.go` | the contract: `Hash(ctx, password)`, `Verify(ctx, hash, password)`, `NeedsRehash(hash)` |
| `Argon2idHasher`, `Params`, `DefaultParams`, `PasswordLimit` | `crypto/password_hasher.go` | Argon2id with a pepper, and the bound |
| `New` | `crypto/config.go` | builds the hasher from `Config.Password` and `Config.PasswordLimit`, as `Services.Passwords` |
| `hashPassword`, `decoyHash`, `signInBody` | `plugins/emailpassword/email-and-password.go` | the one caller: sign-up, sign-in, and the reset |

## The hash

`Hash` takes the current version's `password_hash` key, computes HMAC-SHA256 of the password with it (the pepper), and runs Argon2id on the result with `Params` and a random salt. The result is a PHC string:

```
$argon2id$v=19$m=65536,t=3,p=4,kv=1$<salt>$<key>
```

`kv` is the pepper's version, so `Verify` takes the key of the version the hash was made with. A hash without `kv` is read as version 0. `Verify` runs Argon2id with the params in the string, not the hasher's, and compares in constant time.

### Params

`Config.Password` is a `*Params`. `Params.WithDefaults` fills each zero field from `DefaultParams`, so a configuration that sets only `Memory` is complete, as [`../guidelines/service_ready_components.md`](../guidelines/service_ready_components.md) asks of every option. The hasher keeps that copy, not the caller's struct. `New` and `NewArgon2idHasher` refuse these values with a configuration error (`Params.checked`):

| Value | Why |
| --- | --- |
| `SaltLength` under 16 bytes | RFC 9106 recommends a 128-bit salt for passwords. Until 2026-10-24 a zero salt length hashed with an empty salt, so equal passwords had equal hashes under one pepper version. |
| `KeyLength` under 16 bytes | A key under 128 bits. A zero key length panicked inside `argon2` at the first hash. |
| `Memory` under 8 KiB times `Parallelism` | The least Argon2id allows. `argon2` raises a smaller value silently, so the hash string would record less memory than ran, and the bound would count less. |

A zero `Iterations` also panicked at the first hash, and now takes the default.

`Memory` and `Iterations` have no floor above Argon2id's own, and the tests run with 1 MiB and one pass. `Boot` warns at every start while they are weaker than the least OWASP recommends (`leastHashMemory` in `engine/init.go`). OWASP lists five pairs that it counts as equally strong, so the least memory depends on the passes: 46 MiB for 1, 19 MiB for 2, 12 MiB for 3, 9 MiB for 4, and 7 MiB for 5. See [*Weak password hashes get a warning*](../security/relaxed_settings.md#weak-password-hashes-get-a-warning).

The floors apply to the hasher's own params. `Verify` runs with the params written in the stored hash, so a hash made before a change still verifies.

### Rehashing

`NeedsRehash` reports a hash made with weaker params, or under a pepper version other than the current one: an older version after a rotation, and a newer one after the rotation is rolled back. Sign-in in `emailpassword` calls it after a password matches, and stores a new hash; see *The password hashes* in [`../plugins/emailpassword.md`](../plugins/emailpassword.md).

`[Limit]` A hash made with stronger params than the current ones isn't reported. After `Params.Memory` goes down, such hashes keep their memory until their users set a new password. The bound counts them at the memory they were made with, since `Verify` takes the `m` of the stored hash.

### The key version mark

`Argon2idHasher` implements `KeyVersionMarker`: `KeyVersionMark(version)` returns `,kv=<version>$`, the end of the parameters of a hash made under that version. The salt and the key are unpadded base64, which has no `,`, `=`, or `$`, so the mark appears nowhere else in a hash, and `,kv=1$` doesn't match a hash under version 10. The email and password plugin finds the hashes of a version with it, in one `OpContains` query. `TestArgon2idHasher_KeyVersionMark` covers it.

## The bound on hashes in flight

Each running hash holds `Params.Memory`. `Argon2idHasher` holds a weighted semaphore (`golang.org/x/sync/semaphore`) of `MaxConcurrent × Params.Memory` KiB, the room. Every call takes the memory it hashes with before it starts Argon2id, and gives it back when Argon2id returns:

| Call | Takes |
| --- | --- |
| `Hash` | `Params.Memory` |
| `Verify` | the `m` of the stored hash, so a hash made with older, larger params counts for more |
| either, when that is more than the room | the whole room, so it runs alone and doesn't wait forever |

`acquire` tries `TryAcquire` first. A call that finds room pays no timer and no context. Otherwise it waits under a context that ends at `MaxWait` or with the caller's context, whichever comes first:

| How the wait ends | Result |
| --- | --- |
| room is given back | the hash runs |
| `MaxWait` passes | `errs.NewServerBusy`, code `server_busy`, and `RetryAfter = MaxWait`; one `behemoth.password.busy` |
| the caller's context ends | the context's error, wrapped. Nobody is left to read a `503`. |

The semaphore serves waiters in order, so a verify of a large stored hash is not overtaken by small hashes indefinitely. Every call records its wait in `behemoth.password.wait`, zero when it found room at once.

`deriveKey` gives the room back with a `defer`. `argon2.IDKey` panics on some params, such as zero iterations. The hasher's own params can't have them, but a stored hash edited in the database can, and a panic does not keep the room.

`[Limit]` A hash that has started runs to the end. `argon2.IDKey` takes no context.

### Defaults

`MaxConcurrent` is set when the hasher is built. Without a memory limit in the Go runtime, it is `runtime.GOMAXPROCS(0)`. Throughput gains little past the CPUs: on a 24-thread machine, 41 hashes a second with 4 in flight and 68 with 24. Since Go 1.25, `GOMAXPROCS` follows a container's CPU limit.

With a memory limit, which `GOMEMLIMIT` or `debug.SetMemoryLimit` sets, the running hashes hold at most half of it: the default is the limit divided by twice `Params.Memory`, at least 1 and at most `GOMAXPROCS`. `defaultMaxConcurrent` computes it, and `currentProcessLimits` reads `GOMAXPROCS` and the limit, with `debug.SetMemoryLimit(-1)`. The tests give `newArgon2idHasher` limits of their own, so they don't change the process's. [ADR-0019](../decisions/0019-sizing-the-password-hash-bound-to-gos-memory-limit.md) has the reasoning.

`MaxWait` is two seconds. Nothing in behemoth sets a request deadline, and net/http cancels a request's context only when the client goes away, so the context alone would let requests queue for as long as clients wait.

`[Limit]` Go doesn't set its memory limit from a container's. A container without a CPU limit sees every CPU of its host, and when its process has no memory limit either, the default can need more memory than the container has. `behemothd` reads the container's limit itself (`service/memory.go`).

A negative field is a configuration error. `New` checks it before the key manager starts its watch, which would otherwise outlive a failed `New` until its context ends.

### The error

`errs.CategoryUnavailable` is for work the system has no room for now. It maps to `503`, and `Retry-After` comes from `RetryAfter` as for a rate limit.

It is neither a rejection nor a system failure:

- `errs.IsRejection` is false, so a flow does not fire a failed point for it, and a lockout built on `auth.signIn.failed` does not count it.
- `telemetry.IsSystemFailure` is false, so a span sets `error_code` and `error_category` and is not failed.
- The router logs it at Warn as `request refused: no capacity`, not at Error. Under a burst there is one line per refused request.

### Spans

`Hash` and `Verify` start `behemoth.password.hash` and `.verify` from the caller's context, so every caller is traced under its own span. A span covers the wait and the hash. `crypto.New` passes the hasher the `Telemetry` that `Boot` gives it.

### Decoy hashes

Sign-in hashes the attempted password and throws the hash away when it refuses before checking one: an unknown email, or a user without a credential account. Sign-up does the same for a taken email. The decoy's error is returned like `Verify`'s; see *The password hashes* in [`../plugins/emailpassword.md`](../plugins/emailpassword.md).

## Invariants

- Every password hash goes through `PasswordHasher` with the operation's context. Code that calls `argon2` itself is not counted in the room.
- A decoy hash's error is returned. Dropped, a busy server answers `401` for an unknown email and `503` for a known one.
- The room is per process. Replicas don't share it, and each one's memory is bounded on its own.

## Published test vectors

`TestArgon2idHasher_ReferenceVectors` (`crypto/password_hasher_test.go`) decodes the eight Argon2id hashes of version 1.3 in the reference implementation's `src/test.c` ([phc-winner-argon2](https://github.com/P-H-C/phc-winner-argon2)), with `decodeHash`, and checks that the hasher derives each key from its password and salt. It calls `deriveKey`, not `Verify`: `Verify` peppers the password first, and the pepper's HMAC-SHA256 is checked against RFC 4231 instead ([`keys.md`](keys.md)).

RFC 9106's own vector has nothing to check here. It uses Argon2's secret and associated data inputs, for which `golang.org/x/crypto/argon2` takes no argument, and that package checks the vector in its own tests.
