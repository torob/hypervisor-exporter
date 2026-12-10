// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package esxi

import (
	"github.com/vmware/govmomi/vim25/types"

	"github.com/torob/hypervisor-exporter/internal/esxi/perf"
	"github.com/torob/hypervisor-exporter/internal/metric"
)

// instKind tells which instances of a counter the exporter asks for and
// how it makes the label value from an instance.
type instKind uint8

const (
	instAggregate instKind = iota // Instance "": no instance label.
	instHostDisk                  // Instance "*": each instance that is not empty.
	instHostNIC                   // Instance "*": each vmnic* instance.
	instVMDisk                    // Instance "*": each instance that is not empty.
	instVMNIC                     // Instance "*": the NIC device key, as net<N>.
)

// special marks host memory counters that make a sample with other values.
type special uint8

const (
	specialNone         special = iota
	specialMemUsed              // mem.consumed: memory_type used and free.
	specialShared               // mem.shared: sharing saved = max(0, shared - sharedcommon).
	specialSharedCommon         // mem.sharedcommon: see specialShared.
)

// counterDef is one row of the counter table.
type counterDef struct {
	name    string // <group>.<name>.<rollup>
	conv    perf.Conv
	inst    instKind
	desc    *metric.Desc
	stage   string // The stage label of hypervisor_host_disk_stage_time_seconds_total.
	special special
	// readOps and writeOps are the names of the ops counters, for the
	// latency conversions.
	readOps, writeOps string
}

const (
	diskReadOps   = "disk.numberReadAveraged.average"
	diskWriteOps  = "disk.numberWriteAveraged.average"
	vdiskReadOps  = "virtualDisk.numberReadAveraged.average"
	vdiskWriteOps = "virtualDisk.numberWriteAveraged.average"
)

// hostCounters is the counter table of the host (implementation notes §4).
var hostCounters = []counterDef{
	{name: "cpu.usagemhz.average", conv: perf.MHz, desc: metric.HostCPUUsedSecondsTotal},
	{name: "mem.consumed.average", conv: perf.GaugeKB, desc: metric.HostMemoryBytes, special: specialMemUsed},
	{name: "mem.active.average", conv: perf.GaugeKB, desc: metric.HostMemoryActiveBytes},
	{name: "mem.vmmemctl.average", conv: perf.GaugeKB, desc: metric.HostMemoryBalloonBytes},
	{name: "mem.compressed.average", conv: perf.GaugeKB, desc: metric.HostMemoryCompressedBytes},
	{name: "mem.shared.average", conv: perf.GaugeKB, desc: metric.HostMemorySharingSavedBytes, special: specialShared},
	{name: "mem.sharedcommon.average", conv: perf.GaugeKB, desc: metric.HostMemorySharingSavedBytes, special: specialSharedCommon},
	{name: "mem.swapused.average", conv: perf.GaugeKB, desc: metric.HostMemorySwapUsedBytes},
	{name: "mem.swapinRate.average", conv: perf.KBps, desc: metric.HostMemorySwapInBytesTotal},
	{name: "mem.swapoutRate.average", conv: perf.KBps, desc: metric.HostMemorySwapOutBytesTotal},
	{name: "power.power.average", conv: perf.Gauge, desc: metric.HostPowerWatts},
	// The boot time from the uptime, not runtime.bootTime: hostd keeps the
	// clock time at boot, also when the clock was wrong and changed later.
	{name: "sys.uptime.latest", conv: perf.Start, desc: metric.HostBootTimeSeconds},

	{name: diskReadOps, conv: perf.Rate, inst: instHostDisk, desc: metric.HostDiskReadsCompletedTotal},
	{name: diskWriteOps, conv: perf.Rate, inst: instHostDisk, desc: metric.HostDiskWritesCompletedTotal},
	{name: "disk.read.average", conv: perf.KBps, inst: instHostDisk, desc: metric.HostDiskReadBytesTotal},
	{name: "disk.write.average", conv: perf.KBps, inst: instHostDisk, desc: metric.HostDiskWrittenBytesTotal},
	{name: "disk.totalReadLatency.average", conv: perf.ReadLatency, inst: instHostDisk, desc: metric.HostDiskReadTimeSecondsTotal, readOps: diskReadOps},
	{name: "disk.totalWriteLatency.average", conv: perf.WriteLatency, inst: instHostDisk, desc: metric.HostDiskWriteTimeSecondsTotal, writeOps: diskWriteOps},
	{name: "disk.deviceLatency.average", conv: perf.StageLatency, inst: instHostDisk, desc: metric.HostDiskStageTimeSecondsTotal, stage: "device", readOps: diskReadOps, writeOps: diskWriteOps},
	{name: "disk.kernelLatency.average", conv: perf.StageLatency, inst: instHostDisk, desc: metric.HostDiskStageTimeSecondsTotal, stage: "kernel", readOps: diskReadOps, writeOps: diskWriteOps},
	{name: "disk.queueLatency.average", conv: perf.StageLatency, inst: instHostDisk, desc: metric.HostDiskStageTimeSecondsTotal, stage: "queue", readOps: diskReadOps, writeOps: diskWriteOps},
	{name: "disk.commandsAborted.summation", conv: perf.Count, inst: instHostDisk, desc: metric.HostDiskCommandsAbortedTotal},
	{name: "disk.busResets.summation", conv: perf.Count, inst: instHostDisk, desc: metric.HostDiskBusResetsTotal},

	{name: "net.bytesRx.average", conv: perf.KBps, inst: instHostNIC, desc: metric.HostNetworkReceiveBytesTotal},
	{name: "net.bytesTx.average", conv: perf.KBps, inst: instHostNIC, desc: metric.HostNetworkTransmitBytesTotal},
	{name: "net.packetsRx.summation", conv: perf.Count, inst: instHostNIC, desc: metric.HostNetworkReceivePacketsTotal},
	{name: "net.packetsTx.summation", conv: perf.Count, inst: instHostNIC, desc: metric.HostNetworkTransmitPacketsTotal},
	{name: "net.droppedRx.summation", conv: perf.Count, inst: instHostNIC, desc: metric.HostNetworkReceiveDropsTotal},
	{name: "net.droppedTx.summation", conv: perf.Count, inst: instHostNIC, desc: metric.HostNetworkTransmitDropsTotal},
	{name: "net.errorsRx.summation", conv: perf.Count, inst: instHostNIC, desc: metric.HostNetworkReceiveErrorsTotal},
	{name: "net.errorsTx.summation", conv: perf.Count, inst: instHostNIC, desc: metric.HostNetworkTransmitErrorsTotal},
	{name: "net.broadcastRx.summation", conv: perf.Count, inst: instHostNIC, desc: metric.HostNetworkReceiveBroadcastPacketsTotal},
	{name: "net.broadcastTx.summation", conv: perf.Count, inst: instHostNIC, desc: metric.HostNetworkTransmitBroadcastPacketsTotal},
	{name: "net.multicastRx.summation", conv: perf.Count, inst: instHostNIC, desc: metric.HostNetworkReceiveMulticastPacketsTotal},
	{name: "net.multicastTx.summation", conv: perf.Count, inst: instHostNIC, desc: metric.HostNetworkTransmitMulticastPacketsTotal},
}

// vmCounters is the counter table of a VM (implementation notes §4).
var vmCounters = []counterDef{
	{name: "cpu.usagemhz.average", conv: perf.MHz, desc: metric.VMCPUUsedSecondsTotal},
	{name: "cpu.ready.summation", conv: perf.MilliSum, desc: metric.VMCPUReadySecondsTotal},
	{name: "cpu.costop.summation", conv: perf.MilliSum, desc: metric.VMCPUCostopSecondsTotal},
	{name: "cpu.maxlimited.summation", conv: perf.MilliSum, desc: metric.VMCPULimitedSecondsTotal},
	{name: "mem.consumed.average", conv: perf.GaugeKB, desc: metric.VMMemoryUsedBytes},
	{name: "mem.active.average", conv: perf.GaugeKB, desc: metric.VMMemoryActiveBytes},
	{name: "mem.vmmemctl.average", conv: perf.GaugeKB, desc: metric.VMMemoryBalloonBytes},
	{name: "mem.swapped.average", conv: perf.GaugeKB, desc: metric.VMMemorySwappedBytes},
	{name: "mem.overhead.average", conv: perf.GaugeKB, desc: metric.VMMemoryOverheadBytes},
	{name: "mem.zipped.latest", conv: perf.GaugeKB, desc: metric.VMMemoryCompressedBytes},

	{name: vdiskReadOps, conv: perf.Rate, inst: instVMDisk, desc: metric.VMDiskReadsCompletedTotal},
	{name: vdiskWriteOps, conv: perf.Rate, inst: instVMDisk, desc: metric.VMDiskWritesCompletedTotal},
	{name: "virtualDisk.read.average", conv: perf.KBps, inst: instVMDisk, desc: metric.VMDiskReadBytesTotal},
	{name: "virtualDisk.write.average", conv: perf.KBps, inst: instVMDisk, desc: metric.VMDiskWrittenBytesTotal},
	{name: "virtualDisk.totalReadLatency.average", conv: perf.ReadLatency, inst: instVMDisk, desc: metric.VMDiskReadTimeSecondsTotal, readOps: vdiskReadOps},
	{name: "virtualDisk.totalWriteLatency.average", conv: perf.WriteLatency, inst: instVMDisk, desc: metric.VMDiskWriteTimeSecondsTotal, writeOps: vdiskWriteOps},

	{name: "net.bytesRx.average", conv: perf.KBps, inst: instVMNIC, desc: metric.VMNetworkReceiveBytesTotal},
	{name: "net.bytesTx.average", conv: perf.KBps, inst: instVMNIC, desc: metric.VMNetworkTransmitBytesTotal},
	{name: "net.packetsRx.summation", conv: perf.Count, inst: instVMNIC, desc: metric.VMNetworkReceivePacketsTotal},
	{name: "net.packetsTx.summation", conv: perf.Count, inst: instVMNIC, desc: metric.VMNetworkTransmitPacketsTotal},
	{name: "net.droppedRx.summation", conv: perf.Count, inst: instVMNIC, desc: metric.VMNetworkReceiveDropsTotal},
	{name: "net.droppedTx.summation", conv: perf.Count, inst: instVMNIC, desc: metric.VMNetworkTransmitDropsTotal},
	{name: "net.broadcastRx.summation", conv: perf.Count, inst: instVMNIC, desc: metric.VMNetworkReceiveBroadcastPacketsTotal},
	{name: "net.broadcastTx.summation", conv: perf.Count, inst: instVMNIC, desc: metric.VMNetworkTransmitBroadcastPacketsTotal},
	{name: "net.multicastRx.summation", conv: perf.Count, inst: instVMNIC, desc: metric.VMNetworkReceiveMulticastPacketsTotal},
	{name: "net.multicastTx.summation", conv: perf.Count, inst: instVMNIC, desc: metric.VMNetworkTransmitMulticastPacketsTotal},
}

// resolved is one counter of the table that the host has.
type resolved struct {
	def               *counterDef
	order             int // Row in the table, for the sample order.
	key               int32
	readOps, writeOps int32
}

// counterSet is the part of the counter table that the host has, for one
// entity type.
type counterSet struct {
	ids  []types.PerfMetricId // The metric IDs of the QueryPerf spec.
	byID map[int32]*resolved
}

// resolve makes the counter set of a table from the counter keys of the
// host. It leaves out the counters that the host does not have, and
// returns their names.
func resolve(table []counterDef, keys map[string]int32) (cs counterSet, missing []string) {
	cs.byID = make(map[int32]*resolved, len(table))
	for i := range table {
		d := &table[i]
		key, ok := keys[d.name]
		if !ok {
			missing = append(missing, d.name)
			continue
		}
		r := &resolved{def: d, order: i, key: key}
		if d.readOps != "" {
			r.readOps = keys[d.readOps]
		}
		if d.writeOps != "" {
			r.writeOps = keys[d.writeOps]
		}
		cs.byID[key] = r
		inst := ""
		if d.inst != instAggregate {
			inst = "*"
		}
		cs.ids = append(cs.ids, types.PerfMetricId{CounterId: key, Instance: inst})
	}
	return cs, missing
}

// counterKeys makes the map <group>.<name>.<rollup> to counter key.
func counterKeys(infos []types.PerfCounterInfo) map[string]int32 {
	keys := make(map[string]int32, len(infos))
	for i := range infos {
		c := &infos[i]
		if c.GroupInfo == nil || c.NameInfo == nil {
			continue
		}
		g := c.GroupInfo.GetElementDescription()
		n := c.NameInfo.GetElementDescription()
		if g == nil || n == nil {
			continue
		}
		keys[g.Key+"."+n.Key+"."+string(c.RollupType)] = c.Key
	}
	return keys
}
