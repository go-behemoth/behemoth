# The service: image and examples

This page holds the decisions about the container image, its test, and the examples that deploy it: Compose, Kubernetes, and a custom build.

## The image is a static binary on distroless

**Context:** The image is what most operators run. It needs the CA certificates for the outbound calls over HTTPS, and a user that isn't root. `service/go.mod` replaces the root module and three adapters with paths in the repository, so the build needs the repository as its context.

**Decision:**

- The build stage runs on the builder's platform and compiles with `GOOS` and `GOARCH` set to the image's. An arm64 image then builds in seconds, without QEMU. Both drivers are pure Go, so the binary is static with `CGO_ENABLED=0`.
- The final stage is `gcr.io/distroless/static-debian12:nonroot`, as in `examples/init`. It has the certificates, the time zones, and the user 65532, and no shell or package manager. `USER 65532:65532` is numeric, so Kubernetes can check `runAsNonRoot` without reading `/etc/passwd`.
- The image has no `HEALTHCHECK`. Docker runs one as a command inside the container, which has no shell and no HTTP client, and Kubernetes ignores it. Kubernetes probes `/healthz` and `/readyz` over HTTP.
- The tags float: `golang:1.26-bookworm` builds with the newest patch release of Go 1.26, so a build picks up a security fix of the standard library without a change here. Pinning a digest would make the build reproducible, and every fix would then wait for a pull request from Dependabot. Its `docker` entry proposes the next minor release of Go.
- `Dockerfile.dockerignore` leaves out the modules the binary doesn't import, the docs, and the tests, so an edit there doesn't rebuild the image. `plugins/adapters/nethttp` is a package of the root module, and stays in.
- The image holds `LICENSE.txt`, and none of the licenses of the dependencies: L91 in `docs/ongoing.md`.

## The image test mounts the files with the group of the test's user

**Context:** `tests/image` mounts the file and the secrets from a temporary directory. A bind mount keeps the files' owner from the host, the test's user, and the image runs as 65532. `secretsource` refuses a secret that other users can read, so mode 0444 isn't an option.

**Decision:** the files have mode 0440 and the directory of the master secret 0750, and the container gets the group of the test's process with `GroupAdd`. User 65532 then reads the files through the group, as with `fsGroup` on Kubernetes, and the image keeps its user. Running the container as the test's user would work too, and would leave the image's `USER` untested. Without the group, the test fails at the first start, on `config.yaml`.

## The Compose example runs the service as the owner of the secrets

**Context:** `examples/service` mounts `./secrets` from the developer's machine. A bind mount keeps the files' owner and mode, `secretsource` refuses a secret that other users can read, and the image runs as 65532.

**Options considered:**

- *`chown` to 65532.* It takes root on the host, and the developer can't read the files afterwards.
- *Mode 0440 and the developer's group through `group_add`,* as `tests/image` does. It takes the group's number, and a `chmod` after each new file.
- *The developer's user and group through `user:`.* It takes both numbers, which the README writes into `.env` as `HOST_UID` and `HOST_GID`. The files keep the mode that `umask 077` gives them, as in [Make the secrets](../../api/service.md#make-the-secrets).

**Decision:** `user:`. The names aren't `UID` and `GID`: bash holds `UID` as a read-only variable, so a CI step couldn't set it. A missing `.env` stops Compose with a message that points to the README.

The service reads its file at the start, and Compose recreates a container only when its definition changes. The README restarts the service after an edit of `config.yaml` with `up -d --force-recreate migrate serve`, which runs the migration first. A plain `up -d` runs the job again and leaves the service on the old file.

## The Kubernetes example

The migration runs as a Job, applied and waited for before the Deployment:

- The layout is three kustomizations and a component. `kubernetes/` holds the Deployment and the Service, `migrate/` the Job, and `migrate-review/` the Job without `-confirm`, under the suffix `-review`. `shared/` is the component that they include: the ConfigMap and the image. Both kustomizations then name the same ConfigMap. The review can't be a folder inside `migrate/`, since kustomize refuses a kustomization that includes its own parent.
- A Job can't change once it exists, and applying the same Job again runs nothing. The README deletes the one of the last rollout before it applies the next.
- `configMapGenerator` ends the ConfigMap's name in a hash of the file, chosen by the user on 2026-12-22. An edit changes the pod template, so `kubectl apply` rolls the pods. With a plain ConfigMap, the pods would keep the old file until a `kubectl rollout restart`.
- The pods run as 65532 with `fsGroup: 65532`, and mount the Secrets with `defaultMode: 0440`, whole and without `subPath`, so that a new version of the master secret reaches them. The root filesystem is read-only, the capabilities are dropped, and the service account's token isn't mounted.
- The file sets `shutdown_delay: 5s`, for the time Kubernetes takes to stop sending requests to a stopping pod. `terminationGracePeriodSeconds` is 20, above the delay and `shutdown_timeout` together.
- The memory limit, 512 MiB, sizes the password hashes and `GOMEMLIMIT` through `fitMemory`. There is no CPU limit.
- The example has no database and no Ingress. `scripts/kubernetes_example.sh` starts PostgreSQL in its kind cluster.

## kind runs the Kubernetes example in the job that builds the image

**Context:** The manifests' usual mistakes show only when they run: a Secret's mode, `fsGroup`, a probe's path, a read-only filesystem. A schema check wouldn't see them.

**Decision:** `scripts/kubernetes_example.sh` runs the README's steps in a kind cluster, chosen by the user on 2026-12-22, and checks the result: the review prints SQL, no pod of the service restarts, the probes, a sign-up and a sign-in through a port-forward, and a deleted pod whose log ends with `stopped`. Since 2026-12-26, it also runs four scenarios of `tests/lab` against both pods, through a Service with a port on the node. CI runs it in the job `test-image`, after the image is built, and not in a job of its own that would build the image again. The script reads a kubeconfig of its own, so a local run never changes the current context or touches another cluster. GitHub's Ubuntu images have kind and kubectl.

## The custom build's image is built from its folder

**Context:** `examples/custom-service` is meant to be copied out of the repository, and its Dockerfile with it. Its `go.mod` takes Behemoth's modules from the repository's folders with `replace` lines, which point outside the example's folder, so a build whose context is that folder can't read them.

**Decision:** the Dockerfile is the one that a copy uses, with the folder as its context, chosen by the user on 2026-12-22. In the repository, `go mod vendor` first copies the replaced modules into `vendor/`, which git ignores, and `go build` reads them from there. A copy has a `go.mod` of its own, and its build downloads the modules. With the repository root as the context, as in `service/Dockerfile`, a copy would also have to change the Dockerfile's `COPY` lines.

- The Dockerfile copies the folder and builds in one step. A layer that only runs `go mod download` would fail in the repository on the `replace` paths, so the module cache is a cache mount, and a rebuild downloads only what changed.
- The rest follows `service/Dockerfile`: the cross-compiled static binary, `static-debian12:nonroot`, user 65532, and `serve` as the default command.
- The folder holds no license, so the image has none, not even Behemoth's: L91 in `docs/ongoing.md`.
- CI builds the image in the job `test-image`, after `go mod vendor`, and runs `config validate` on the example's file with it, chosen by the user on 2026-12-22. That fails when the plugin isn't in the binary or its section doesn't decode. A sign-up through the plugin, in `tests/image`, would also show that its hook runs, for the cost of another container test. The plugin's tests cover the hook, and a run by hand on PostgreSQL showed the 403.
- The build in CI has no layer cache: its context holds the vendored modules, so a change anywhere in Behemoth compiles it again.
