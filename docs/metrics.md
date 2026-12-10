# Metrics

This document lists the metrics of `esxi run` and `proxmox run`. When the two
platforms have the same data, they use the same metric name. The "Platform"
column shows where a metric exists.

## Rules

- All names start with `hypervisor_`.
- Values use base units: seconds, bytes, hertz, watts. Exception: sensor
  values use the unit in the `unit` label.
- A value that only increases is a counter, and its name ends with `_total`.
  Use `rate()` on it.
- The exporter adds no site or environment label. To add one, use vmagent,
  for example `-remoteWrite.label=datacenter=dc1`. If you add such a label,
  also add it to `by (...)` and `on (...)` in the queries below.
- A series stops when its object stops: for example, when a VM is deleted or
  moves to another host.
- If a read fails, the series of that read stay for 3 intervals after the end
  of the last successful read, and then stop. See
  [exporter health](#exporter-health).

### Counters from ESXi samples

ESXi gives one realtime sample every 20 s. Most samples are an average or a
sum for those 20 s, not a counter. `esxi run` adds each sample to a counter, so
`rate()` works the same way on both platforms:

| ESXi value | Example | Added to the counter for each 20 s sample |
| --- | --- | --- |
| Sum in milliseconds | `cpu.ready.summation` | value / 1000 seconds |
| Sum of a count | `net.packetsRx.summation` | value |
| Average rate in KBps | `disk.read.average` | value × 1024 × 20 bytes |
| Average count per second | `disk.numberReadAveraged.average` | value × 20 |
| Average latency in milliseconds | `disk.totalReadLatency.average` | value × (operations in the sample) / 1000 seconds |
| Average MHz | `cpu.usagemhz.average` | value / (host MHz) × 20 seconds |

For a value at one moment (memory, power), `esxi run` uses the newest sample.

Because `esxi.interval` is 60 s, use a `rate()` window of at least `3m`.

After a long read gap (for example a network outage), the counters get only
the samples of the last 10 minutes (or of the last `esxi.interval` + 40 s,
when `esxi.interval` is longer). The increase before that time is lost.

### Health values

Health metrics use these values:

| Value | Meaning | ESXi | IPMI | RAID | Thin pool | `dir` storage |
| --- | --- | --- | --- | --- | --- | --- |
| 0 | OK | `green` | `nominal` | `OK`, `Optimal`, `Onln` and other OK states | `rw` | `ok` |
| 1 | Warning | `yellow` | `warning` | `Rebuilding`, `Predictive Failure`, `Degraded` and other warning states | Not used | Not used |
| 2 | Critical | `red` | `critical` | `Failed`, `Offline`, `Missing` and other failed states | `ro`, `out_of_data_space`, `fail`, `missing` | `missing`, `not_mounted`, `not_responding` |
| 3 | Unknown | `gray`, `unknown`, all other text | `no reading` | All other text, `unsupported driver <driver>` | Not used | Not used |

A health metric also has the `state` label with the text of the state:

- ESXi, IPMI, thin pool and `dir` storage: the exporter writes the text in
  lowercase, for example `state="green"`.
- RAID: the exact text of the tool, for example `state="Predictive Failure"`.
  A RAID controller with a driver that the exporter does not support has the
  value 3 and `state="unsupported driver <driver>"`.
- ESXi datastore: 0 `accessible`, 2 `inaccessible`.
- Thin pool: `fail` is the `Fail` mode, or a pool whose table or status the
  exporter cannot use: no active table, more than one target, a target type
  that is not `thin-pool`, or a status that does not parse. `missing`: the
  thin pool device does not exist. These states apply only to that pool. The
  other pools are not affected. A thin pool has no value 3.
- A thin pool with `fail` or `missing` has only the
  `hypervisor_storage_health` series.
- `dir` storage: `missing`: the path does not exist. `not_mounted`: the
  `is_mountpoint` option in `storage.cfg` requires a mount point, and the path
  is not a mount point. `not_responding`: the file system did not answer in
  5 s, for example a hung network mount. The exporter uses `is_mountpoint` as
  Proxmox VE does:
  - `yes`, `1`, `on` or `true`: the storage path must be a mount point.
  - `no`, `0`, `off`, `false`, or no `is_mountpoint`: no check.
  - Any other value: an absolute path that must be a mount point.
  - To find a mount point, the exporter resolves the symlinks of the path and
    looks for the path in the mount table (`/proc/self/mountinfo`).
- A `dir` storage with health 2 (`missing`, `not_mounted` or
  `not_responding`) has only the `hypervisor_storage_health` series. It has no
  capacity and no used series.

RAID states (exact text):

| Value | RAID states |
| --- | --- |
| 0 | `OK`, `Optimal`, `Optl`, `Onln`, `Good`, `UGood`, `GHS`, `DHS`, `JBOD`, `Not Configured` |
| 1 | `Rebuilding`, `Rbld`, `Recovering`, `Rec`, `Predictive Failure`, `Interim Recovery Mode`, `Dgrd`, `Pdgd`, `Degraded`, `Ready for Rebuild`, `Cpybck`, `Permanently Disabled`, `Temporarily Disabled` |
| 2 | `Failed`, `OfLn`, `Offln`, `Offline`, `Missing`, `Msng`, `UBad`, `UBUnsp` |
| 3 | All other text |

If the full text is not in the table, the exporter uses the text before
` (`. For example, `Failed (Replace Batteries/Capacitors)` gives 2. The
`state` label keeps the full text.

## Labels

| Label | Value |
| --- | --- |
| `host` | ESXi: the entry in `esxi.hosts` as written, for example `esxi01.example.com`, `esxi01.example.com:8443` or `[2001:db8::10]:443`. Proxmox: `proxmox.node`, for example `pve01`. |
| `platform` | `esxi` or `proxmox` |
| `vm` | The VM name. Proxmox: `name` in the VM configuration, or `VM <id>` if it has no name. |
| `vm_id` | A stable VM identifier. ESXi: `config.instanceUuid`. Proxmox: the VMID, for example `105`. |
| `disk` | Host: ESXi device name, for example `naa.*`, `t10.*` or `mpx.*`. Proxmox block device name (`sda`, `nvme0n1`). VM: ESXi `scsi0:0`, Proxmox `scsi0`. |
| `interface` | Host: ESXi `vmnic0`, Proxmox interface name (`eno1`, `bond0`, `vmbr0`). VM: `net0`, `net1`. |
| `kind` | Host interface type: `physical`, `bond`, `bridge`, `vlan` or `other`. ESXi: always `physical`. |
| `storage` | ESXi datastore name. Proxmox storage ID from `/etc/pve/storage.cfg`, for example `local-lvm`. |
| `sensor_type` | Sensor type: `temperature`, `fan`, `voltage`, `current`, `power` or `other`. See [sensor types](#sensor-types). |
| `storage_type` | Storage type. ESXi: the datastore type in lowercase, for example `vmfs`, `nfs` or `vsan`. Proxmox: `lvmthin` or `dir`. |
| `memory_type` | Memory type: `used`, `cache` or `free` |
| `sensor` | The sensor name from the vendor. A repeated name gets a suffix (see below). |
| `role` | From `sensor_roles`, for example `inlet`. Not set if no rule matches. |
| `collector` | `esxi`, `host`, `ipmi` or `storage` |
| `component`, `name` | Hardware health: the part type and the name of the part. See [storage part names](#storage-part-names). A repeated name gets a suffix (see below). |

Use `vm_id` to join or follow a VM. The `vm` label changes when a VM gets a new
name.

If a name occurs more than one time in one source list, the exporter adds a
suffix to the `sensor` or `name` value, in source order. The first name has no
suffix, the second name gets ` #2`, the third ` #3`, and so on. For example:
`PS Status`, `PS Status #2`. The source lists are: the sensors of an ESXi
host; the ESXi `storageStatusInfo`, `memoryStatusInfo` and `cpuStatusInfo`
(each list separately); the IPMI sensors of a host; the RAID parts of a host.
The `sensor_roles` rules compare the name with the suffix.

## Exporter health

| Metric | Type | Platform | Description |
| --- | --- | --- | --- |
| `hypervisor_exporter_build_info{version, revision, goversion}` | Gauge | Both | Always 1 |
| `hypervisor_collector_success{host, collector}` | Gauge | Both | 1 if the last read worked, 0 if it failed. ESXi: `collector="esxi"`, one series for each host. |
| `hypervisor_collector_duration_seconds{host, collector}` | Gauge | Both | Duration of the last read |
| `hypervisor_collector_last_success_timestamp_seconds{host, collector}` | Gauge | Both | Time of the last read that worked |
| `hypervisor_esxi_login_backoff{host}` | Gauge | ESXi | 1 while the exporter waits after a failed login to the host. The exporter sets the value when a read of the host ends, so the value can stay 1 for up to one `esxi.interval` after the wait ends. |
| `hypervisor_push_failures_total{host}` | Counter | Proxmox | Pushes that failed |
| `hypervisor_push_dropped_total{host}` | Counter | Proxmox | Unsent pushes that the exporter deleted. The exporter deletes unsent data that is older than `push.max_buffer_age`. It also deletes the oldest unsent data when all unsent data is more than 16 MiB (compressed). An increase means lost data. |
| `hypervisor_push_buffered{host}` | Gauge | Proxmox | Unsent pushes in memory |

If a read fails, the exporter keeps the samples of the last successful read of
that host (ESXi) or reader (Proxmox). Exactly 3 intervals of that host or
reader after the end of that read, it deletes them. A timer does this, so the
samples are deleted also when no read ends (for example a read that hangs).
The `hypervisor_collector_*` series always stay. Use
`hypervisor_collector_success` and
`hypervisor_collector_last_success_timestamp_seconds` to find old data.

## Host

### Information

| Metric | Type | Platform | Description |
| --- | --- | --- | --- |
| `hypervisor_host_info{host, platform, version, vendor, model, serial, cpu_model}` | Gauge | Both | Always 1. `version`: ESXi version and build, or `pve-manager` version. |
| `hypervisor_host_boot_time_seconds{host}` | Gauge | Both | Boot time (Unix time). ESXi: the time of the newest `sys.uptime.latest` sample minus the uptime, not `runtime.bootTime` (which stays wrong when the clock was wrong at boot). The value changes only when the result changes by more than 60 s, for example after a reboot or a clock step. Proxmox: `btime` from `/proc/stat`. |
| `hypervisor_host_maintenance_mode{host}` | Gauge | ESXi | 1 if the host is in maintenance mode |
| `hypervisor_host_overall_health{host, state}` | Gauge | ESXi | `overallStatus` of the host, as a [health value](#health-values) |

### Autostart

The default autostart settings of an ESXi host (`config.defaults` of the
`HostAutoStartManager`). The setting of each VM is
`hypervisor_vm_autostart_enabled`.

| Metric | Type | Platform | Description |
| --- | --- | --- | --- |
| `hypervisor_host_autostart_enabled{host}` | Gauge | ESXi | 1 if the host starts and stops its VMs with the system (`defaults.enabled`). 0 if the value is not set. |
| `hypervisor_host_autostart_start_delay_seconds{host}` | Gauge | ESXi | The wait after the start of a VM before the host starts the next VM (`defaults.startDelay`) |
| `hypervisor_host_autostart_stop_delay_seconds{host}` | Gauge | ESXi | The longest wait for a VM to stop before the host stops the next VM (`defaults.stopDelay`) |
| `hypervisor_host_autostart_wait_for_heartbeat{host}` | Gauge | ESXi | 1 if a start waits for VMware Tools (`defaults.waitForHeartbeat`). The host then starts the next VM when VMware Tools runs in the started VM, or at the end of the start delay. 0 if the value is not set. |
| `hypervisor_host_autostart_stop_action{host, action}` | Gauge | ESXi | Always 1. `action`: `defaults.stopAction` in lowercase, for example `guestshutdown`, `poweroff`, `suspend` or `none`. No series if the host has no stop action. |

The exporter reads the autostart settings with the same property request as
the other properties. If the host has no autostart manager, or if the account
cannot read its `config`, the host has no autostart series and its VMs have no
`hypervisor_vm_autostart_enabled` series. This is not a read error. The
exporter logs this one time at the `info` level.

### CPU

| Metric | Type | Platform | Description |
| --- | --- | --- | --- |
| `hypervisor_host_cpu_count{host}` | Gauge | Both | Number of CPUs that the platform counts as 100 %. ESXi: physical cores. Proxmox: logical CPUs. |
| `hypervisor_host_cpu_sockets{host}` | Gauge | Both | CPU sockets |
| `hypervisor_host_cpu_cores{host}` | Gauge | Both | Physical cores |
| `hypervisor_host_cpu_threads{host}` | Gauge | Both | Logical CPUs |
| `hypervisor_host_cpu_frequency_hertz{host}` | Gauge | Both | Nominal frequency of one CPU |
| `hypervisor_host_cpu_used_seconds_total{host}` | Counter | Both | CPU time in use, summed over all CPUs. ESXi: from `cpu.usagemhz`. Proxmox: `/proc/stat` user, nice, system, irq, softirq and steal. |
| `hypervisor_host_pressure_stall_seconds_total{host, resource, scope}` | Counter | Proxmox | Pressure stall time from `/proc/pressure/*`. `resource`: `cpu`, `memory`, `io`. `scope`: `some`, `full`. |

### Memory

| Metric | Type | Platform | Description |
| --- | --- | --- | --- |
| `hypervisor_host_memory_total_bytes{host}` | Gauge | Both | Physical memory |
| `hypervisor_host_memory_bytes{host, memory_type}` | Gauge | Both | Memory by type. The types add up to the total (see the next table). |
| `hypervisor_host_memory_active_bytes{host}` | Gauge | ESXi | `mem.active` |
| `hypervisor_host_memory_balloon_bytes{host}` | Gauge | ESXi | `mem.vmmemctl`: memory that the balloon drivers took back from VMs |
| `hypervisor_host_memory_compressed_bytes{host}` | Gauge | ESXi | `mem.compressed` |
| `hypervisor_host_memory_sharing_saved_bytes{host}` | Gauge | Both | Memory saved by page sharing. ESXi: `mem.shared` − `mem.sharedcommon`. Proxmox: KSM `pages_sharing` × page size. |
| `hypervisor_host_memory_swap_total_bytes{host}` | Gauge | Proxmox | `SwapTotal` |
| `hypervisor_host_memory_swap_used_bytes{host}` | Gauge | Both | ESXi: `mem.swapused`. Proxmox: `SwapTotal` − `SwapFree`. |
| `hypervisor_host_memory_swap_in_bytes_total{host}` | Counter | Both | ESXi: `mem.swapinRate`. Proxmox: `pswpin` × page size. |
| `hypervisor_host_memory_swap_out_bytes_total{host}` | Counter | Both | ESXi: `mem.swapoutRate`. Proxmox: `pswpout` × page size. |

Values of the `memory_type` label of `hypervisor_host_memory_bytes`:

| `memory_type` | ESXi | Proxmox |
| --- | --- | --- |
| `used` | `mem.consumed` | `MemTotal` − `MemFree` − `cache` |
| `cache` | Not used | `MemAvailable` − `MemFree` (memory that the kernel can free), minimum 0 |
| `free` | Total − `mem.consumed` | `MemFree` |

### Disks

On ESXi, a host disk is a storage device (LUN). On Proxmox, a host disk is a
whole block device that has a `device` link in `/sys/block`: no partitions,
no device-mapper devices, no `loop` and no `zram` devices, and no devices
with removable media (`removable` = 1, for example `sr0`). With a RAID
controller, one disk is one logical drive.

| Metric | Type | Platform | Description |
| --- | --- | --- | --- |
| `hypervisor_host_disk_capacity_bytes{host, disk, model}` | Gauge | Both | Size of the disk. `model`: ESXi: the model of the LUN. Proxmox: `/sys/block/<disk>/device/model`. |
| `hypervisor_host_disk_reads_completed_total{host, disk}` | Counter | Both | Read operations |
| `hypervisor_host_disk_writes_completed_total{host, disk}` | Counter | Both | Write operations |
| `hypervisor_host_disk_read_bytes_total{host, disk}` | Counter | Both | Bytes read |
| `hypervisor_host_disk_written_bytes_total{host, disk}` | Counter | Both | Bytes written |
| `hypervisor_host_disk_read_time_seconds_total{host, disk}` | Counter | Both | Total time of all read operations |
| `hypervisor_host_disk_write_time_seconds_total{host, disk}` | Counter | Both | Total time of all write operations |
| `hypervisor_host_disk_stage_time_seconds_total{host, disk, stage}` | Counter | ESXi | Time of all operations in one stage. `stage`: `device`, `kernel`, `queue`. |
| `hypervisor_host_disk_commands_aborted_total{host, disk}` | Counter | ESXi | `disk.commandsAborted` |
| `hypervisor_host_disk_bus_resets_total{host, disk}` | Counter | ESXi | `disk.busResets` |
| `hypervisor_host_disk_io_errors_total{host, disk}` | Counter | Proxmox | `/sys/block/<disk>/device/ioerr_cnt` |

### Network

On Proxmox, the exporter skips `lo`, the VM interfaces (`tap*`), the LXC
container interfaces (`veth*`) and the firewall interfaces (`fwbr*`, `fwpr*`,
`fwln*`).

| Metric | Type | Platform | Description |
| --- | --- | --- | --- |
| `hypervisor_host_network_up{host, interface, kind}` | Gauge | Both | 1 if the link is up. ESXi: 1 if the NIC has a link speed. Proxmox: 1 if `operstate` is `up`. If `operstate` is `unknown`, the value of `carrier`. Else 0. |
| `hypervisor_host_network_speed_bytes{host, interface, kind}` | Gauge | Both | Link speed in bytes per second |
| `hypervisor_host_network_receive_bytes_total{host, interface, kind}` | Counter | Both | Bytes received |
| `hypervisor_host_network_transmit_bytes_total{host, interface, kind}` | Counter | Both | Bytes sent |
| `hypervisor_host_network_receive_packets_total{host, interface, kind}` | Counter | Both | Packets received |
| `hypervisor_host_network_transmit_packets_total{host, interface, kind}` | Counter | Both | Packets sent |
| `hypervisor_host_network_receive_broadcast_packets_total{host, interface, kind}` | Counter | ESXi | Broadcast packets received. A part of `hypervisor_host_network_receive_packets_total`. |
| `hypervisor_host_network_transmit_broadcast_packets_total{host, interface, kind}` | Counter | ESXi | Broadcast packets sent. A part of `hypervisor_host_network_transmit_packets_total`. |
| `hypervisor_host_network_receive_multicast_packets_total{host, interface, kind}` | Counter | ESXi | Multicast packets received. A part of `hypervisor_host_network_receive_packets_total`. |
| `hypervisor_host_network_transmit_multicast_packets_total{host, interface, kind}` | Counter | ESXi | Multicast packets sent. A part of `hypervisor_host_network_transmit_packets_total`. |
| `hypervisor_host_network_receive_drops_total{host, interface, kind}` | Counter | Both | Received packets dropped |
| `hypervisor_host_network_transmit_drops_total{host, interface, kind}` | Counter | Both | Packets to send that were dropped |
| `hypervisor_host_network_receive_errors_total{host, interface, kind}` | Counter | Both | Receive errors |
| `hypervisor_host_network_transmit_errors_total{host, interface, kind}` | Counter | Both | Send errors |

### Power, sensors and hardware health

| Metric | Type | Platform | Description |
| --- | --- | --- | --- |
| `hypervisor_host_power_watts{host}` | Gauge | Both | Power of the server. ESXi: `power.power`. Proxmox: DCMI power reading. |
| `hypervisor_host_sensor_value{host, sensor, sensor_type, unit, role}` | Gauge | Both | Sensor value. `unit`: `celsius`, `rpm`, `percent`, `volts`, `amperes`, `watts` or `other`. IPMI: only for threshold sensors (event/reading type 0x01) from Full SDR records with an analog data format, and only if a reading is available and the value is finite. |
| `hypervisor_host_sensor_health{host, sensor, sensor_type, role, state}` | Gauge | Both | Sensor state, as a [health value](#health-values) |
| `hypervisor_host_sensor_timestamp_seconds{host, sensor, sensor_type, role}` | Gauge | ESXi | The time of the reading from the ESXi `timeStamp` field. Use it to find old sensor data. No series if the `timeStamp` value is not in RFC 3339 format. |
| `hypervisor_host_sel_entries{host}` | Gauge | Proxmox | Entries in the IPMI system event log. An increase means a new hardware event. |
| `hypervisor_host_storage_health{host, component, name, state}` | Gauge | Both | Health of each storage part, as a [health value](#health-values). `component`: `controller`, `cache`, `battery`, `logical_drive`, `physical_drive` or `other`. ESXi: from `hardwareStatusInfo.storageStatusInfo`. Proxmox: from `ssacli` or `storcli`. See [storage part names](#storage-part-names). |
| `hypervisor_host_hardware_health{host, component, name, state}` | Gauge | ESXi | Health of memory and CPU parts from `hardwareStatusInfo`. `component`: `memory` or `cpu`. |

### Sensor types

The `sensor_type` label has six fixed values. The exporter converts the type
from the source to one of them:

| `sensor_type` | ESXi (`HostNumericSensorType`) | IPMI sensor type (Proxmox) |
| --- | --- | --- |
| `temperature` | `temperature` | Temperature |
| `fan` | `fan` | Fan |
| `voltage` | `voltage` | Voltage |
| `current` | No such type | Current |
| `power` | `power` | Sensors with the unit watts |
| `other` | All other types, for example `processor`, `memory`, `storage`, `systemBoard`, `battery` | All other types, for example Processor, Memory, Drive Slot, Power Supply status |

A sensor of the type `other` is still exported, with its value and its health.
The `sensor` label has its full vendor name.

### Storage part names

The `name` label of `hypervisor_host_storage_health` has these values:

| Source | `component` | `name` |
| --- | --- | --- |
| ESXi | From the name (see below) | The name in `storageStatusInfo` |
| `ssacli` | `controller` | `<controller>`: the controller heading without ` (sn: ...)`, for example `Smart Array P440ar in Slot 0 (Embedded)` |
| `ssacli` | `cache` | `<controller>/cache`, from the `Cache Status` line |
| `ssacli` | `battery` | `<controller>/battery`, from the `Battery/Capacitor Status` line |
| `ssacli` | `other` | `<controller>/other`, from each other `... Status` line |
| `ssacli` | `logical_drive` | `<controller>/logicaldrive <id>`, for example `.../logicaldrive 1` |
| `ssacli` | `physical_drive` | `<controller>/physicaldrive <id>`, for example `.../physicaldrive 1I:1:1` |
| `storcli` | `controller` | `c<n>`, for example `c0` |
| `storcli` | `battery` | `c<n>/battery`, from `Cachevault_Info` or `BBU_Info` |
| `storcli` | `logical_drive` | `c<n>/v<vd>`, for example `c0/v0` |
| `storcli` | `physical_drive` | `c<n>/e<eid>/s<slot>`, for example `c0/e252/s0`. A drive without an enclosure: `c<n>/s<slot>`. |
| Unsupported driver | `controller` | The PCI address, for example `0000:5e:00.0`. `state="unsupported driver <driver>"`, or `state="no driver"` if the device has no driver. |

`storcli` gives no state text for the controller cache, so a MegaRAID
controller has no `cache` part.

ESXi `component`: the exporter looks for these words in the lowercase name, in
this order. The first word that it finds gives the component: `controller`,
`cache`, `battery`, `logical` or `volume` (`logical_drive`), `disk` or `drive`
(`physical_drive`). If it finds no word, the component is `other`.

The `name` label of `hypervisor_host_hardware_health` is the name in
`memoryStatusInfo` or `cpuStatusInfo`.

## Storage

ESXi datastores and Proxmox storages. Proxmox: only the storage types
`lvmthin` and `dir` from `/etc/pve/storage.cfg`. The exporter skips a storage
that has `disable`, and a storage that has a `nodes` list without the short
host name of this host.

| Metric | Type | Platform | Description |
| --- | --- | --- | --- |
| `hypervisor_storage_capacity_bytes{host, storage, storage_type}` | Gauge | Both | Size. `dir`: `Blocks` × `Bsize` from `statfs`, as Proxmox VE. No series for a `dir` storage with health 2, or for a thin pool with `fail` or `missing`. |
| `hypervisor_storage_used_bytes{host, storage, storage_type}` | Gauge | Both | Used space. Thin pool: data used. `dir`: (`Blocks` − `Bfree`) × `Bsize` from `statfs`, as Proxmox VE. No series for a `dir` storage with health 2, or for a thin pool with `fail` or `missing`. |
| `hypervisor_storage_provisioned_bytes{host, storage, storage_type}` | Gauge | ESXi | Used space plus the space that thin disks can still use |
| `hypervisor_storage_metadata_capacity_bytes{host, storage, storage_type}` | Gauge | Proxmox | Thin pool metadata size. No series for a thin pool with `fail` or `missing`. |
| `hypervisor_storage_metadata_used_bytes{host, storage, storage_type}` | Gauge | Proxmox | Thin pool metadata used. No series for a thin pool with `fail` or `missing`. |
| `hypervisor_storage_health{host, storage, storage_type, state}` | Gauge | Both | Storage health, as a [health value](#health-values). ESXi: 0 `accessible`, 2 `inaccessible`. Thin pool: from the pool mode. `dir`: 0 `ok`, 2 `missing`, 2 `not_mounted`, 2 `not_responding`. |

On Proxmox, the `host` reader reads the storages at each `proxmox.interval`.
It does not need the `proxmox.storage` section.

A shared ESXi datastore has one series from each host that uses it. To get one
value, use `max by (storage) (...)`.

## VMs

### Information and state

| Metric | Type | Platform | Description |
| --- | --- | --- | --- |
| `hypervisor_vm_info{host, vm, vm_id, guest_os}` | Gauge | Both | Always 1. `guest_os`: ESXi `guestId`, Proxmox `ostype`. |
| `hypervisor_vm_running{host, vm, vm_id}` | Gauge | Both | 1 if the VM runs. ESXi: 0 if the VM is off or suspended. Proxmox: 1 if the QEMU process of the VM exists: the pid file exists, `/proc/<pid>/stat` exists, and `/proc/<pid>/cgroup` contains `/qemu.slice/<vmid>.scope`. Thus a process that got the same PID later does not count. A paused VM counts as running, because the exporter does not use QMP. |
| `hypervisor_vm_boot_time_seconds{host, vm, vm_id}` | Gauge | Both | Start time of a running VM (Unix time) |
| `hypervisor_vm_snapshots{host, vm, vm_id}` | Gauge | Both | Number of snapshots |
| `hypervisor_vm_snapshot_oldest_timestamp_seconds{host, vm, vm_id}` | Gauge | Both | Time of the oldest snapshot. No series if the VM has no snapshot. |
| `hypervisor_vm_tools_running{host, vm, vm_id}` | Gauge | ESXi | 1 if VMware Tools runs in the guest |
| `hypervisor_vm_autostart_enabled{host, vm, vm_id}` | Gauge | Both | 1 if the VM starts when the host starts. ESXi: the `startAction` of the VM in `powerInfo` of the autostart settings is `powerOn` (in any case). 0 if the VM is not in `powerInfo`. The value does not include the switch of the host: see `hypervisor_host_autostart_enabled`. No series if the exporter cannot read the autostart settings (see [autostart](#autostart)). Proxmox: `onboot: 1` in the VM configuration. No series for a template (ESXi `config.template`, Proxmox `template: 1`). |

### CPU

| Metric | Type | Platform | Description |
| --- | --- | --- | --- |
| `hypervisor_vm_cpu_count{host, vm, vm_id}` | Gauge | Both | Virtual CPUs |
| `hypervisor_vm_cpu_used_seconds_total{host, vm, vm_id}` | Counter | Both | CPU time in use, summed over all vCPUs. ESXi: from `cpu.usagemhz`. Proxmox: `usage_usec` in the cgroup `cpu.stat`, which also includes the QEMU I/O threads. |
| `hypervisor_vm_cpu_ready_seconds_total{host, vm, vm_id}` | Counter | Both | Time that vCPUs were ready to run but waited for a physical CPU. ESXi: `cpu.ready`. Proxmox: the run delay of the vCPU threads (`/proc/<pid>/task/<tid>/schedstat`). |
| `hypervisor_vm_cpu_costop_seconds_total{host, vm, vm_id}` | Counter | ESXi | `cpu.costop`. KVM has no co-scheduling, so Proxmox has no such value. |
| `hypervisor_vm_cpu_limited_seconds_total{host, vm, vm_id}` | Counter | Both | Time that a CPU limit stopped the VM. ESXi: `cpu.maxlimited`. Proxmox: `throttled_usec` in the cgroup `cpu.stat`. |
| `hypervisor_vm_pressure_stall_seconds_total{host, vm, vm_id, resource, scope}` | Counter | Proxmox | Pressure stall time from the cgroup `cpu.pressure`, `memory.pressure` and `io.pressure` |

### Memory

| Metric | Type | Platform | Description |
| --- | --- | --- | --- |
| `hypervisor_vm_memory_assigned_bytes{host, vm, vm_id}` | Gauge | Both | Memory in the VM configuration |
| `hypervisor_vm_memory_used_bytes{host, vm, vm_id}` | Gauge | Both | Host memory that the VM uses. ESXi: `mem.consumed`. Proxmox: cgroup `memory.current`. |
| `hypervisor_vm_memory_active_bytes{host, vm, vm_id}` | Gauge | ESXi | `mem.active` |
| `hypervisor_vm_memory_balloon_bytes{host, vm, vm_id}` | Gauge | ESXi | `mem.vmmemctl` |
| `hypervisor_vm_memory_swapped_bytes{host, vm, vm_id}` | Gauge | Both | ESXi: `mem.swapped`. Proxmox: cgroup `memory.swap.current`. |
| `hypervisor_vm_memory_compressed_bytes{host, vm, vm_id}` | Gauge | ESXi | `mem.zipped`. The exporter reads the counter `mem.zipped.latest`, because ESXi has no `mem.zipped.average`. |
| `hypervisor_vm_memory_overhead_bytes{host, vm, vm_id}` | Gauge | ESXi | `mem.overhead` |

### Disks

On Proxmox, the exporter finds the VM disks from the device-mapper names, for
example `pve-vm--105--disk--0`, and the drives in the VM configuration.

| Metric | Type | Platform | Description |
| --- | --- | --- | --- |
| `hypervisor_vm_disk_capacity_bytes{host, vm, vm_id, disk, storage}` | Gauge | Both | Size of the virtual disk |
| `hypervisor_vm_disk_reads_completed_total{host, vm, vm_id, disk}` | Counter | Both | Read operations |
| `hypervisor_vm_disk_writes_completed_total{host, vm, vm_id, disk}` | Counter | Both | Write operations |
| `hypervisor_vm_disk_read_bytes_total{host, vm, vm_id, disk}` | Counter | Both | Bytes read |
| `hypervisor_vm_disk_written_bytes_total{host, vm, vm_id, disk}` | Counter | Both | Bytes written |
| `hypervisor_vm_disk_read_time_seconds_total{host, vm, vm_id, disk}` | Counter | Both | Total time of all read operations |
| `hypervisor_vm_disk_write_time_seconds_total{host, vm, vm_id, disk}` | Counter | Both | Total time of all write operations |

### Network

On Proxmox, the data comes from the `tap<vmid>i<n>` interfaces. The exporter
changes the direction: what the tap interface sends, the VM receives.

| Metric | Type | Platform | Description |
| --- | --- | --- | --- |
| `hypervisor_vm_network_receive_bytes_total{host, vm, vm_id, interface}` | Counter | Both | Bytes that the VM received |
| `hypervisor_vm_network_transmit_bytes_total{host, vm, vm_id, interface}` | Counter | Both | Bytes that the VM sent |
| `hypervisor_vm_network_receive_packets_total{host, vm, vm_id, interface}` | Counter | Both | Packets that the VM received |
| `hypervisor_vm_network_transmit_packets_total{host, vm, vm_id, interface}` | Counter | Both | Packets that the VM sent |
| `hypervisor_vm_network_receive_broadcast_packets_total{host, vm, vm_id, interface}` | Counter | ESXi | Broadcast packets that the VM received. A part of `hypervisor_vm_network_receive_packets_total`. |
| `hypervisor_vm_network_transmit_broadcast_packets_total{host, vm, vm_id, interface}` | Counter | ESXi | Broadcast packets that the VM sent. A part of `hypervisor_vm_network_transmit_packets_total`. |
| `hypervisor_vm_network_receive_multicast_packets_total{host, vm, vm_id, interface}` | Counter | ESXi | Multicast packets that the VM received. A part of `hypervisor_vm_network_receive_packets_total`. |
| `hypervisor_vm_network_transmit_multicast_packets_total{host, vm, vm_id, interface}` | Counter | ESXi | Multicast packets that the VM sent. A part of `hypervisor_vm_network_transmit_packets_total`. |
| `hypervisor_vm_network_receive_drops_total{host, vm, vm_id, interface}` | Counter | Both | Packets to the VM that were dropped |
| `hypervisor_vm_network_transmit_drops_total{host, vm, vm_id, interface}` | Counter | Both | Packets from the VM that were dropped |

## PromQL examples

| Value | Query |
| --- | --- |
| Host CPU % | `100 * rate(hypervisor_host_cpu_used_seconds_total[5m]) / hypervisor_host_cpu_count` |
| Host CPU in Hz | `rate(hypervisor_host_cpu_used_seconds_total[5m]) * hypervisor_host_cpu_frequency_hertz` |
| VM CPU % | `100 * rate(hypervisor_vm_cpu_used_seconds_total[5m]) / hypervisor_vm_cpu_count` |
| VM CPU in Hz | `rate(hypervisor_vm_cpu_used_seconds_total[5m]) * on (host) group_left hypervisor_host_cpu_frequency_hertz` |
| VM CPU ready % (for each vCPU) | `100 * rate(hypervisor_vm_cpu_ready_seconds_total[5m]) / hypervisor_vm_cpu_count` |
| Host memory used % | `100 * hypervisor_host_memory_bytes{memory_type="used"} / hypervisor_host_memory_total_bytes` |
| VM disk IOPS | `rate(hypervisor_vm_disk_reads_completed_total[5m]) + rate(hypervisor_vm_disk_writes_completed_total[5m])` |
| VM disk read latency (s) | `rate(hypervisor_vm_disk_read_time_seconds_total[5m]) / rate(hypervisor_vm_disk_reads_completed_total[5m])` |
| Host interface PPS | `rate(hypervisor_host_network_receive_packets_total{kind="physical"}[5m])` |
| VM interface bytes per second | `rate(hypervisor_vm_network_transmit_bytes_total[5m])` |
| Storage used % | `100 * max by (storage) (hypervisor_storage_used_bytes) / max by (storage) (hypervisor_storage_capacity_bytes)` |

## Alert examples

| Alert | Query |
| --- | --- |
| A disk or a RAID part failed | `max by (host) (hypervisor_host_storage_health) == 2` |
| Inlet temperature is high | `hypervisor_host_sensor_value{sensor_type="temperature", role="inlet"} > 40` |
| A sensor is in a critical state | `hypervisor_host_sensor_health == 2` |
| No data from a reader | `time() - hypervisor_collector_last_success_timestamp_seconds > 900` |
| ESXi login fails | `hypervisor_esxi_login_backoff == 1` |
| Lost data on a Proxmox host | `increase(hypervisor_push_dropped_total[1h]) > 0` |
| Thin pool almost full | `hypervisor_storage_used_bytes{storage_type="lvmthin"} / hypervisor_storage_capacity_bytes{storage_type="lvmthin"} > 0.9` |
| Thin pool is not writable | `hypervisor_storage_health{storage_type="lvmthin"} == 2` |
| A VM does not start with its host | `hypervisor_vm_autostart_enabled == 0` |
| Autostart is off on a host | `hypervisor_host_autostart_enabled == 0` |

The alert for missing data from a whole host must not use these metrics,
because they stop with the host. Use `absent_over_time()` or the MetricsQL
`lag()` function on `hypervisor_collector_success`.
