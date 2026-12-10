# Configuration

The configuration is one YAML file. The default path is
`/etc/hypervisor-exporter/config.yaml`. Use `--config` for another path.

## General rules

- An unknown key is an error.
- A duration uses the Go format, for example `30s`, `15m` or `1h`.
- A path must be absolute. A path that starts with `${CREDENTIALS_DIRECTORY}/`
  counts as absolute.
- This is the only configuration file. It contains no secrets, so it can have
  mode `0644`. Passwords and TLS keys are in separate secret files, which the
  `*_file` keys name.
- In a `*_file` key, the exporter expands only `${CREDENTIALS_DIRECTORY}`. It
  does not expand other variables. systemd sets this variable for a service
  that uses `LoadCredential`. If a path uses the variable and the variable is
  not set, the command stops with exit code 1.
- The exporter removes one newline at the end of a password file. If the
  password file is then empty, this is an error.
- File limits. A file that does not obey these limits is an error:

  | File | Limits |
  | --- | --- |
  | The configuration file | A regular file, at most 1 MiB |
  | A password file (`*password_file`) | A regular file, at most 4 KiB |
  | A CA file (`esxi.ca_file`, `esxi.listen.client_ca_file`, `proxmox.push.ca_file`) | At most 1 MiB. At least one certificate. Each `CERTIFICATE` block must parse: a bad block is an error. |

  `validate` reads no named file, so it checks only the configuration file.
- The exporter adds no site or environment label. To add one, use vmagent,
  for example `-remoteWrite.label=datacenter=dc1`.

## Top-level keys

| Key | Description |
| --- | --- |
| `sensor_roles` | Rules that add a `role` label to sensors |
| `esxi` | Settings of `esxi run` |
| `proxmox` | Settings of `proxmox run` |

## Sections for each command

| Command | Required | Optional |
| --- | --- | --- |
| `esxi run` | `esxi` | `sensor_roles` |
| `proxmox run` | `proxmox` | `sensor_roles` |
| `validate` | `esxi` or `proxmox`, or both | `sensor_roles` |

For all commands, an unknown key, a type error or a YAML syntax error is an
error in all sections. The other checks (required keys and values) apply only
to the sections that the command needs. `validate` does these checks on all
sections in the file. `--once` uses the same rules: the `listen` and `push`
keys stay required, but `--once` does not read the files that they name.

## Timeouts

Each timeout key has an interval key:

| Timeout | Interval | Stated default |
| --- | --- | --- |
| `esxi.timeout` | `esxi.interval` | `30s` |
| `proxmox.push.timeout` | `proxmox.interval` | `10s` |
| `proxmox.ipmi.timeout` | `proxmox.ipmi.interval` | `30s` |
| `proxmox.storage.timeout` | `proxmox.storage.interval` | `120s` |

- If you do not set a timeout, its value is the smaller of the stated default
  and half of the interval. For example, with `proxmox.interval: 10s`, the
  default `proxmox.push.timeout` is `5s`.
- If you set a timeout, it must be less than its interval. Otherwise, this is
  an error.

## `sensor_roles`

A list of rules. The exporter compares each sensor with the rules in order. The
first rule that matches gives the `role` label. A sensor that matches no rule
gets no `role` label.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `match` | Regular expression (RE2) | Required | Must match the full sensor name. The exporter uses the expression as `^(?:<match>)$`, so a match of only a part of the name is not a match. |
| `sensor_type` | String | All types | Limits the rule to one sensor type: `temperature`, `fan`, `voltage`, `current`, `power` or `other`. See [sensor types](metrics.md#sensor-types). |
| `role` | String | Required | The value of the `role` label. Use only lowercase letters (`a` to `z`), digits and `_`. Another character is an error. |

The sensor names come from the server vendor. Before you write the rules, read
the names: on ESXi, run `hypervisor-exporter esxi run --once`. On Proxmox, run
`hypervisor-exporter proxmox run --once`.

The rules compare the name in the `sensor` label. If a name occurs more than
one time in the sensors of a host, the second name has the suffix ` #2`, the
third ` #3`, and so on. See [labels](metrics.md#labels).

## `esxi`

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `listen.address` | String | `:9272` | Address and port of `/metrics` |
| `listen.tls_cert_file` | Path | Not set | PEM file with the server certificate of `/metrics`. Add the intermediate CA certificates after the server certificate. Set it together with `listen.tls_key_file`. See [TLS on `/metrics`](#tls-on-metrics). |
| `listen.tls_key_file` | Path | Not set | PEM file with the private key of the server certificate. Set it together with `listen.tls_cert_file`. |
| `listen.client_ca_file` | Path | Not set | PEM file with CA certificates. If it is set, each request must also have a client certificate that one of these CAs signed. You can set it only with `listen.tls_cert_file` and `listen.tls_key_file`. |
| `listen.username` | String | Required | The basic auth user of `/metrics` |
| `listen.password_file` | Path | Required | The file with the password of `listen.username`. vmagent can read the same file. |
| `hosts` | List of strings | Required | The ESXi hosts. An entry is `host`, `host:port`, an IPv6 address, `[ipv6]` or `[ipv6]:port`, for example `esxi01.example.com`, `esxi01.example.com:8443`, `2001:db8::10` or `[2001:db8::10]:8443`. The default port is 443. The exporter connects to `https://<host>:<port>/sdk`. The `host` label is the entry as written. An entry can be in the list only one time. Each entry must be an ESXi host, not a vCenter Server. The first read checks this: for a vCenter Server, the read fails. |
| `username` | String | Required | The local `ReadOnly` account on each host |
| `password_file` | Path | Required | The file with the password of `username` |
| `ca_file` | Path | Required | PEM file with the CA certificates that the exporter uses to check the host certificates. The name in a host certificate must match the host of the entry in `hosts`, without the port and without brackets. |
| `interval` | Duration | `60s` | Time between two reads of a host. Minimum: `20s`, the ESXi realtime interval. |
| `timeout` | Duration | The smaller of `30s` and half of `interval` | Time limit for one read of one host. Must be less than `interval`. See [timeouts](#timeouts). |
| `concurrency` | Integer | `8` | Maximum number of hosts that the exporter reads at the same time. Range: 1 to 64. |
| `login_backoff` | Duration | `15m` | Wait time after a failed login, before the next login to that host. Use a value that is equal to or more than `Security.AccountUnlockTime` on the hosts (default 900 s). Minimum: `1m`. |

To check the CA file and the host name, run this command on the monitoring
host:

```sh
openssl s_client -connect esxi01.example.com:443 -CAfile esxi-ca.pem -verify_hostname esxi01.example.com </dev/null
```

The output must contain `Verify return code: 0 (ok)`.

### TLS on `/metrics`

| `listen.tls_cert_file` and `listen.tls_key_file` | `/metrics` uses |
| --- | --- |
| Both set | HTTPS, with TLS 1.3 only |
| Neither set | Plain HTTP |
| Only one set | This is an error. |

- Basic auth is always required.
- With plain HTTP, the network can see the basic auth password and the
  metrics. Use plain HTTP only on a network that only vmagent can use, for
  example a Compose network.
- With plain HTTP, `listen.client_ca_file` is an error.
- At start, `esxi run` writes a `WARN` log line if it uses plain HTTP.

## `proxmox`

The `push` section is required. The `ipmi` and `storage` sections are optional.
If a section is not set, `proxmox run` does not do that read.

| Key | Type | Default | Description |
| --- | --- | --- | --- |
| `node` | String | The short host name | The value of the `host` label. It is also the default push user. |
| `interval` | Duration | `30s` | Time between two reads of the host and its VMs. The command pushes after each of these reads. Minimum: `10s`. |
| `push.url` | URL | Required | The push endpoint. It must use `https`. A URL with a user name or a password in it (`https://user:password@...`) is an error. Use `push.username` and `push.password_file`. |
| `push.username` | String | The value of `node` | The basic auth user |
| `push.password_file` | Path | Required | The file with the password of `push.username` |
| `push.ca_file` | Path | Required | PEM file with the CA certificates that the exporter uses to check the push endpoint certificate |
| `push.timeout` | Duration | The smaller of `10s` and half of `interval` | Time limit for one push. Must be less than `interval`. See [timeouts](#timeouts). |
| `push.max_buffer_age` | Duration | `10m` | The exporter keeps unsent data up to this age, and deletes older data. `0s` keeps no unsent data. Maximum: `1h`. The exporter also keeps at most 16 MiB of compressed unsent data. If the unsent data is more than this limit, the exporter deletes the oldest data. `hypervisor_push_dropped_total` counts all deleted data. |
| `ipmi` | Section | Not set | Settings of the IPMI reader |
| `ipmi.interval` | Duration | `60s` | Time between two IPMI reads. Minimum: `30s`. |
| `ipmi.timeout` | Duration | The smaller of `30s` and half of `ipmi.interval` | Time limit for one IPMI read: all sensors, the power and the SEL. Must be less than `ipmi.interval`. See [timeouts](#timeouts). |
| `storage` | Section | Not set | Settings of the storage reader, which reads the RAID controllers. The thin pools do not need this section. |
| `storage.interval` | Duration | `10m` | Time between two storage reads. Minimum: `1m`. |
| `storage.timeout` | Duration | The smaller of `120s` and half of `storage.interval` | Time limit for each RAID tool command. Must be less than `storage.interval`. See [timeouts](#timeouts). |
| `storage.ssacli_path` | Path | `/usr/sbin/ssacli` | HPE Smart Array tool |
| `storage.storcli_path` | Path | `/opt/MegaRAID/storcli/storcli64` | Broadcom MegaRAID tool |

To use the default values of a section, write an empty section, for example
`ipmi: {}`.
