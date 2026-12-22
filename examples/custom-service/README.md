# Custom build example

This example builds `behemothd`, Behemoth's standalone service, with a plugin that the official image doesn't ship. Go links a program statically, so a plugin of your own needs a build of your own: a `main.go` that adds the plugin's factory to the plugins of `behemothd` and passes the list to `service.Main`. The build keeps the configuration file and the commands of `behemothd`, which [The service](../../docs/api/service.md) describes.

## What is in the example

| File | Holds |
| --- | --- |
| `main.go` | The program: the plugins of `behemothd`, and `emaildomains`. |
| `emaildomains/` | The plugin, with its tests. |
| `config.yaml` | The configuration file of the [service example](../service/README.md), with a section for `emaildomains`. |
| `main_test.go` | A test that runs `config validate` on `config.yaml`, so that a section the program can't build fails the test. |
| `go.mod` | The module. In this repository, it takes Behemoth's modules from their folders. |
| `Dockerfile` | The image of the program, built from this folder. |

The plugin lets a user have an email address only at the domains that its section lists:

```yaml
plugins:
  emailpassword:
  emaildomains:
    allowed: [example.com]
```

It refuses a sign-up at another domain, by password or through OAuth, and a change of address to one. The client gets the status 403 and the code `email_domain_not_allowed`. Behemoth doesn't ship the plugin: it shows where a plugin of your own fits in.

## Build and check it

You need Go 1.26 or later:

```bash
cd examples/custom-service
go test ./...
go build -o custom-service .
./custom-service config validate -config config.yaml
```

`config validate` builds the plugins of the file, and ends its report with `Plugins: emaildomains, emailpassword.` The program takes the commands and the flags of `behemothd`, and its usage and its messages name it `behemothd`. To run it on a database, follow [The service](../../docs/api/service.md) with `./custom-service` in place of `behemothd`.

## Build the image

The `Dockerfile` builds the image of the program as [the image of `behemothd`](../../docs/api/service.md#build-the-image) is built: a static binary on a distroless base, run as user 65532, with `serve` as its default command. Its build context is this folder. In this repository, `go.mod` takes Behemoth's modules from folders outside it, so copy them into `vendor/` first:

```bash
cd examples/custom-service
go mod vendor
docker build -t custom-service .
docker run --rm -v "$PWD/config.yaml:/etc/behemoth/config.yaml:ro" custom-service config validate
rm -r vendor
```

Without `vendor/`, the build stops at `replacement directory ../../service does not exist`. Remove `vendor/` once the image is built: while it is there, `go build` and `go test` in this folder read Behemoth from it, and an edit in the repository doesn't reach them. A copy with a `go.mod` of its own needs no `vendor/`, since its build downloads the modules.

The image takes the commands of `behemothd`, and reads its file at `/etc/behemoth/config.yaml` unless `-config` names another. To run it with PostgreSQL, follow the [service example](../service/README.md) with this image in place of `behemothd`'s.

## Build your own

1. Copy this folder out of the repository.
2. In `main.go`, change the import of `emaildomains` to the path of your module, such as `example.com/auth/emaildomains`.
3. Replace `go.mod` with your own, and let Go find the released versions of Behemoth's modules:

   ```bash
   rm go.mod go.sum
   go mod init example.com/auth
   go mod tidy
   ```

   The `go.mod` of this folder takes Behemoth's modules from the repository, at versions that aren't released. A copy builds once a release of Behemoth includes the `service` module. Until then, build the example inside the repository.
4. Replace `emaildomains` with your plugin, in `main.go` and in `config.yaml`. Your plugin needs a `core.PluginFactory`, which [Write a factory for your own plugin](../../docs/api/configuration-files.md#write-a-factory-for-your-own-plugin) describes, and its name is the key of its section in the file.
5. Check the file, as in [Build and check it](#build-and-check-it).
6. Build the image, as in [Build the image](#build-the-image), without `go mod vendor`.

A plugin of another module goes in `main.go` the same way: `go get` its module, and add its factory to the list.

Don't write to the database in your plugin's `Init`. `config validate -database` runs it, and is meant to change nothing.
