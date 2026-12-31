# syntax=docker/dockerfile:1

# The image of this example's program: behemothd with the plugin
# emaildomains. The build context is this folder:
#
#   docker build -t custom-service .
#
# In this repository, go.mod takes Behemoth's modules from folders outside
# this one, which the build can't read. Copy them into vendor/ first:
#
#   go mod vendor
#   docker build -t custom-service .
#   rm -r vendor
#
# While vendor/ is there, go build and go test in this folder read Behemoth
# from it, so an edit in the repository doesn't reach them.
#
# A copy of this example with a go.mod of its own, as README.md describes,
# needs no vendor/: the build downloads the modules.
#
# The image runs the program as user 65532, and serve is its default command.
# It reads the file at /etc/behemoth/config.yaml unless -config names another.

FROM --platform=$BUILDPLATFORM golang:1.27-bookworm AS build
WORKDIR /src

# The build copies the folder and compiles in one step: a layer that only
# downloads the modules would fail in this repository, where go.mod names
# folders outside the build context. The module cache is a cache mount, so a
# rebuild downloads only what changed.
COPY . .
# The build runs on the builder's platform and compiles for the image's, so an
# arm64 image builds without emulation. Without cgo the binary is static: the
# PostgreSQL and MySQL drivers are pure Go.
ARG TARGETOS TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/custom-service .

# The base has the CA certificates, the time zones, and the user 65532, and
# no shell.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/custom-service /custom-service
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/custom-service"]
CMD ["serve"]
