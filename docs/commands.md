# Commands

## Synopsis

```text
hypervisor-exporter esxi run     [--config FILE] [--once] [--log-level LEVEL] [--log-format FORMAT]
hypervisor-exporter proxmox run  [--config FILE] [--once] [--log-level LEVEL] [--log-format FORMAT]
hypervisor-exporter validate     [--config FILE]
hypervisor-exporter version
```

| Command | Type |
| --- | --- |
| `esxi run`, `proxmox run` | Service. It runs until it gets `SIGTERM` or `SIGINT`. |
| `validate`, `version` | One run. It does its work one time and stops. |

## Common flags

| Flag | Default | Description |
| --- | --- | --- |
| `--config FILE` | `/etc/hypervisor-exporter/config.yaml` | The configuration file. See [configuration](configuration.md). |
| `--log-level LEVEL` | `info` | `debug`, `info`, `warn` or `error` |
| `--log-format FORMAT` | `logfmt` | `logfmt` or `json`. The logs go to stderr. |

General rules:

- Each command reads only the sections that it needs. See the table in
  [configuration](configuration.md#sections-for-each-command).
- For all commands, an unknown key, a type error or a YAML syntax error in the
  configuration file is an error. The other checks (required keys and values)
  apply only to the sections that the command needs (`validate`: all sections
  in the file).
- A usage error (an unknown command or an unknown flag) stops the command with
  exit code 1.
- The exporter never writes a password or a token to the log.
- The exporter does not reload its configuration. To apply a change, restart
  the service. This also applies to the files that the configuration names,
  for example a new TLS certificate or a new password.

## `esxi run`

Reads the ESXi hosts directly and serves the metrics on `/metrics`. It runs on
a monitoring host, for example in the same Docker Compose app as vmagent.

### Operation

1. At start, the command reads the configuration and the files that it names:
   the two password files, the CA file, and the TLS certificate and key if
   they are set. If one of them is missing or not correct, the command stops
   with exit code 1. With `--once`, the command does not read the files of the
   `/metrics` server.
2. `/metrics` always requires basic auth. TLS is optional. With
   `esxi.listen.tls_cert_file` and `esxi.listen.tls_key_file`, `/metrics`
   requires TLS 1.3. Without them, `/metrics` uses plain HTTP, and the command
   writes a `WARN` log line at start. See
   [TLS on `/metrics`](configuration.md#tls-on-metrics).
3. Every `esxi.interval`, the command reads each host in `esxi.hosts`. It reads
   up to `esxi.concurrency` hosts at the same time. Each read has the time
   limit `esxi.timeout`. A read that does not end in this time limit, plus a
   grace time of 1 s, counts as failed (timeout). The next read of that host starts only after the old read
   returns: the command skips the reads that are due before that.
4. The command keeps one session open for each host. When a session ends, the
   command logs in again.
5. At the start of a session, before the login, the command checks that the
   host is an ESXi host. If the entry in `esxi.hosts` is a vCenter Server, the
   read fails.
6. After a failed login (wrong user name or password), the command waits
   `esxi.login_backoff` before the next login to that host. This prevents a
   long account lockout on the host.
7. A failure on one host does not stop the reads on the other hosts.
   `hypervisor_collector_success{host="...", collector="esxi"}` shows the
   result for each host. See [metrics](metrics.md#exporter-health).
8. `/metrics` returns the result of the last read. A scrape does not start a
   read on the hosts, so a scrape is fast.
9. If the read of a host fails, `/metrics` keeps the samples of the last
   successful read of that host. Exactly 3 × `esxi.interval` after the end of
   that read, the command deletes them, also when no read of the host ends in
   this time. The `hypervisor_collector_*` series of the host always stay.

### Endpoint

- URL: `https://<esxi.listen.address>/metrics`. Without TLS, the URL is
  `http://<esxi.listen.address>/metrics`. The command serves no other path.
- Each request must use basic auth, with the user `esxi.listen.username` and
  the password in `esxi.listen.password_file`. The exporter compares the
  password in constant time.
- With TLS, each request must use TLS 1.3.
- If `esxi.listen.client_ca_file` is set, each request must also have a client
  certificate that this CA signed.
- The server uses only HTTP/1.1. Without TLS, it does not accept HTTP/2 over
  plain TCP (h2c). It does not compress the responses.
- The server accepts at most 64 connections at the same time.

The server checks each request in this order:

| Check | Response if the check fails |
| --- | --- |
| 1. The path is `/metrics`. | `404 Not Found`. This check comes before the auth check. |
| 2. The basic auth user and password are correct. | `401 Unauthorized`, with the header `WWW-Authenticate: Basic realm="hypervisor-exporter"` |
| 3. The method is `GET` or `HEAD`. | `405 Method Not Allowed`. This check comes after the auth check. |

- After a `404`, `401` or `405` response, the server closes the connection.
- For failed basic auth, the command writes at most one `WARN` log line each
  minute. The line contains the number of failures.

### `--once`

The command reads each host one time, writes the metrics to stdout, and stops.
It opens no port. Use it to test the account, the certificates and the network.

- The command does not read the files of the `/metrics` server
  (`esxi.listen.tls_cert_file`, `esxi.listen.tls_key_file`,
  `esxi.listen.client_ca_file` and `esxi.listen.password_file`). The
  `esxi.listen` keys stay required.
- The output uses the Prometheus text format, with `# HELP` and `# TYPE` lines
  and with no timestamps. It contains the `hypervisor_collector_*` series.

### Exit codes

| Code | Meaning |
| --- | --- |
| 0 | Stopped by `SIGTERM` or `SIGINT`. With `--once`: all hosts were read. A second `SIGTERM` or `SIGINT` stops the command at once, with the exit status of the signal. |
| 1 | Configuration error at start, or a usage error (an unknown command or flag) |
| 2 | With `--once` only: the read failed on one or more hosts |

### Example: Docker Compose service

```yaml
services:
  hypervisor-exporter:
    image: ghcr.io/torob/hypervisor-exporter:<version>
    command: ["esxi", "run", "--config", "/etc/hypervisor-exporter/config.yaml"]
    user: "65534:65534"
    read_only: true
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]
    mem_limit: 256m
    environment:
      # Limits the GC peaks after a long outage. Keep it below mem_limit.
      GOMEMLIMIT: 200MiB
    # Time for the logout from all hosts at shutdown.
    stop_grace_period: 20s
    restart: unless-stopped
    volumes:
      - ./hypervisor-exporter:/etc/hypervisor-exporter:ro
    secrets:
      - esxi-password
      - exporter-password
      - exporter-tls-cert
      - exporter-tls-key
    # No "ports": only vmagent on the Compose network reads /metrics.
```

vmagent reads the same `exporter-password` secret (see the next example). Thus
one secret serves both sides.

```yaml
# Fragment: the secrets of the Compose app.
secrets:
  esxi-password:
    file: ./secrets/esxi-password
  exporter-password:
    file: ./secrets/exporter-password
  exporter-tls-cert:
    file: ./secrets/exporter-tls-cert
  exporter-tls-key:
    file: ./secrets/exporter-tls-key
```

The container runs as user 65534. Thus this user must be able to read the
secret files on the host. Do not make them readable for all users. For
example:

```sh
chown 65534:65534 secrets/*
chmod 0400 secrets/*
```

### Example: vmagent scrape configuration

```yaml
scrape_configs:
  - job_name: esxi
    scrape_interval: 60s
    scrape_timeout: 10s
    scheme: https
    tls_config:
      ca_file: /run/secrets/exporter-ca
      server_name: hypervisor-exporter
    basic_auth:
      username: vmagent
      password_file: /run/secrets/exporter-password
    static_configs:
      - targets: ["hypervisor-exporter:9272"]
```

If `/metrics` has no TLS, use `scheme: http` and remove `tls_config`.

## `proxmox run`

Reads the Proxmox host, its VMs, the IPMI sensors, the RAID controllers and the
LVM thin pools, and pushes the metrics to vmagent. It runs on each Proxmox host
as a systemd service.

### Requirements

- Root. `/dev/ipmi0`, `/dev/mapper/control` and the RAID tools need root. Run
  the command in a systemd sandbox (see the example below).
- For `proxmox.ipmi`: the device `/dev/ipmi0` (kernel modules `ipmi_si` and
  `ipmi_devintf`). The command talks to the BMC directly through this device.
  It does not need FreeIPMI or `ipmitool`.
- For `proxmox.storage`: the RAID tool of each controller (see the table
  below).

### Operation

1. At start, the command reads the configuration, the password file and the CA
   file. If one of them is missing or not correct, the command stops with exit
   code 1. With `--once`, the command does not read the password file and the
   CA file of the push.
2. The command has up to three readers. Each reader has its own interval and
   its own timer:

   | Reader | Interval | Data |
   | --- | --- | --- |
   | `host` | `proxmox.interval` | The host, its VMs and the Proxmox storages (`lvmthin` and `dir`), from `/proc`, `/sys`, the cgroups, `/etc/pve` and the device mapper. It does not use the Proxmox API or QMP. |
   | `ipmi` | `proxmox.ipmi.interval` | The value and state of each sensor, the server power from DCMI, and the number of entries in the system event log (SEL). The reader adds a `role` label from `sensor_roles`. Only if the `proxmox.ipmi` section is set. |
   | `storage` | `proxmox.storage.interval` | The state of each RAID controller, logical drive and physical drive. Only if the `proxmox.storage` section is set. |

   The `host` reader reads the LVM thin pools directly from the device mapper,
   with the same call as `dmsetup status`. It takes no LVM locks. It gets the
   data usage, the metadata usage and the mode of each pool (`rw`, `ro` or
   `out_of_data_space`).

   The `host` reader needs `/etc/pve` (the `pve-cluster` service). If
   `/etc/pve` is not mounted, the read fails.

3. A slow reader does not delay the other readers. A read that does not end
   in the time limit of its reader, plus a grace time of 1 s, counts as
   failed (timeout), for example a
   read that waits for a hung `/etc/pve` mount. The next read of that reader
   starts only after the old read returns: the reader skips the reads that are
   due before that.
4. For each reader, the command adds these metrics:
   - `hypervisor_collector_success{collector="..."}`: 1 if the last read
     worked, 0 if it failed.
   - `hypervisor_collector_duration_seconds{collector="..."}`: the time of the
     last read.
   - `hypervisor_collector_last_success_timestamp_seconds{collector="..."}`:
     the time of the last read that worked. Use it to alert on old data.
5. If a read fails, the command keeps the samples of the last successful read
   of that reader. Exactly 3 intervals of that reader after the end of that
   read, it deletes them, also when no read of the reader ends in this time.
   The `hypervisor_collector_*` series always stay.
6. The `ipmi` reader reads the Sensor Data Repository (SDR) of the BMC at
   start and keeps it in memory. It reads the SDR again only when the SDR
   change time or the number of SDR records in the BMC changes, for example
   after a firmware update. If the BMC gives no change time, the reader reads
   the SDR again at most every 10 minutes. It keeps no cache on disk.
7. The `storage` reader finds the storage controllers from their PCI drivers in
   `/sys/bus/pci/devices/*/driver`, and selects the tool for each controller:

   | Driver | Tool |
   | --- | --- |
   | `smartpqi`, `hpsa`, with the PCI subsystem vendor HPE (`0x103c` or `0x1590`) | `proxmox.storage.ssacli_path` |
   | `megaraid_sas` | `proxmox.storage.storcli_path` |

   - A RAID controller with another driver gets the health value 3 and
     `state="unsupported driver <driver>"`. This also applies to a
     `smartpqi` or `hpsa` controller from another vendor, for example a
     Microchip/Adaptec controller, because `ssacli` cannot read it.
   - The reader skips Intel VMD devices (driver `vmd`). They are not RAID
     controllers.
   - If a controller needs a tool that is not installed, the read fails. The
     reader does not skip the controller.
   - The reader runs each tool command in its own process group. If a command
     does not end in the time limit `proxmox.storage.timeout`, the reader
     stops all processes in the group, and the read fails.
   - If a tool command stops with an exit code that is not 0, the read fails.
8. The command pushes after each read of the `host` reader ends: after a
   successful read, a failed read and a read that timed out. If no `host`
   read ends for 1.5 × `proxmox.interval` (for example, the reader waits for
   a hung `/etc/pve`), the command also pushes, so the results of the other
   readers and the `hypervisor_collector_*` series still arrive. Each push
   sends the last result of each reader in one HTTPS
   `POST` to `proxmox.push.url`: Prometheus text format, gzip, with the time of
   the push.
9. If a push fails, the command keeps the data and sends it with the next push.
   It deletes data that is older than `proxmox.push.max_buffer_age`. It keeps
   at most 16 MiB of compressed unsent data. If the unsent data is more than
   this limit, it deletes the oldest data. `hypervisor_push_dropped_total`
   counts all deleted data.
10. When the command gets `SIGTERM` or `SIGINT`, it starts no new read. If it
    has unsent data, it tries one time to send it, with the time limit
    `proxmox.push.timeout`. Then it stops.
11. The command opens no port.

### `--once`

The command runs each reader one time, writes the metrics to stdout, and stops.
It does not push.

- The command does not read the files of the push (`proxmox.push.password_file`
  and `proxmox.push.ca_file`). The `proxmox.push` keys stay required.
- The output uses the Prometheus text format, with `# HELP` and `# TYPE` lines
  and with no timestamps. It contains the `hypervisor_collector_*` series. It
  does not contain the `hypervisor_push_*` series.

### Exit codes

| Code | Meaning |
| --- | --- |
| 0 | Stopped by `SIGTERM` or `SIGINT`. With `--once`: all readers worked. A second `SIGTERM` or `SIGINT` stops the command at once, with the exit status of the signal. |
| 1 | Configuration error at start, or a usage error (an unknown command or flag) |
| 2 | With `--once` only: one or more readers failed |

### Push endpoint requirements

The push endpoint (for example vmauth in front of vmagent) must:

- Use HTTPS, with a certificate that the CA in `proxmox.push.ca_file` signed.
  The name in the certificate must match the host name in `proxmox.push.url`.
- Accept `POST` requests in the Prometheus text format, with
  `Content-Encoding: gzip` and timestamps, like vmagent
  `/api/v1/import/prometheus`.
- Use basic auth, with a different user for each Proxmox host.
- Set the `host` label from the user. Then a host cannot write metrics for
  another host.
- Return a `2xx` status when it accepts the data. For all other statuses, the
  command keeps the data and tries again.

### Example: systemd service

```ini
# hypervisor-exporter.service
# Runs "proxmox run" on a Proxmox VE host. See docs/commands.md.
[Unit]
Description=hypervisor-exporter Proxmox agent
After=network-online.target pve-cluster.service
Wants=network-online.target

[Service]
ExecStart=/usr/local/bin/hypervisor-exporter proxmox run --config /etc/hypervisor-exporter/config.yaml
# Root is necessary for /dev/ipmi0, /dev/mapper/control and the RAID tools.
User=root
# The source file must be readable only by root (mode 0600).
LoadCredential=push-password:/etc/hypervisor-exporter/push-password

# Sandbox
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
NoNewPrivileges=yes
CapabilityBoundingSet=CAP_SYS_ADMIN CAP_SYS_RAWIO
ProtectKernelModules=yes
ProtectKernelTunables=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectHostname=yes
ProtectKernelLogs=yes
RestrictNamespaces=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
LockPersonality=yes
SystemCallArchitectures=native
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6
# Do not set PrivateDevices=yes. The command needs /dev/ipmi0, the RAID
# controller devices and /dev/mapper/control.
# Do not set ProtectProc=invisible. The command reads the QEMU threads in /proc.
#
# Stricter settings. Test them with the RAID tools of each server type before
# you use them: a tool can need other device nodes or system calls.
#DevicePolicy=closed
#DeviceAllow=/dev/ipmi0 rw
#DeviceAllow=/dev/mapper/control rw
#DeviceAllow=char-megaraid_sas_ioctl rw
#DeviceAllow=char-sg rw
#SystemCallFilter=@system-service

CPUQuota=10%
MemoryMax=256M
Restart=always
RestartSec=10s

[Install]
WantedBy=multi-user.target
```

Before you use the command on all hosts, do these tests on each server type
(HPE and Supermicro):

1. Run the RAID tools in this sandbox. If a tool needs a writable path, add the
   path with `ReadWritePaths=`. If a tool needs one more capability, add it to
   `CapabilityBoundingSet=`.
2. Compare the IPMI output of `proxmox run --once` with the output of
   `ipmi-sensors` (FreeIPMI). The sensor names, the values and the health class
   (`nominal`, `warning` or `critical`) must be the same. The state text can be
   different: the exporter writes only the health class. FreeIPMI is necessary
   only for this test.

## `validate`

Checks a configuration file and stops.

- The command checks the syntax, the types, the required keys and the values of
  all sections in the file.
- An unknown key is an error.
- The command does not read the files that the configuration names
  (passwords, CA files, TLS certificate and key). Thus you can run it before
  these files exist. It does not expand `${CREDENTIALS_DIRECTORY}`.
- The command writes all errors to stderr, one error on each line. It writes
  nothing when the file is correct.

| Code | Meaning |
| --- | --- |
| 0 | The file is correct. |
| 1 | The file is not correct, or a usage error (an unknown command or flag). |

Example with the Ansible `template` module:

```yaml
- name: Write the hypervisor-exporter configuration
  ansible.builtin.template:
    src: config.yaml.j2
    dest: /etc/hypervisor-exporter/config.yaml
    mode: "0644"
    validate: /usr/local/bin/hypervisor-exporter validate --config %s
```

## `version`

Shows the version, the Git commit, the build date and the Go version, and
stops with exit code 0.
