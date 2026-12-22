# syntax=docker/dockerfile:1

# The image of behemothd, the standalone service. The service's go.mod
# replaces behemoth and its adapters with paths inside this repository, so
# build from the REPOSITORY ROOT:
#
#   docker build -f service/Dockerfile -t behemothd .
#
# The image runs behemothd as user 65532, and serve is its default command.
# It reads the file at /etc/behemoth/config.yaml unless -config names another:
#
#   docker run --rm behemothd secret generate        # print a new master secret
#   docker run --rm -v "$PWD/config.yaml:/etc/behemoth/config.yaml:ro" \
#     behemothd config validate                      # check the file
#
# docs/api/service.md has the rest: the secrets, migrate, and serve.

FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS build
WORKDIR /src

# Module files first, so the downloads are cached across source edits.
COPY go.mod go.sum ./
COPY storage/adapters/mysql/go.mod storage/adapters/mysql/go.sum storage/adapters/mysql/
COPY storage/adapters/postgres/go.mod storage/adapters/postgres/go.sum storage/adapters/postgres/
COPY storage/adapters/redis/go.mod storage/adapters/redis/go.sum storage/adapters/redis/
COPY telemetry/adapters/otel/go.mod telemetry/adapters/otel/go.sum telemetry/adapters/otel/
COPY service/go.mod service/go.sum service/
RUN --mount=type=cache,target=/go/pkg/mod \
    cd service && go mod download

COPY . .
# The build runs on the builder's platform and compiles for the image's, so an
# arm64 image builds without emulation. Without cgo the binary is static: the
# PostgreSQL and MySQL drivers are pure Go.
ARG TARGETOS TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    cd service && CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/behemothd ./cmd/behemothd

# The base has the CA certificates, the time zones, and the user 65532, and
# no shell. There is no HEALTHCHECK, which Docker runs as a command in the
# container: Kubernetes probes /healthz and /readyz over HTTP.
FROM gcr.io/distroless/static-debian12:nonroot
LABEL org.opencontainers.image.title="behemothd" \
      org.opencontainers.image.description="Behemoth, run as a service from a configuration file" \
      org.opencontainers.image.source="https://github.com/go-behemoth/behemoth" \
      org.opencontainers.image.licenses="MIT"
COPY --from=build /out/behemothd /behemothd
COPY LICENSE.txt /LICENSE.txt
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/behemothd"]
CMD ["serve"]
