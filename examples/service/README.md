# Service example

This example runs `behemothd`, Behemoth's standalone service, from its image, with PostgreSQL under Docker Compose. It has no Go code: `config.yaml` sets the service up, and the secrets are files in `secrets/`. [The service](../../docs/api/service.md) describes the file and the commands.

## What is in the example

| File | Holds |
| --- | --- |
| `config.yaml` | The configuration file: email and password sign-in on PostgreSQL. |
| `compose.yaml` | PostgreSQL, the migration, and the service. The image is built from `service/Dockerfile`. |

## Run it with Docker Compose

You need Docker with Compose. You don't need Go.

1. Name your user and group in `.env`, and build the image:

   ```bash
   cd examples/service
   printf 'HOST_UID=%s\nHOST_GID=%s\n' "$(id -u)" "$(id -g)" > .env
   docker compose build
   ```

   The files you mount keep the owner and the mode they have on your machine, and the service refuses a secret that other users can read. The service runs as your user, so it can read the secrets you make next.

2. Make the secrets: the master secret, in a directory with a file for each version and a file named `current`, and the database's connection string:

   ```bash
   (umask 077
    mkdir -p secrets/behemoth
    docker compose run --rm --no-deps serve secret generate > secrets/behemoth/1
    echo 1 > secrets/behemoth/current
    echo 'postgres://behemoth:behemoth@db:5432/behemoth?sslmode=disable' > secrets/database-dsn)
   ```

   Keep `secrets/` for as long as you keep the database. Behemoth derives every key it uses from the master secret, including the one that hashes the passwords, so without it nobody can sign in.

3. Start it:

   ```bash
   docker compose up -d
   ```

   Compose starts three services:

   1. `db`: PostgreSQL 18.
   2. `migrate`: a job that runs `behemothd migrate -confirm`, which creates the tables that the file's plugins need, and exits. `docker compose logs migrate` shows what it applied.
   3. `serve`: the service, on port 8080. It starts once the job has succeeded.

4. Sign up and sign in:

   ```bash
   curl -X POST localhost:8080/api/auth/sign-up/email -H 'Content-Type: application/json' \
     -d '{"email":"ada@example.com","password":"correct horse battery staple"}'

   curl -i -X POST localhost:8080/api/auth/sign-in/email -H 'Content-Type: application/json' \
     -d '{"email":"ada@example.com","password":"correct horse battery staple"}'
   ```

   The sign-in sets the session cookie. `curl localhost:8080/readyz` answers `{"status":"ok"}` while the service can read its database.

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

`config.yaml` sets `router.carrier.cookie_insecure`, since a browser drops a `Secure` cookie on `http://localhost`. Behind TLS, set `base_url` to the https address and remove the key.
