# hypervisor-exporter

`hypervisor-exporter` collects metrics from VMware ESXi hosts and Proxmox VE
hosts. It replaces `vmware_exporter`.

One binary has these commands:

| Command | Runs on | Type | What it does |
| --- | --- | --- | --- |
| `esxi run` | A monitoring host | Service | Reads each ESXi host directly. Serves `/metrics` for vmagent. |
| `proxmox run` | Each Proxmox host, as root in a systemd sandbox | Service | Reads the host, its VMs, the IPMI sensors, the RAID controllers and the LVM thin pools. Pushes the metrics to vmagent. |
| `validate` | Any machine | One run | Checks a configuration file. |
| `version` | Any machine | One run | Shows the version. |

A service runs until it gets `SIGTERM`. A one-run command does its work one
time and stops.

## Documents

- [Commands](docs/commands.md)
- [Configuration](docs/configuration.md)
- [Metrics](docs/metrics.md)
- Examples:
  - [ESXi, on a monitoring host](examples/esxi.yaml)
  - [Proxmox, on a Proxmox host](examples/proxmox.yaml)

## Data flow

```text
ESXi hosts  <--HTTPS 443-- esxi run <--HTTPS scrape-- vmagent --> VictoriaMetrics
                           (monitoring host)          (monitoring host)

proxmox run --HTTPS push--> vmagent --> VictoriaMetrics
(Proxmox host)              (monitoring host)
```

If `/metrics` has no TLS, the scrape uses plain HTTP. See the
[security model](#security-model).

## Security model

Each connection uses authentication. The connections to the ESXi hosts and to
the push endpoint always use TLS. The exporter has no option that turns off
TLS or the certificate check on these connections.

TLS on `/metrics` is optional. If you do not set `esxi.listen.tls_cert_file`
and `esxi.listen.tls_key_file`, `esxi run` serves `/metrics` with plain HTTP.
Then the network can see the basic auth password and the metrics. Use plain
HTTP only on a network that only vmagent can use, for example a Compose
network.

| Connection | TLS | Authentication |
| --- | --- | --- |
| vmagent to `esxi run` (`/metrics`) | Optional. With `esxi.listen.tls_cert_file` and `esxi.listen.tls_key_file`: TLS 1.3. Without them: plain HTTP. | Basic auth (`esxi.listen.username`). A client certificate is optional (`esxi.listen.client_ca_file`), only with TLS. |
| `esxi run` to an ESXi host (`/sdk`) | Yes. The exporter checks the host certificate with `esxi.ca_file`. | A local `ReadOnly` account on each host |
| `proxmox run` to the push endpoint | Yes. The exporter checks the server certificate with `proxmox.push.ca_file`. | Basic auth, with a different user for each host |

`proxmox run` runs as root, because `/dev/ipmi0`, `/dev/mapper/control` and
the RAID tools need root. To decrease the risk:

- It opens no port. It only sends to the push endpoint, after it checks the
  certificate of the endpoint.
- systemd runs it in a sandbox: a read-only file system, a limited set of
  capabilities and no new privileges. See the
  [systemd example](docs/commands.md#example-systemd-service).

## Supported platforms

| Item | Supported |
| --- | --- |
| ESXi | 7.0 and 8.0. The exporter reads each host with a local `ReadOnly` account. |
| Proxmox VE | 8 and 9 |
| Exporter binary | Linux amd64 |
| Container image | `ghcr.io/torob/hypervisor-exporter` (linux/amd64) |

## Install

Each [GitHub release](https://github.com/torob/hypervisor-exporter/releases)
has these files:

- `hypervisor-exporter-<version>-linux-amd64`: the static binary.
- `hypervisor-exporter-<version>-linux-amd64.tar.gz`: the binary, `LICENSE`
  and `README.md`.
- `SHA256SUMS`: the SHA-256 checksums of the files.

The container image is `ghcr.io/torob/hypervisor-exporter:<version>`. The tag
`latest` is the last release that is not a pre-release. The release notes show
the digest of the image.

### Check the build provenance

The release workflow signs a build provenance attestation for the binary, the
archive and the container image. To check them, download the files, then use
the GitHub CLI (`gh`) on any machine:

```sh
version=0.5.0
gh attestation verify "hypervisor-exporter-$version-linux-amd64" --repo torob/hypervisor-exporter
gh attestation verify "hypervisor-exporter-$version-linux-amd64.tar.gz" --repo torob/hypervisor-exporter
gh attestation verify "oci://ghcr.io/torob/hypervisor-exporter:$version" --repo torob/hypervisor-exporter
```

### Proxmox: binary and systemd service

Do these steps as root on each Proxmox host:

1. Download the binary and the checksums. Check the binary, then install it:

   ```sh
   version=0.5.0
   base=https://github.com/torob/hypervisor-exporter/releases/download/v$version
   curl -fLO "$base/hypervisor-exporter-$version-linux-amd64"
   curl -fLO "$base/SHA256SUMS"
   sha256sum --check --ignore-missing SHA256SUMS
   install -m 0755 "hypervisor-exporter-$version-linux-amd64" /usr/local/bin/hypervisor-exporter
   ```

2. Write these files:

   - `/etc/hypervisor-exporter/config.yaml`: the configuration (see the
     [Proxmox example](examples/proxmox.yaml)).
   - `/etc/hypervisor-exporter/push-password` (mode 0600): the push password.
   - `/etc/hypervisor-exporter/push-ca.pem`: the CA certificates of the push
     endpoint (`proxmox.push.ca_file`). Without this file, `proxmox run` stops
     with exit code 1.

   Check the configuration:

   ```sh
   hypervisor-exporter validate --config /etc/hypervisor-exporter/config.yaml
   ```

3. Install the systemd unit
   [packaging/hypervisor-exporter.service](packaging/hypervisor-exporter.service)
   and start the service:

   ```sh
   curl -fL -o /etc/systemd/system/hypervisor-exporter.service \
     "https://raw.githubusercontent.com/torob/hypervisor-exporter/v$version/packaging/hypervisor-exporter.service"
   systemctl daemon-reload
   systemctl enable --now hypervisor-exporter
   ```

Before you use the service on all hosts, do the tests in
[Example: systemd service](docs/commands.md#example-systemd-service) on each
server type.

### ESXi: container image

Run `esxi run` on a monitoring host with the container image. Use the
[Docker Compose example](docs/commands.md#example-docker-compose-service) and
set `image: ghcr.io/torob/hypervisor-exporter:<version>`. To pin the image, use
the digest from the release notes:
`image: ghcr.io/torob/hypervisor-exporter@sha256:<digest>`.

The image contains only the binary. It has no shell and no CA bundle, and it
runs as user `65534:65534`. The exporter uses only the CA files in its
configuration.

## Build

You must have Go 1.27.5 or later. Build the static binary from the repository
root:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags "-s -w \
    -X github.com/torob/hypervisor-exporter/internal/buildinfo.Version=0.5.0 \
    -X github.com/torob/hypervisor-exporter/internal/buildinfo.Revision=$(git rev-parse HEAD) \
    -X github.com/torob/hypervisor-exporter/internal/buildinfo.Date=$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  -o hypervisor-exporter ./cmd/hypervisor-exporter
```

Without `-X`, the version is `dev`. The revision and the date then come from
the VCS data that the Go tool records.

Build the container image from the repository root. You must have BuildKit
(the default builder in Docker Engine 23 and later).

```sh
docker build --platform linux/amd64 -f packaging/Dockerfile \
  --build-arg VERSION=0.5.0 \
  --build-arg REVISION="$(git rev-parse HEAD)" \
  --build-arg DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  -t hypervisor-exporter:0.5.0 .
```

## License

Apache License 2.0. See [LICENSE](LICENSE).
