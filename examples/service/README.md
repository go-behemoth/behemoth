# Service example

This example runs `behemothd`, Behemoth's standalone service, from its image: with PostgreSQL and Redis under Docker Compose, and on Kubernetes. It has no Go code: a configuration file sets the service up, and the secrets are files. [The service](../../docs/api/service.md) describes the file and the commands.

## What is in the example

| File | Holds |
| --- | --- |
| `config.yaml` | The configuration file: email and password sign-in on PostgreSQL, with Redis. |
| `compose.yaml` | PostgreSQL, Redis, the migration, and the service. The image is built from `service/Dockerfile`. |
| `kubernetes/` | The manifests for Kubernetes, for `kubectl apply -k`. |

## Run it with Docker Compose

You need Docker with Compose. You don't need Go.

1. Name your user and group in `.env`, and build the image:

   ```bash
   cd examples/service
   printf 'HOST_UID=%s\nHOST_GID=%s\n' "$(id -u)" "$(id -g)" > .env
   docker compose build
   ```

   The files you mount keep the owner and the mode they have on your machine, and the service refuses a secret that other users can read. The service runs as your user, so it can read the secrets you make next.

2. Make the secrets: the master secret, in a directory with a file for each version and a file named `current`, the database's connection string, and the URL of Redis:

   ```bash
   (umask 077
    mkdir -p secrets/behemoth
    docker compose run --rm --no-deps serve secret generate > secrets/behemoth/1
    echo 1 > secrets/behemoth/current
    echo 'postgres://behemoth:behemoth@db:5432/behemoth?sslmode=disable' > secrets/database-dsn
    echo 'redis://:behemoth@redis:6379/0' > secrets/redis-url)
   ```

   Keep `secrets/` for as long as you keep the database. Behemoth derives every key it uses from the master secret, including the one that hashes the passwords, so without it nobody can sign in.

3. Start it:

   ```bash
   docker compose up -d
   ```

   Compose starts four services:

   1. `db`: PostgreSQL 18.
   2. `redis`: Redis 8, for the rate-limit counters and a copy of each session.
   3. `migrate`: a job that runs `behemothd migrate -confirm`, which creates the tables that the file's plugins need, and exits. `docker compose logs migrate` shows what it applied.
   4. `serve`: the service, on port 8080. It starts once the job has succeeded and Redis answers.

4. Sign up and sign in:

   ```bash
   curl -X POST localhost:8080/api/auth/sign-up/email -H 'Content-Type: application/json' \
     -d '{"email":"ada@example.com","password":"correct horse battery staple"}'

   curl -i -X POST localhost:8080/api/auth/sign-in/email -H 'Content-Type: application/json' \
     -d '{"email":"ada@example.com","password":"correct horse battery staple"}'
   ```

   The sign-in sets the session cookie. `curl localhost:8080/readyz` answers `{"status":"ok"}` while the service can read its database and Redis.

5. Stop it:

   ```bash
   docker compose down      # keeps the database
   docker compose down -v   # also deletes it
   ```

`PORT`, in your environment or in `.env`, sets the port on your machine. The default is `8080`.

## Change the configuration

The service reads `config.yaml` when it starts. Edit the file, such as to add `username:` under `plugins`, then check it, and run the migration and the service again:

```bash
docker compose run --rm --no-deps serve config validate
docker compose up -d --force-recreate migrate serve
```

`migrate` applies what the new plugins need, and Compose then replaces the service. Without `--force-recreate`, Compose runs the job again and leaves the service running with the old file, since the file's content isn't part of the service's definition. A change that could lose data, such as a column that a removed plugin leaves behind, stops the migration with a question: [Answer a question](../../docs/api/service.md#answer-a-question) says how to answer it.

To run without Redis, remove the `key_value` section from `config.yaml`, and from `compose.yaml` the service `redis` and its entry under `depends_on`. The counters and the sessions are then in the database alone. [Keep counters and sessions in Redis](../../docs/api/service.md#keep-counters-and-sessions-in-redis) says what the service does while Redis is down.

`config.yaml` sets `router.carrier.cookie_insecure`, since a browser drops a `Secure` cookie on `http://localhost`. Behind TLS, set `base_url` to the https address and remove the key.

## Run it on Kubernetes

The manifests in `kubernetes/` have no database. They read your database's connection string from a Secret. They don't use Redis: to add yours, put its URL in a Secret, mount it as `kubernetes/deployment.yaml` mounts the connection string, and add a `key_value` section to `kubernetes/shared/config.yaml`.

| Folder | Holds |
| --- | --- |
| `kubernetes/` | The Deployment, with two replicas and the probes, and its Service on port 80. |
| `kubernetes/migrate/` | The migration Job, which runs `behemothd migrate -confirm`. |
| `kubernetes/migrate-review/` | The same Job without `-confirm`. It prints the next migration and its SQL, and changes nothing. |
| `kubernetes/shared/` | The configuration file, `config.yaml`, which becomes a ConfigMap, and the name of the image. |

1. Push the image to your registry, and name it under `images` in `kubernetes/shared/kustomization.yaml`. A local cluster can take the local build instead, such as with `kind load docker-image behemothd:local`.

2. Set `router.base_url` in `kubernetes/shared/config.yaml` to the address that your Ingress or Gateway serves. Behind one, also set `router.trusted_proxies` to the addresses of its pods. Without it, the rate limits take every request for one of the proxy's, and count all the clients together.

3. Create the two Secrets, the master secret and the connection string:

   ```bash
   (umask 077
    docker run --rm behemothd secret generate > 1
    echo 'postgres://user:password@your-database:5432/behemoth' > dsn)
   kubectl create secret generic behemothd-secrets --from-file=1 --from-literal=current=1
   kubectl create secret generic behemothd-database --from-file=dsn
   rm 1 dsn
   ```

   The pods mount them with `defaultMode: 0440` and `fsGroup: 65532`, so the service can read them and other users can't. [Mount a Secret on Kubernetes](../../docs/api/secrets.md#mount-a-secret-on-kubernetes) explains both, and how to rotate the master secret.

4. Read the migration before you apply it:

   ```bash
   kubectl apply -k kubernetes/migrate-review
   kubectl wait --for=condition=complete job/behemothd-migrate-review --timeout=5m
   kubectl logs job/behemothd-migrate-review
   kubectl delete -k kubernetes/migrate-review
   ```

5. Apply the migration, then the service:

   ```bash
   kubectl delete job behemothd-migrate --ignore-not-found
   kubectl apply -k kubernetes/migrate
   kubectl wait --for=condition=complete job/behemothd-migrate --timeout=5m
   kubectl apply -k kubernetes
   kubectl rollout status deployment/behemothd
   ```

   The service refuses to start on a database that lacks a table it needs, so the Job runs first. Kubernetes can't change a Job that exists, so the first command deletes the one of the last rollout.

Run steps 4 and 5 again for each rollout: a new image, or an edit of `kubernetes/shared/config.yaml`. The ConfigMap's name ends in a hash of the file, so an edit gives the Deployment a new name to mount, and `kubectl apply` rolls the pods. The service reads its file only when it starts.

On `SIGTERM`, a pod keeps serving for the `shutdown_delay` of its file, five seconds, while Kubernetes stops sending it requests, and then stops within `shutdown_timeout`. `terminationGracePeriodSeconds` is 20, above the two together.

`scripts/kubernetes_example.sh`, at the root of the repository, runs these steps in a kind cluster with PostgreSQL, and checks that the service serves. CI runs it.
