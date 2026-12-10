# Container image of hypervisor-exporter (linux/amd64).
#
# Build from the repository root with BuildKit:
#
#   docker build --platform linux/amd64 -f packaging/Dockerfile \
#     --build-arg VERSION=0.5.0 \
#     --build-arg REVISION="$(git rev-parse HEAD)" \
#     --build-arg DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
#     -t hypervisor-exporter:0.5.0 .

# The build stage runs on the platform of the build host and cross-compiles
# a static linux/amd64 binary.
# The digest pins the multi-platform index of golang:1.27 (Go 1.27.4).
# Dependabot updates it.
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27@sha256:6c84d962396dfb090cedb41e7ec9e9f979888641bb159a317a2bcb11c4f99bd5 AS build

WORKDIR /src

# Download the modules first. Docker keeps this layer while go.mod and go.sum
# do not change.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

# Copy only the Go source. The build does not need the other files.
COPY cmd/ cmd/
COPY internal/ internal/

ARG VERSION=dev
ARG REVISION=
ARG DATE=

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath \
      -ldflags "-s -w \
        -X github.com/torob/hypervisor-exporter/internal/buildinfo.Version=${VERSION} \
        -X github.com/torob/hypervisor-exporter/internal/buildinfo.Revision=${REVISION} \
        -X github.com/torob/hypervisor-exporter/internal/buildinfo.Date=${DATE}" \
      -o /out/hypervisor-exporter ./cmd/hypervisor-exporter

# The final image has only the binary: no shell, no package manager and no CA
# bundle. The exporter uses only the CA files in its configuration.
FROM scratch

ARG VERSION=dev
ARG REVISION=

LABEL org.opencontainers.image.title="hypervisor-exporter" \
      org.opencontainers.image.description="Collects metrics from VMware ESXi hosts and Proxmox VE hosts" \
      org.opencontainers.image.source="https://github.com/torob/hypervisor-exporter" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}"

COPY --from=build /out/hypervisor-exporter /hypervisor-exporter

USER 65534:65534

ENTRYPOINT ["/hypervisor-exporter"]
