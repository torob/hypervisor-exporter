# Implementation notes

These notes come from a prototype: the full spec was implemented two times
(Go and Rust), both versions gave identical output, and both were measured. The
prototype is deleted. This file keeps the facts that apply to the real
implementation. Where this file is more exact than the other documents, use
this file, and then update the other documents.

## 1. Language and libraries

Use Go with `github.com/vmware/govmomi`.

Measured on a 12 vCPU VM, each exporter pinned to 2 CPUs, against simulators:

| Measurement | Go + govmomi | Go, own SOAP parser | Rust, own SOAP parser |
| --- | ---: | ---: | ---: |
| `proxmox run`, 100 VMs: CPU for each read and push | 25-30 ms | same | 29-32 ms |
| `proxmox run`, 100 VMs: RSS | 21.5 MiB | same | 14 MiB |
| `proxmox run`: RSS peak after 8 min without push | 51 MiB | same | 35-37 MiB |
| `esxi run`, 64 hosts x 20 VMs, read every 20 s: CPU | 10 % of one core | 1.7 % | 2.5 % |
| `esxi run`, 64 hosts x 20 VMs: RSS | 78 MiB | 114 MiB | 59 MiB |
| Clean build | 15 s | | 79 s |
| Binary | 15 MiB, static | | 7 MiB, dynamic |
| Dependencies | 4 modules | | 160 crates |

- 87 % of the CPU of `esxi run` is the govmomi XML decoder (it uses
  reflection) and the GC work that it causes. The exporter code is 1 %.
- With `esxi.interval: 60s`, 64 hosts cost about 3.4 % of one core with
  govmomi. This is acceptable. If it becomes a problem, replace only the decode
  of `RetrievePropertiesEx` and `QueryPerf` with a streaming parser (this gave
  6 times less CPU, but more memory and about 2,600 more lines).
- `proxmox run` stays far below `MemoryMax=256M` and `CPUQuota=10%`.
- A read of 100 VMs takes about 20 ms; 300 VMs about 60 ms; 400 VMs with 15
  threads each about 60 ms.

## 2. Spec problems to fix

1. Decided. `push.timeout` (default `10s`) had to be less than
   `proxmox.interval` (minimum `10s`), so `interval: 10s` without an explicit
   `push.timeout` was not valid. Now one rule applies to all four timeouts
   (`esxi.timeout` `30s`, `push.timeout` `10s`, `ipmi.timeout` `30s`,
   `storage.timeout` `120s`): the default is the smaller of the stated default
   and half of the interval. An explicit timeout must be less than its
   interval. `push.max_buffer_age` has the maximum `1h`. See
   [configuration](configuration.md#timeouts).
2. Decided. Real ESXi has no `mem.zipped.average`. Use `mem.zipped.latest`.
   `metrics.md` has this change.
3. Decided. `hardwareStatusInfo` uses capitalized status keys (`Green`,
   `Yellow`, `Red`). Sensor `healthState` keys are lowercase. Compare the keys
   without case. The `state` text that the exporter makes is lowercase: ESXi
   (`green`, `yellow`, `red`, `gray`, `unknown`), IPMI (`nominal`, `warning`,
   `critical`, `no reading`), thin pool (`rw`, `ro`, `out_of_data_space`,
   `fail`, `missing`), `dir` storage (`ok`, `missing`, `not_mounted`,
   `not_responding`). RAID
   states keep the exact text of the tool. See
   [health values](metrics.md#health-values).
4. Decided. The format of `HostNumericSensorInfo.timeStamp` on real hosts is
   not checked. Parse RFC 3339. If it does not parse, write no timestamp
   series. `metrics.md` has this change.
5. Open. Check `mem.zipped.latest` and the counter instances on a real host
   before the release.
6. Decided. The host boot time comes from `sys.uptime.latest`, not from
   `runtime.bootTime`. `hostd` keeps the clock time at boot in
   `runtime.bootTime` and does not change it when the clock changes later. A
   real host whose clock showed 2001-01-01 at boot reported
   `2001-01-01T00:58:03Z`, but `now - uptime` gave 2026-03-31. The Proxmox
   reader uses `btime`, which the Linux kernel changes with the clock, so both
   platforms now have the same meaning. The VM boot time still comes from
   `runtime.bootTime`. See [counters](#counters).

## 3. General behavior

- `validate`: an unknown key, a type error or a YAML syntax error is an error
  for all commands. The value checks apply only to the sections that the
  command needs (`validate`: all sections in the file). Print all errors, one
  for each line. Print nothing when the file is correct.
- `validate` does not expand `${CREDENTIALS_DIRECTORY}` and reads no named
  file. A path that starts with `${CREDENTIALS_DIRECTORY}/` counts as
  absolute.
- An empty password file (after the removal of one trailing newline) is an
  error. A push URL with a user name or password in it is an error.
- `sensor_roles[].match` is anchored: `^(?:<re>)$`. `role` uses only
  lowercase letters, digits and `_`.
- `--once` uses the same configuration rules: the `listen` keys (`esxi run`)
  and the `push` keys (`proxmox run`) stay required. `--once` only does not
  read the files that they name.
- `hypervisor_collector_*` series start after the first read of the host or
  reader. `last_success_timestamp` has no series before the first successful
  read, and its value is the end time of that read.
- `hypervisor_esxi_login_backoff` is always written for each host (0 or 1).
- On a read error, keep the samples of the last successful read and set
  `hypervisor_collector_success` to 0. Delete these samples exactly 3
  intervals of that host or reader after the end of the last successful read.
  A timer does this, so the delete also occurs when no read ends (a read that
  hangs). The `hypervisor_collector_*` series always stay. A reader fails only
  when the whole read fails. A single object that disappears (a VM that stops
  during the read) or a missing optional file is skipped without an error.
- A usage error (an unknown command or flag) gives exit code 1.
- Time limits: `host` reader = `proxmox.interval`; `ipmi` = `ipmi.timeout`;
  `storage`: only the limit for each tool command.
- A read that does not return in its time limit (for example a hung
  `/etc/pve` FUSE mount) is recorded as failed (timeout). The next read of
  that host or reader starts only after the old read returns. The ticks
  before that are skipped.
- Store each result sorted by metric name once. A scrape or a push then only
  merges the results.
- Readers return samples with the `host` label first. The app adds
  `hypervisor_collector_*`, `hypervisor_esxi_login_backoff`, `hypervisor_push_*`
  and `hypervisor_exporter_build_info`.

### Text format

- Families sorted by name. `# HELP` = the first sentence of the description in
  `metrics.md`, without the final period and without markdown. Then `# TYPE`.
- Labels in the order of the signature in `metrics.md`.
- Series in reader order: ESXi hosts in `esxi.hosts` order, VMs by `vm_id`;
  Proxmox VMs by VMID; disks, interfaces and storages by name; sensors in SDR
  or source order.
- `--once` writes `# HELP` and `# TYPE`, no timestamps, the
  `hypervisor_collector_*` series and no `hypervisor_push_*` series.
- Omit labels with an empty value. Escape `\`, `"` and newline in label
  values. Value: `strconv.FormatFloat(v, 'g', -1, 64)`; `NaN`, `+Inf`, `-Inf`.
- Keep a table of all metric names and types. A sample with an unknown name is
  a bug: log it and skip it.

### `/metrics` server

- HTTP/1.1 only, also without TLS (no h2c). TLS is optional: TLS 1.3 only
  when `tls_cert_file` and `tls_key_file` are set, plain HTTP when neither is
  set. Only one of them, or `client_ca_file` without TLS, is a configuration
  error. Without TLS, log a `WARN` line at start. Unknown path: 404 before
  the auth check. Known path with a method other than `GET`/`HEAD`: 405 after
  the auth check. 401 has
  `WWW-Authenticate: Basic realm="hypervisor-exporter"`. No compression.

### Push

- Each reader has its own ticker. Push after each read of the `host` reader
  ends (successful, failed or timed out). A fallback timer pushes when no
  `host` read ended for 1.5 × `proxmox.interval`. Each push sends the last
  result of each reader.
- A read that does not return in its time limit: the loop waits 1 s more
  (a reader that follows its context returns its own error), then records a
  timeout and stops the wait. The device mapper and the IPMI device are not
  closed at exit, because such a read can still use them.
- `SIGTERM` or `SIGINT`: start no new read. Try one time to send the kept
  data, with the limit `push.timeout`. Then stop.
- Each push makes one payload: all current samples with the push time in ms.
  The push body has no `# HELP`/`# TYPE` lines.
- On failure, keep the payload. The next push sends all kept payloads (oldest
  first) and the new one in one gzip body (level 6). Before each push, delete
  payloads older than `max_buffer_age` and count them in
  `hypervisor_push_dropped_total`. With `max_buffer_age: 0s`, a failed payload
  is deleted at once and counted as dropped.
- Size limit: keep at most 16 MiB of compressed unsent data. When the kept
  data is more than this limit, delete the oldest payloads and count them in
  `hypervisor_push_dropped_total`.
- For 100 VMs, one payload is about 450 KB of text (37 KB with gzip). During an
  outage, each attempt compresses all kept payloads again, so the CPU doubles
  and the RSS grows by about 27 MiB in 8 minutes. To use less memory, keep the
  kept payloads compressed (gzip members can be concatenated).

## 4. `esxi run`

### Requests

An entry in `esxi.hosts` is `host`, `host:port`, a bare IPv6 address (port
443), `[ipv6]` or `[ipv6]:port`. The default port is 443. The URL is
`https://<host>:<port>/sdk`, with the IPv6 address in brackets. The TLS
server name is the host without the port and without the brackets. The `host`
label is the entry as written.

Once for each session (at the first read and after a new login):

1. `GET https://<host>:<port>/sdk/vimServiceVersions.xml`. Use the newest
   `urn:vim25` version. Do not use govmomi `UseServiceVersion()`: it takes no
   context and can block with no limit.
2. `RetrieveServiceContent`. Check that `about.apiType` is `HostAgent`. If it
   is not (for example `VirtualCenter`), the read fails with an error that
   names vCenter. Do this check before `Login`, so that the exporter sends no
   password to a vCenter Server.
3. `Login` (keep the `vmware_soap_session` cookie),
   `CreateContainerView(rootFolder, [HostSystem, VirtualMachine, Datastore],
   recursive)`.
4. Read `configManager.autoStartManager` of the HostSystem (one
   `RetrievePropertiesEx` on the container view). On ESXi the reference is
   usually `ha-autostart-mgr`. If the host has no reference, or the account
   cannot read it, the property request has no autostart manager: the reads
   have no autostart series, and the client logs this one time at the `info`
   level.
5. Read the `perfCounter` property one time and make the map
   `<group>.<name>.<rollup>` to counter key.

Each read:

1. One `RetrievePropertiesEx` on the container view (`skip=true`, traversal
   `ContainerView.view`), plus `ContinueRetrievePropertiesEx` while a token
   comes back. The read fails when a token comes back a second time, or after
   1000 pages (a part of the inventory would delete counter state).
   Properties:
   - HostSystem: `summary.hardware`, `summary.config.product`,
     `hardware.systemInfo`, `runtime.inMaintenanceMode`, `overallStatus`,
     `runtime.healthSystemRuntime`, `config.network.pnic`,
     `config.storageDevice.scsiLun`. Not `runtime.bootTime`: the boot time
     comes from `sys.uptime.latest`.
   - VirtualMachine: `name`, `config.instanceUuid`, `config.guestId`,
     `config.hardware.numCPU`, `config.hardware.memoryMB`,
     `config.hardware.device`, `runtime.powerState`, `runtime.bootTime`,
     `snapshot`, `guest.toolsRunningStatus`, `config.template`.
   - Datastore: `summary`.
   - HostAutoStartManager: `config`, only if the host has an autostart
     manager. The manager is not in the container view, so it has a second
     `PropertyFilterSpec` in the same call: `objectSet` is the manager
     reference, with `reportMissingObjectsInResults=true`. Thus a manager
     that does not exist (the govmomi simulator has the reference in
     `configManager`, but no object) is not in the result. Without this flag,
     the whole call fails with `ManagedObjectNotFound`. A `config` in the
     missing set (for example `NoPermission`) is not a read error: the read
     has no autostart series, and the client logs this one time at the
     `info` level.
   - Autostart series: the host series come from `config.defaults`
     (`enabled` and `waitForHeartbeat` are `*bool`: nil gives 0; no
     `stop_action` series for an empty `stopAction`; the action in
     lowercase). For each VM that is not a template,
     `hypervisor_vm_autostart_enabled` is 1 if the `startAction` of the VM in
     `config.powerInfo` is `powerOn` (case-insensitive: ESXi writes
     `PowerOn`), else 0, also if the VM is not in `powerInfo`. A template
     (`config.template`) has no autostart series; its other series do not
     change.
2. One `QueryPerf`: one spec for the host and one for each powered-on VM,
   `intervalId=20`, `format=normal`, no start or end time. Instance `"*"` for
   `disk`, `virtualDisk` and `net`; instance `""` for all other counters. Leave
   out counters that the host does not have. Never send an empty metric ID
   list: the host then returns all counters. The counters are in the
   [counter table](#counter-table).
   - `maxSample = min(cap, ceil(Δt / 20 s) + 2)`, with
     `cap = ceil(esxi.interval / 20 s) + 2`, at least 30 and at most 180.
     `Δt` is the time since the last successful `QueryPerf` of that host,
     measured with the clock of the exporter. Do not mix the clocks of ESXi
     and of the exporter. The first query uses `ceil(esxi.interval / 20 s) +
     2`.
   - Thus a skipped or failed read loses no samples, up to the cap (10
     minutes with the default interval). After a longer outage, the counters
     do not get the increase before the cap. There is no large read to catch
     up.
   - `ManagedObjectNotFound` fault (a VM was removed or moved between
     `RetrievePropertiesEx` and `QueryPerf`): remove that VM from the query and
     send it again, at most 3 times. The VM has no counters in that read; its
     other series (from the properties) stay.
3. No other calls. No keepalive calls.

Limit for one response: 32 MiB. Limit for all responses of one read: 64 MiB.

Read the property values directly (not with `mo.LoadObjectContent`): this
uses less reflection. Read only the first HostSystem. TLS 1.2 and 1.3, roots
from `esxi.ca_file` only, server name = host without the port and brackets.

Use a TLS dialer that follows the context. govmomi `soap.NewClient` sets
`http.Transport.DialTLSContext` to its own `dialTLSContext`
(`vim25/soap/client.go:431` in v0.56.2). That function calls `tls.Dial`, which
ignores the context. Thus the read timeout does not stop a TLS handshake that
hangs. Replace `DialTLSContext` with a dialer that uses
`tls.Dialer.DialContext`. Do not use `UseServiceVersion()` (see above).

For 40 VMs, one `RetrievePropertiesEx` response is about 400 KB, and one
`QueryPerf` returns about 1,500 series.

### Sessions

- `NotAuthenticated` fault, or HTTP 401/403: log in again one time and retry
  the read one time. If it comes again right after a new login, the read fails
  (no second login).
- `InvalidLogin` on `Login`: wait `esxi.login_backoff`. During the wait, `Read`
  fails at once with no network call.
- At shutdown: log out of all hosts, 5 s limit in total.

### Counters

- State key: (entity, counter, instance). For a VM NIC, the instance part of
  the key is the device key plus the `net<N>` label, so a NIC that gets a new
  `net<N>` label starts new counters. On the first read of a key, add only
  the newest sample. Later, add each sample that is newer than the last one
  added. A value of `-1` means no data: skip it, but move the timestamp.
- Write a counter when its key is in the response, also with total 0. Delete
  the state of a key that is not in the response.
- Accept samples in any order.
- Gauges (memory, power, sharing, swap used) use the newest sample that is not
  `-1`.
- Host boot time (`sys.uptime.latest`, seconds): `sample time - value` of the
  newest sample that is not `-1`. Both values come from the ESXi clock. The
  state key is the same as for a counter. If the new boot time differs from
  the boot time in the state by 60 s or less, write the boot time in the state
  again: the sample time and the uptime value can be some seconds off, and
  `changes()` must not see a reboot. A larger difference (a reboot or a clock
  step) replaces the boot time in the state. A key with only `-1` values
  writes no sample, but keeps its state. Delete the state of a key that is not
  in the response.
- Conversions for each 20 s sample:
  - `cpu.usagemhz`: `value / summary.hardware.cpuMhz * 20` s.
  - `cpu.ready`, `cpu.costop`, `cpu.maxlimited` (ms sums): `value / 1000` s.
  - Count sums (`net.packets*`, `net.dropped*`, `net.errors*`,
    `net.broadcast*`, `net.multicast*`, `disk.commandsAborted`,
    `disk.busResets`): `value`.
  - KBps (`disk.read/write`, `virtualDisk.read/write`, `net.bytesRx/Tx`,
    `mem.swapinRate/swapoutRate`): `value * 1024 * 20` bytes.
  - Operations per second (`*.numberReadAveraged`, `*.numberWriteAveraged`):
    `value * 20`.
  - Read or write latency (ms): `value * ops / 1000` s, with the ops of the
    same sample. Missing ops or ops of `-1` count as 0.
  - Stage latency (`disk.deviceLatency`, `kernelLatency`, `queueLatency`):
    `value * (read ops + write ops) / 1000` s.
  - Memory gauges: KB * 1024. Sharing saved = `(mem.shared - mem.sharedcommon)
    * 1024`. `memory_bytes`: `used = mem.consumed * 1024`, `free = total -
    used`, no `cache` on ESXi.

### Counter table

One row for each counter in the `QueryPerf` specs. "ops in the sample" = the
`numberReadAveraged` or `numberWriteAveraged` value (ops/s) of the same entity,
instance and timestamp × 20, as in [metrics](metrics.md#counters-from-esxi-samples).
`value` is one 20 s sample. Gauges use the newest sample that is not `-1`.

| Counter | Entity | Instance | Metric | Conversion |
| --- | --- | --- | --- | --- |
| `cpu.usagemhz.average` | Host | `""` | `hypervisor_host_cpu_used_seconds_total` | `value / cpuMhz * 20` s |
| `mem.consumed.average` | Host | `""` | `hypervisor_host_memory_bytes{memory_type="used"}`; `free` = total − used | Gauge, KB * 1024 |
| `mem.active.average` | Host | `""` | `hypervisor_host_memory_active_bytes` | Gauge, KB * 1024 |
| `mem.vmmemctl.average` | Host | `""` | `hypervisor_host_memory_balloon_bytes` | Gauge, KB * 1024 |
| `mem.compressed.average` | Host | `""` | `hypervisor_host_memory_compressed_bytes` | Gauge, KB * 1024 |
| `mem.shared.average` | Host | `""` | `hypervisor_host_memory_sharing_saved_bytes` | Gauge, `(shared - sharedcommon) * 1024` |
| `mem.sharedcommon.average` | Host | `""` | `hypervisor_host_memory_sharing_saved_bytes` | See `mem.shared` |
| `mem.swapused.average` | Host | `""` | `hypervisor_host_memory_swap_used_bytes` | Gauge, KB * 1024 |
| `mem.swapinRate.average` | Host | `""` | `hypervisor_host_memory_swap_in_bytes_total` | KBps: `value * 1024 * 20` bytes |
| `mem.swapoutRate.average` | Host | `""` | `hypervisor_host_memory_swap_out_bytes_total` | KBps: `value * 1024 * 20` bytes |
| `power.power.average` | Host | `""` | `hypervisor_host_power_watts` | Gauge, W |
| `sys.uptime.latest` | Host | `""` | `hypervisor_host_boot_time_seconds` | `sample time - value` (Unix time); changes only by more than 60 s, see [counters](#counters) |
| `disk.numberReadAveraged.average` | Host | Device | `hypervisor_host_disk_reads_completed_total` | `value * 20` |
| `disk.numberWriteAveraged.average` | Host | Device | `hypervisor_host_disk_writes_completed_total` | `value * 20` |
| `disk.read.average` | Host | Device | `hypervisor_host_disk_read_bytes_total` | KBps: `value * 1024 * 20` bytes |
| `disk.write.average` | Host | Device | `hypervisor_host_disk_written_bytes_total` | KBps: `value * 1024 * 20` bytes |
| `disk.totalReadLatency.average` | Host | Device | `hypervisor_host_disk_read_time_seconds_total` | `value * read ops in the sample / 1000` s |
| `disk.totalWriteLatency.average` | Host | Device | `hypervisor_host_disk_write_time_seconds_total` | `value * write ops in the sample / 1000` s |
| `disk.deviceLatency.average` | Host | Device | `hypervisor_host_disk_stage_time_seconds_total{stage="device"}` | `value * (read ops + write ops) / 1000` s |
| `disk.kernelLatency.average` | Host | Device | `hypervisor_host_disk_stage_time_seconds_total{stage="kernel"}` | `value * (read ops + write ops) / 1000` s |
| `disk.queueLatency.average` | Host | Device | `hypervisor_host_disk_stage_time_seconds_total{stage="queue"}` | `value * (read ops + write ops) / 1000` s |
| `disk.commandsAborted.summation` | Host | Device | `hypervisor_host_disk_commands_aborted_total` | `value` |
| `disk.busResets.summation` | Host | Device | `hypervisor_host_disk_bus_resets_total` | `value` |
| `net.bytesRx.average` | Host | `vmnic*` | `hypervisor_host_network_receive_bytes_total` | KBps: `value * 1024 * 20` bytes |
| `net.bytesTx.average` | Host | `vmnic*` | `hypervisor_host_network_transmit_bytes_total` | KBps: `value * 1024 * 20` bytes |
| `net.packetsRx.summation` | Host | `vmnic*` | `hypervisor_host_network_receive_packets_total` | `value` |
| `net.packetsTx.summation` | Host | `vmnic*` | `hypervisor_host_network_transmit_packets_total` | `value` |
| `net.droppedRx.summation` | Host | `vmnic*` | `hypervisor_host_network_receive_drops_total` | `value` |
| `net.droppedTx.summation` | Host | `vmnic*` | `hypervisor_host_network_transmit_drops_total` | `value` |
| `net.errorsRx.summation` | Host | `vmnic*` | `hypervisor_host_network_receive_errors_total` | `value` |
| `net.errorsTx.summation` | Host | `vmnic*` | `hypervisor_host_network_transmit_errors_total` | `value` |
| `net.broadcastRx.summation` | Host | `vmnic*` | `hypervisor_host_network_receive_broadcast_packets_total` | `value` |
| `net.broadcastTx.summation` | Host | `vmnic*` | `hypervisor_host_network_transmit_broadcast_packets_total` | `value` |
| `net.multicastRx.summation` | Host | `vmnic*` | `hypervisor_host_network_receive_multicast_packets_total` | `value` |
| `net.multicastTx.summation` | Host | `vmnic*` | `hypervisor_host_network_transmit_multicast_packets_total` | `value` |
| `cpu.usagemhz.average` | VM | `""` | `hypervisor_vm_cpu_used_seconds_total` | `value / cpuMhz * 20` s (`cpuMhz` of the host) |
| `cpu.ready.summation` | VM | `""` | `hypervisor_vm_cpu_ready_seconds_total` | ms sum: `value / 1000` s |
| `cpu.costop.summation` | VM | `""` | `hypervisor_vm_cpu_costop_seconds_total` | ms sum: `value / 1000` s |
| `cpu.maxlimited.summation` | VM | `""` | `hypervisor_vm_cpu_limited_seconds_total` | ms sum: `value / 1000` s |
| `mem.consumed.average` | VM | `""` | `hypervisor_vm_memory_used_bytes` | Gauge, KB * 1024 |
| `mem.active.average` | VM | `""` | `hypervisor_vm_memory_active_bytes` | Gauge, KB * 1024 |
| `mem.vmmemctl.average` | VM | `""` | `hypervisor_vm_memory_balloon_bytes` | Gauge, KB * 1024 |
| `mem.swapped.average` | VM | `""` | `hypervisor_vm_memory_swapped_bytes` | Gauge, KB * 1024 |
| `mem.overhead.average` | VM | `""` | `hypervisor_vm_memory_overhead_bytes` | Gauge, KB * 1024 |
| `mem.zipped.latest` | VM | `""` | `hypervisor_vm_memory_compressed_bytes` | Gauge, KB * 1024 |
| `virtualDisk.numberReadAveraged.average` | VM | Virtual disk | `hypervisor_vm_disk_reads_completed_total` | `value * 20` |
| `virtualDisk.numberWriteAveraged.average` | VM | Virtual disk | `hypervisor_vm_disk_writes_completed_total` | `value * 20` |
| `virtualDisk.read.average` | VM | Virtual disk | `hypervisor_vm_disk_read_bytes_total` | KBps: `value * 1024 * 20` bytes |
| `virtualDisk.write.average` | VM | Virtual disk | `hypervisor_vm_disk_written_bytes_total` | KBps: `value * 1024 * 20` bytes |
| `virtualDisk.totalReadLatency.average` | VM | Virtual disk | `hypervisor_vm_disk_read_time_seconds_total` | `value * read ops in the sample / 1000` s |
| `virtualDisk.totalWriteLatency.average` | VM | Virtual disk | `hypervisor_vm_disk_write_time_seconds_total` | `value * write ops in the sample / 1000` s |
| `net.bytesRx.average` | VM | NIC device key | `hypervisor_vm_network_receive_bytes_total` | KBps: `value * 1024 * 20` bytes |
| `net.bytesTx.average` | VM | NIC device key | `hypervisor_vm_network_transmit_bytes_total` | KBps: `value * 1024 * 20` bytes |
| `net.packetsRx.summation` | VM | NIC device key | `hypervisor_vm_network_receive_packets_total` | `value` |
| `net.packetsTx.summation` | VM | NIC device key | `hypervisor_vm_network_transmit_packets_total` | `value` |
| `net.droppedRx.summation` | VM | NIC device key | `hypervisor_vm_network_receive_drops_total` | `value` |
| `net.droppedTx.summation` | VM | NIC device key | `hypervisor_vm_network_transmit_drops_total` | `value` |
| `net.broadcastRx.summation` | VM | NIC device key | `hypervisor_vm_network_receive_broadcast_packets_total` | `value` |
| `net.broadcastTx.summation` | VM | NIC device key | `hypervisor_vm_network_transmit_broadcast_packets_total` | `value` |
| `net.multicastRx.summation` | VM | NIC device key | `hypervisor_vm_network_receive_multicast_packets_total` | `value` |
| `net.multicastTx.summation` | VM | NIC device key | `hypervisor_vm_network_transmit_multicast_packets_total` | `value` |

The "Instance" column uses the rules in [instances](#instances): `""` is the
aggregate instance; "Device" is a host disk instance; `vmnic*` is a host NIC
instance; "Virtual disk" is `scsi0:0` and so on; "NIC device key" is mapped to
`net<N>`.

### Instances

- Host `disk.*`: all instances that are not empty, for example `naa.*`,
  `t10.*` or `mpx.*` names. The latency counters have no `""` instance.
- Host `net.*`: instances that start with `vmnic` (there is also a `""`
  aggregate).
- VM `virtualDisk.*`: `scsi0:0`, `sata0:1` and so on; no aggregate.
- VM `net.*`: the device key of the NIC (`4000`, `4001`); map it to `net<N>`
  by the order of the NICs sorted by device key. Skip `""`.

### Properties

- `host_info.version` = `<version> build-<build>`. `serial` =
  `hardware.systemInfo.serialNumber`.
- `cpu_count` = `numCpuCores`; `frequency` = `cpuMhz * 1e6`.
- Sensor value: if `unitModifier` m < 0, `currentReading / 10^(-m)` (this gives
  exact decimals such as 23.5); otherwise `currentReading * 10^m`. Unit from
  `baseUnits` (lowercase): `degrees c` celsius, `rpm`, `percent` or `%`,
  `volts`, `amps` amperes, `watts`, else `other`. Compare `sensorType` without
  case.
- A repeated sensor name gets ` #2`, ` #3` (in source order). The role rules
  get the name with this suffix (the same string as the `sensor` label). The
  same rule applies to IPMI sensors, to the `name` label of
  `storageStatusInfo`, `memoryStatusInfo` and `cpuStatusInfo` (each list
  separately), and to RAID names (§7).
- `storageStatusInfo` component, from the lowercase name, first match:
  `controller`, `cache`, `battery`, `logical` or `volume` -> `logical_drive`,
  `disk` or `drive` -> `physical_drive`, else `other`.
- Host disks: only `HostScsiDisk` LUNs (not the CD-ROM): `canonicalName`,
  `capacity.block * capacity.blockSize`, trimmed `model`.
- NICs: `kind` = `physical`. `up` = 1 if `linkSpeed` is set; speed =
  `speedMb * 1e6 / 8`.
- Datastores: `used = capacity - freeSpace`, `provisioned = used +
  uncommitted`, health 0 `accessible` or 2 `inaccessible`.
- VM disk label: `<scsi|sata|ide|nvme><busNumber>:<unitNumber>` from the
  controller of `controllerKey`. `storage` = the datastore name in brackets in
  `backing.fileName`.
- Snapshots: count all snapshots in the tree; the oldest `createTime`.

## 5. `proxmox run`: host reader

- Read once at start: `/proc/cpuinfo` (model, threads = `processor` count,
  sockets = unique `physical id`, cores = unique (`physical id`, `core id`)),
  the frequency (`cpufreq/base_frequency`, then `cpuinfo_max_freq`, then
  `cpu MHz`), DMI (`sys_vendor`, `product_name`, `product_serial`). If one
  of these values cannot be read at start, try that value again at each read
  until it is read one time.
- `version` label: `sub version { return '<v>'; }` in
  `/usr/share/perl5/PVE/pvecfg.pm`.
- Only a failure of `/proc/stat` or `/proc/meminfo`, or a missing
  `/etc/pve/.version` (`/etc/pve` is not mounted), fails the read.
- USER_HZ = 100, page size = 4096.
- Read long `/proc` files (`stat`, `meminfo`, `vmstat`, `diskstats`,
  `net/dev`) to EOF: a short read is not the end. Single-record files (sysfs,
  cgroup, `comm`, `schedstat`, `/proc/<pid>/stat`) need one read. Read
  `diskstats` and `net/dev` one time for each read and use them for the host and
  the VMs. Use no regular expressions in this path; reuse buffers.
- Do not follow symlinks in a recursive walk of `/sys`: there are loops.
- Host disks: entries of `/sys/block` with a `device` entry, not `loop*`,
  `zram*`, `dm-*`, `ram*`, and not a device whose `removable` file is `1`.
  `ioerr_cnt` is hex (`0x1f`). `model` label:
  `/sys/block/<disk>/device/model`, trimmed.
- Interfaces: skip `lo`, `tap*`, `veth*` (LXC), `fwbr*`, `fwpr*`, `fwln*`.
  Kind from `uevent` `DEVTYPE=` (bond, bridge, vlan), else `physical` if
  `device` exists, else `other`. Speed only if the file reads as a number > 0.
  `network_up`: `operstate` = `up` -> 1; `operstate` = `unknown` -> the value
  of `carrier`; else 0.
- Storages from `/etc/pve/storage.cfg`: export only `lvmthin` and `dir`. The
  parser also keeps the `lvm` storages, for the VM disk map, but does not
  export them. Skip a storage that has `disable` (a bare `disable`, or 1,
  yes, on, true; 0, no, off and false mean enabled), or a `nodes`
  list without this host. Compare `nodes` with the real short host name, not
  with `proxmox.node`. Skip a `dir` without `path` and an `lvmthin` without
  `vgname` or `thinpool`. A missing `storage.cfg` gives no storages and no
  error.
- `storage.cfg` sections, as Proxmox VE `SectionConfig`: a later section with
  the same storage ID replaces the earlier one. A section ends only
  at an empty line. A line with only spaces or tabs does not end it. A header
  line (`<type>: <id>`) inside a section is ignored, and the lines after it
  stay in the current section. For a property that is given two times, the
  first value is used.
- The `is_mountpoint` check reads `/proc/self/mountinfo` of the exporter. The
  systemd sandbox adds its own mount points there (for example `/tmp`,
  `/var/tmp`, `/root`, `/run/credentials`), so a `dir` storage under these
  paths shows as mounted.
- `dir` storage: `statfs` of `path`. Capacity = `Blocks * Bsize`; used =
  `(Blocks - Bfree) * Bsize` (the same as Proxmox VE). Health: 0 `ok`; 2
  `missing` if the path does not exist; 2 `not_mounted` if the
  `is_mountpoint` check fails; 2 `not_responding` if the probe does not
  answer.
- The `dir` probes (`statfs` and the mount check) of one read start at the
  same time and have one shared limit of 5 s. A probe that does not answer
  in 5 s gives 2 `not_responding` for that storage. The rest of the read
  continues. At most one probe waits for each path.
- `is_mountpoint` (the same as Proxmox VE): `yes`, `1`, `on` or `true` -> the
  storage `path` must be a mount point; `no`, `0`, `off`, `false` or not set
  -> no check; any other value -> an absolute path that must be a mount point.
  The mount check resolves the symlinks of the path and looks for it in the
  mount table (`/proc/self/mountinfo`), as Proxmox VE does.
- A `dir` storage with health 2 (`missing`, `not_mounted` or
  `not_responding`) writes only the `hypervisor_storage_health` series: no
  capacity and no used series.
- Thin pool device: `<vg>-<pool>-tpool`, each `-` in the names doubled. From
  the table line, the data block size in sectors; from the status line, the
  used and total data and metadata blocks (metadata block = 4096 bytes) and the
  mode. `rw` 0, `ro` 2, `out_of_data_space` 2, `Fail` 2 (`state="fail"`), no
  device 2 (`state="missing"`), a status that does not parse -> `fail` (2). A
  thin pool has no value 3. The status lines of `dmsetup` end with a space.
- A thin pool whose table or status cannot be used (no active table, more
  than one target, a target type that is not `thin-pool`, a status that does
  not parse) gets `fail`. This applies only to that pool: the other pools are
  not affected.
- A thin pool with `fail` or `missing` writes only the
  `hypervisor_storage_health` series.
- Device-mapper ioctl: `struct dm_ioctl` is 312 bytes. Send `DM_VERSION`,
  then `DM_TABLE_STATUS` with and without `DM_STATUS_TABLE_FLAG`. Grow the
  buffer on `DM_BUFFER_FULL_FLAG`. If the ioctl fails with an error other than
  "no such device", skip the `lvmthin` storages and log one warning (again only
  when the error changes). This path was tested on a real thin pool.
- VMs: `/etc/pve/qemu-server/<vmid>.conf`, sorted by number. Only the main
  section; count `[name]` snapshot sections, but not `[PENDING]` or
  `[special:...]`. `cpu_count` = `vcpus`, else `cores * sockets` (default 1
  each). `memory` default 512 MiB; the `memory: current=4096` form is valid.
  `onboot` and `template` are booleans as in Proxmox VE (`1`, `on`, `yes`,
  `true` in any case; default false). `hypervisor_vm_autostart_enabled` is
  `onboot`, for each VM that is not a template.
- Running = the pid file exists, `/proc/<pid>/stat` exists, and
  `/proc/<pid>/cgroup` contains `/qemu.slice/<vmid>.scope`. A stale pid file,
  or a PID that another process now uses, means not running. A paused VM
  counts as running: the exporter does not use QMP. Boot time = `btime +
  starttime / 100` (field 22, parse after the last `)`).
- cgroup `qemu.slice/<vmid>.scope`: `cpu.stat` `usage_usec`,
  `throttled_usec`; `memory.current`; `memory.swap.current`; `cpu.pressure`,
  `memory.pressure`, `io.pressure`.
- CPU ready: the sum of field 2 of `schedstat` (ns) over the threads whose
  `comm` is `CPU <n>/KVM`.
- VM disks: keys `scsiN`, `virtioN`, `sataN`, `ideN` with a `<storage>:<volume>`
  value (skip `none` and `media=cdrom`). For an `lvm`/`lvmthin` storage, find
  `/sys/block/dm-*/dm/name` = `<vg>-<volume>` (doubled `-`; make the map one
  time for each read): capacity from `size`, I/O from `diskstats`. Otherwise,
  and for a stopped VM, capacity from `size=` (K, M, G, T, base 1024) and no
  I/O series.
- VM network: `netN` -> `tap<vmid>i<N>` in `/proc/net/dev`, direction
  swapped. No series if the tap row does not exist.
- `snapshot_oldest` only if a snapshot has `snaptime`.

## 6. `proxmox run`: IPMI reader

- Linux ioctls on `/dev/ipmi0` (64-bit): `IPMICTL_SEND_COMMAND` = `0x8028690d`,
  `IPMICTL_RECEIVE_MSG_TRUNC` = `0xc030690b`. The receive address buffer must
  be `sizeof(struct ipmi_addr)` = 40 bytes; the kernel refuses a smaller one.
  Use the system interface address for the BMC. `poll` with the remaining
  time, match the message ID, keep the device open. Without a deadline, wait at
  most 5 s for one command. If the device does not open, try again at the next
  read. This path is not tested on hardware.
- Each read: Get SDR Repository Info. Read the SDR again only when the
  addition timestamp, the erase timestamp or the record count changes (each
  value compared with the last read). If both timestamps are 0 or 0xFFFFFFFF (the BMC gives no
  change time), read the SDR again at most every 10 minutes. SDR read:
  Reserve, then Get SDR from record 0: the 5-byte header, then the body in
  chunks of 32 bytes. On completion code 0xCA or 0xFF, use 16, then 8, for the
  rest of that SDR read; 0xCA at 8 fails the read. On 0xC5, reserve again
  and restart the record, at most 8 times for each record. A record that
  points to itself fails the read. Read at most 64 bytes of a Full record and
  48 bytes of a Compact record, and only the header of other records. Shared
  Compact records are not expanded (as `ipmi-sensors` by default).
- Completion code 0xC0 (node busy) on any command: send the command again, up
  to 3 times, 100 ms apart.
- Keep the SDR as decoded sensor descriptors (labels, role, factors), so each
  read does only the readings and the math.
- ID string (sensor name): the type/length byte gives the format. 8-bit ASCII
  and Unicode: use the bytes as they are, up to the first NUL, without
  trailing spaces; bytes that are not valid UTF-8 are read as Latin-1. 6-bit
  packed ASCII and BCD plus: decode them. An empty name becomes
  `sensor 0x<nn>` (the sensor number).
- An SDR repository with a record count of 0: do not read the SDR.
- For each Full (0x01) and Compact (0x02) record with owner 0x20: Get Sensor
  Reading with the record's LUN. Skip other owners.
- Analog data format (Full records, unit byte 1, bits 7:6): 0 unsigned, 1
  one's complement, 2 two's complement, 3 no analog value. A value series only
  for Full records with format 0, 1 or 2 and the event/reading type 0x01
  (threshold). Some BMCs put discrete sensors in Full records with format 0.
  A value that is not finite (for example 1/0) gives no value series.
- Value = `L((M * x + B * 10^K1) * 10^K2)`; M and B are signed 10-bit, K1 and
  K2 signed 4-bit. Use exact powers of ten (a table). Unknown linearization
  codes count as linear.
- Reading unavailable, scanning disabled or a completion code that is not 0:
  health 3 `no reading`, no value series. A transport error or timeout fails
  the whole read.
- The `state` label is the health class in lowercase: `nominal`, `warning`,
  `critical` or `no reading`.
- Threshold health: state bit 1, 2, 4 or 5 -> 2 `critical`; bit 0 or 3 -> 1
  `warning`; else 0 `nominal`.
- The event/reading type selects the rules: type 0x01 uses the threshold
  rules, all other types use the discrete rules. With several bits set, the
  highest health value wins.
- Discrete rules for the sensor-specific event type 0x6F: Power Supply (0x08)
  offsets 1, 3, 4 -> 2 and 2, 5, 6 -> 1; Drive Slot (0x0D) 1, 5, 6 -> 2 and
  2, 7 -> 1; Processor (0x07) 0, 1 -> 2; Memory (0x0C) 1 -> 2 and 0, 5 -> 1.
  With a generic event type (for example 0x08 "device present"), these
  sensor rules do not apply: offset 1 then means "present".
- Generic event types, all sensor types: severity (0x07) offsets 2, 3, 5, 6
  -> 2 and 1, 4 -> 1; redundancy (0x0B) offsets 1, 5 -> 2 and 2, 3, 4, 6, 7
  -> 1. All other cases: 0.
- `sensor_type`: base unit 6 (watts) power first, then 0x01 temperature,
  0x02 voltage, 0x03 current, 0x04 fan, else other. Unit: percentage bit -> percent; base unit 1
  celsius, 4 volts, 5 amperes, 6 watts, 18 rpm, else other.
- DCMI Get Power Reading (`DC 01 00 00`): only if completion code 0 and bit 6
  of the state byte. Get SEL Info: the entry count.
- Hardware test: compare the sensor names, the values and the health class
  (`nominal`, `warning`, `critical`) with `ipmi-sensors` (FreeIPMI). Do not
  compare the exact state text: `ipmi-sensors` shows the event text.

## 7. `proxmox run`: storage reader

- Controllers: PCI devices whose driver is `smartpqi`, `hpsa` or
  `megaraid_sas`, or whose class starts with `0x0104`. HPE Smart Array has the
  class `0x0107` (SAS), so the driver test is necessary. Another driver with a
  RAID class: `controller`, name = PCI address, `state="unsupported driver
  <driver>"`, value 3.
- Skip Intel VMD devices (driver `vmd`): they have a RAID class, but they are
  not RAID controllers.
- ssacli only for a `smartpqi` or `hpsa` device with the PCI
  `subsystem_vendor` 0x103c or 0x1590 (HPE). Another subsystem vendor (for
  example Microchip/Adaptec 0x9005), or a file that cannot be read: an
  unsupported controller, as above.
- Commands: `ssacli ctrl all show status`, `ssacli ctrl all show config`,
  `storcli64 /call show all J nolog`. Run each tool in its own process group
  (`SysProcAttr.Setpgid`); on timeout, kill the whole group (a child can keep
  stdout open). Set `exec.Cmd.WaitDelay` = 2 s, so that `Wait` returns also
  when a child keeps the pipes open. Discard stderr. A missing tool, a
  non-zero exit, a timeout or output that does not parse fails the read.
- `name` label: `<controller>/<part>`. The controller itself has the name
  `<controller>`. A repeated name gets ` #2`, ` #3` (in source order).
- ssacli: a controller heading is a line that is not indented; remove a
  trailing ` (sn: ...)`. The rest is `<controller>`. A status output without a
  heading is an error. Status lines: `Controller Status` -> `controller`,
  name `<controller>`; `Cache Status` -> `cache`, name `<controller>/cache`;
  `Battery/Capacitor Status` -> `battery`, name `<controller>/battery`; each
  other `... Status` line -> `other`, name `<controller>/other`.
  `logicaldrive <id> (f1, f2, f3, ...)`: name `<controller>/logicaldrive <id>`,
  state = f3. `physicaldrive <id> (f1, f2, f3, f4, ...)`: name
  `<controller>/physicaldrive <id>`, state = f4.
- storcli: controller `c<n>` (the `Controller` field can be a number or a
  string), battery `c<n>/battery` (from `Cachevault_Info` or `BBU_Info`),
  logical drive `c<n>/v<vd>`, physical drive `c<n>/e<eid>/s<slot>` (without
  an enclosure: `c<n>/s<slot>`). No cache part: storcli gives no cache state
  text.
- A RAID-class PCI device with no driver: value 3, `state="no driver"`.
- Unsupported controller: name = the PCI address, for example `0000:5e:00.0`.
- Order: ssacli parts, storcli parts, unsupported controllers; for each
  controller: controller, cache, battery, logical drives, physical drives.
- Health (exact text): 0 `OK`, `Optimal`, `Optl`, `Onln`, `Good`, `UGood`,
  `GHS`, `DHS`, `JBOD`, `Not Configured`; 1 `Rebuilding`, `Rbld`, `Recovering`,
  `Rec`, `Predictive Failure`, `Interim Recovery Mode`, `Dgrd`, `Pdgd`,
  `Degraded`, `Ready for Rebuild`, `Cpybck`, `Permanently Disabled`,
  `Temporarily Disabled`; 2 `Failed`, `OfLn`, `Offln`, `Offline`, `Missing`,
  `Msng`, `UBad`, `UBUnsp`; 3 all other text. If the full text is not in the
  table, use the text before ` (`: `Failed (Replace Batteries/Capacitors)`
  gives 2. The `state` label keeps the full text.

## 8. Tests

- No test hooks in the binary. No binary (test or release) reads an
  environment variable for tests, and no build tag is used.
- The readers take these values as constructor arguments: the file system
  root (for `/proc`, `/sys`, `/etc/pve`, `/run/qemu-server`, `pvecfg.pm`,
  `/sys/bus/pci` and the `statfs` of `dir` storages), the device-mapper source
  and the IPMI `Transport`. The Go tests give fakes directly. The release
  binary always uses `/`, the real device-mapper ioctl and `/dev/ipmi0`
  (constants in `cmd`).
- The fakes are only in `_test.go` files or in test-only packages
  (`internal/.../...test`). `go build` never puts them in the release binary:
  - A fake-root generator (`/proc`, `/sys` with real symlinks, `/etc/pve`)
    with realistic sizes (64 CPUs, 100-300 VMs), for the host reader tests.
  - A device-mapper text source: the output format of `dmsetup status` and
    `dmsetup table`, in place of the ioctl.
  - A fake BMC behind the `Transport` interface: SDR repository info,
    reservation, SDR records, sensor readings, DCMI power reading and SEL
    info.
- End-to-end test: build the static binary, copy it with the configuration
  into the fake root, and run `proxmox run --once` in a chroot in a new user
  namespace (`SysProcAttr{Cloneflags: CLONE_NEWUSER, UidMappings,
  GidMappings, Chroot}`). Skip the test if user namespaces are not allowed.
- Privileged test (skip without root; in CI with `sudo`): a real thin pool on
  a loop device (`losetup`, lvm2), read with the real device-mapper ioctl.
- Integration test (skip without Docker; upstream `victoriametrics/vmagent`
  image): vmagent accepts concatenated gzip members with timestamps.
- No QEMU emulated-BMC test. The IPMI ioctl code is tested on one HPE server
  and one Supermicro server.
- govmomi simulator (`simulator.ESX()`, v0.56.2):
  - The stock simulator has the VM counter `mem.zipped.latest` (key 65626,
    `simulator/esx/performance_manager.go`, about line 3486; all its sample
    values are 0). It returns the instance `"*"` in place of real instances,
    returns samples newest first with unaligned timestamps, drops zero values
    from the XML, writes `_XMLSchema-instance:type` in place of `xsi:type`,
    has no temperature sensors, no storage status and no serial number, and
    returns `ManagedObjectNotFound` (not `NotAuthenticated`) for an ended
    session.
  - For realistic tests, replace `QueryPerf` (embed the simulator type) with
    deterministic, 20 s aligned values for each instance, and add sensors and
    hardware status.
  - `go run github.com/vmware/govmomi/vcsim@<version>` does not work (nested
    module with a `replace`); build vcsim from a small wrapper module.
