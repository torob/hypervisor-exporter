// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package esxi

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/vmware/govmomi/vim25/types"

	"github.com/torob/hypervisor-exporter/internal/esxi/perf"
	"github.com/torob/hypervisor-exporter/internal/health"
	"github.com/torob/hypervisor-exporter/internal/metric"
	"github.com/torob/hypervisor-exporter/internal/sensor"
)

// scratch holds buffers that each read uses again. Nothing in it is part
// of a returned result.
type scratch struct {
	inv     inventory
	specs   []types.PerfQuerySpec
	times   []int64
	series  []perf.Series
	refs    []*resolved
	values  []float64
	pending []pending
	starts  map[string]string // See startActions.
}

func (s *scratch) newInventory() *inventory {
	clear(s.inv.vms)
	clear(s.inv.datastores)
	s.inv = inventory{vms: s.inv.vms[:0], datastores: s.inv.datastores[:0]}
	return &s.inv
}

// startActions returns the startAction of each VM in the powerInfo list of
// the autostart config, by VM reference value. It returns nil if cfg is nil.
func (s *scratch) startActions(cfg *types.HostAutoStartManagerConfig) map[string]string {
	if cfg == nil {
		return nil
	}
	if s.starts == nil {
		s.starts = make(map[string]string, len(cfg.PowerInfo))
	}
	for i := range cfg.PowerInfo {
		if p := &cfg.PowerInfo[i]; p.Key.Type == "VirtualMachine" {
			s.starts[p.Key.Value] = p.StartAction
		}
	}
	return s.starts
}

// pending is one sample from a counter, before the sort.
type pending struct {
	desc  *metric.Desc
	inst  string // Instance label value (disk, interface); "" for none.
	extra string // stage or memory_type label value.
	order int
	value float64
}

// labelBuf gives label slices from large blocks, so that a read makes few
// allocations. A block is never used again after the read.
type labelBuf struct {
	buf   []string
	total int // Number of label values of the read.
}

func (l *labelBuf) make(values ...string) []string {
	if cap(l.buf)-len(l.buf) < len(values) {
		l.buf = make([]string, 0, max(1024, len(values)))
	}
	start := len(l.buf)
	l.buf = append(l.buf, values...)
	l.total += len(values)
	return l.buf[start:len(l.buf):len(l.buf)]
}

// builder makes the samples of one read.
type builder struct {
	host    string
	out     []metric.Sample
	labels  labelBuf
	roles   *sensor.Roles
	hostMHz float64
	memory  float64 // Host memory in bytes.
}

func (b *builder) add(d *metric.Desc, v float64, labels ...string) {
	b.out = append(b.out, metric.Sample{Desc: d, Labels: b.labels.make(labels...), Value: v})
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func unixSeconds(t time.Time) float64 {
	return float64(t.Unix()) + float64(t.Nanosecond())/1e9
}

// samples makes the samples of one read. It also updates the counter
// state with the QueryPerf result.
func (c *Client) samples(inv *inventory, perfRes []types.BasePerfEntityMetricBase) []metric.Sample {
	h := inv.host
	b := &builder{
		host:    c.opt.Host,
		out:     make([]metric.Sample, 0, max(c.lastSamples, 64)),
		labels:  labelBuf{buf: make([]string, 0, max(c.lastLabels, 256))},
		roles:   c.opt.Roles,
		hostMHz: float64(h.hw.CpuMhz),
		memory:  float64(h.hw.MemorySize),
	}
	b.hostSamples(h, inv.autoStart)
	b.datastoreSamples(inv.datastores)

	starts := c.scratch.startActions(inv.autoStart)
	c.state.Begin()
	c.perfSamples(b, findMetric(perfRes, h.ref.Value, 0), c.sess.host, nil)
	hint := 1 // Index of the next VM in the QueryPerf result.
	for i := range inv.vms {
		vm := &inv.vms[i]
		b.vmSamples(vm, starts)
		if vm.running() {
			c.perfSamples(b, findMetric(perfRes, vm.ref.Value, hint), c.sess.vm, vm)
			hint++
		}
	}
	c.state.End()
	clear(c.scratch.series)
	clear(c.scratch.refs)
	clear(c.scratch.starts)
	c.lastSamples, c.lastLabels = len(b.out), b.labels.total
	return b.out
}

// findMetric returns the result of the entity. hint is the index of the
// entity in the request; normally the result has the same order.
func findMetric(res []types.BasePerfEntityMetricBase, entity string, hint int) *types.PerfEntityMetric {
	if hint < len(res) {
		if m, ok := res[hint].(*types.PerfEntityMetric); ok && m.Entity.Value == entity {
			return m
		}
	}
	for _, r := range res {
		if m, ok := r.(*types.PerfEntityMetric); ok && m.Entity.Value == entity {
			return m
		}
	}
	return nil
}

// hostSamples adds the samples of the host properties. autoStart is nil if
// the read has no autostart config: then the host has no autostart series.
func (b *builder) hostSamples(h *hostInfo, autoStart *types.HostAutoStartManagerConfig) {
	host := b.host
	version := h.product.Version
	if h.product.Build != "" {
		version += " build-" + h.product.Build
	}
	b.add(metric.HostInfo, 1, host, "esxi", version, strings.TrimSpace(h.hw.Vendor),
		strings.TrimSpace(h.hw.Model), h.serial, strings.TrimSpace(h.hw.CpuModel))
	b.add(metric.HostMaintenanceMode, boolValue(h.maintenance), host)
	v, state := health.ESXi(h.status)
	b.add(metric.HostOverallHealth, float64(v), host, state)

	b.add(metric.HostCPUCount, float64(h.hw.NumCpuCores), host)
	b.add(metric.HostCPUSockets, float64(h.hw.NumCpuPkgs), host)
	b.add(metric.HostCPUCores, float64(h.hw.NumCpuCores), host)
	b.add(metric.HostCPUThreads, float64(h.hw.NumCpuThreads), host)
	b.add(metric.HostCPUFrequencyHertz, float64(h.hw.CpuMhz)*1e6, host)
	b.add(metric.HostMemoryTotalBytes, float64(h.hw.MemorySize), host)
	if autoStart != nil {
		b.autoStartSamples(autoStart.Defaults)
	}

	for _, d := range h.disks {
		b.add(metric.HostDiskCapacityBytes, d.capacity, host, d.name, d.model)
	}
	for i := range h.pnics {
		n := &h.pnics[i]
		up := n.LinkSpeed != nil
		b.add(metric.HostNetworkUp, boolValue(up), host, n.Device, "physical")
		if up {
			b.add(metric.HostNetworkSpeedBytes, float64(n.LinkSpeed.SpeedMb)*1e6/8, host, n.Device, "physical")
		}
	}
	if h.health != nil {
		if info := h.health.SystemHealthInfo; info != nil {
			b.sensorSamples(info.NumericSensorInfo)
		}
		if hw := h.health.HardwareStatusInfo; hw != nil {
			b.hardwareSamples(hw)
		}
	}
}

// autoStartSamples adds the default autostart settings of the host. Nil
// defaults are the zero values. A pointer to a bool that is nil gives 0.
func (b *builder) autoStartSamples(d *types.AutoStartDefaults) {
	if d == nil {
		d = &types.AutoStartDefaults{}
	}
	isTrue := func(v *bool) bool { return v != nil && *v }
	b.add(metric.HostAutostartEnabled, boolValue(isTrue(d.Enabled)), b.host)
	b.add(metric.HostAutostartStartDelaySeconds, float64(d.StartDelay), b.host)
	b.add(metric.HostAutostartStopDelaySeconds, float64(d.StopDelay), b.host)
	b.add(metric.HostAutostartWaitForHeartbeat, boolValue(isTrue(d.WaitForHeartbeat)), b.host)
	if action := strings.ToLower(strings.TrimSpace(d.StopAction)); action != "" {
		b.add(metric.HostAutostartStopAction, 1, b.host, action)
	}
}

func (b *builder) sensorSamples(sensors []types.HostNumericSensorInfo) {
	var names sensor.Names
	for i := range sensors {
		s := &sensors[i]
		name := names.Unique(s.Name)
		typ := sensorType(s.SensorType)
		role := b.roles.Role(name, typ)
		b.add(metric.HostSensorValue, sensorValue(s.CurrentReading, s.UnitModifier), b.host, name,
			string(typ), string(sensorUnit(s.BaseUnits)), role)
		v, state := health.ESXi(elementKey(s.HealthState))
		b.add(metric.HostSensorHealth, float64(v), b.host, name, string(typ), role, state)
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(s.TimeStamp)); err == nil {
			b.add(metric.HostSensorTimestampSeconds, unixSeconds(t), b.host, name, string(typ), role)
		}
	}
}

func (b *builder) hardwareSamples(hw *types.HostHardwareStatusInfo) {
	var names sensor.Names
	for i := range hw.StorageStatusInfo {
		e := &hw.StorageStatusInfo[i].HostHardwareElementInfo
		name := names.Unique(e.Name)
		v, state := health.ESXi(elementKey(e.Status))
		b.add(metric.HostStorageHealth, float64(v), b.host, storageComponent(e.Name), name, state)
	}
	b.elementSamples(hw.MemoryStatusInfo, "memory")
	b.elementSamples(hw.CpuStatusInfo, "cpu")
}

func (b *builder) elementSamples(list []types.BaseHostHardwareElementInfo, component string) {
	var names sensor.Names
	for _, x := range list {
		if x == nil {
			continue
		}
		e := x.GetHostHardwareElementInfo()
		name := names.Unique(e.Name)
		v, state := health.ESXi(elementKey(e.Status))
		b.add(metric.HostHardwareHealth, float64(v), b.host, component, name, state)
	}
}

func elementKey(d types.BaseElementDescription) string {
	if d == nil {
		return ""
	}
	if e := d.GetElementDescription(); e != nil {
		return e.Key
	}
	return ""
}

// storageComponent returns the component of a storageStatusInfo name.
func storageComponent(name string) string {
	n := strings.ToLower(name)
	switch {
	case strings.Contains(n, "controller"):
		return "controller"
	case strings.Contains(n, "cache"):
		return "cache"
	case strings.Contains(n, "battery"):
		return "battery"
	case strings.Contains(n, "logical"), strings.Contains(n, "volume"):
		return "logical_drive"
	case strings.Contains(n, "disk"), strings.Contains(n, "drive"):
		return "physical_drive"
	}
	return "other"
}

func sensorType(s string) sensor.Type {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "temperature":
		return sensor.Temperature
	case "fan":
		return sensor.Fan
	case "voltage":
		return sensor.Voltage
	case "power":
		return sensor.Power
	}
	return sensor.Other
}

func sensorUnit(s string) sensor.Unit {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "degrees c":
		return sensor.Celsius
	case "rpm":
		return sensor.RPM
	case "percent", "%":
		return sensor.Percent
	case "volts":
		return sensor.Volts
	case "amps":
		return sensor.Amperes
	case "watts":
		return sensor.Watts
	}
	return sensor.UnitNone
}

var pow10 = [...]float64{1, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8, 1e9, 1e10, 1e11, 1e12, 1e13, 1e14, 1e15, 1e16, 1e17, 1e18}

// sensorValue returns reading * 10^modifier. A negative modifier divides
// by an exact power of ten, so that 235 and -1 give exactly 23.5.
func sensorValue(reading int64, modifier int32) float64 {
	v := float64(reading)
	m := int(modifier)
	switch {
	case m < 0 && -m < len(pow10):
		return v / pow10[-m]
	case m >= 0 && m < len(pow10):
		return v * pow10[m]
	}
	if m < 0 {
		return v / math.Pow10(-m)
	}
	return v * math.Pow10(m)
}

func (b *builder) datastoreSamples(list []datastoreInfo) {
	for i := range list {
		s := &list[i].summary
		typ := strings.ToLower(s.Type)
		used := float64(s.Capacity - s.FreeSpace)
		b.add(metric.StorageCapacityBytes, float64(s.Capacity), b.host, s.Name, typ)
		b.add(metric.StorageUsedBytes, used, b.host, s.Name, typ)
		b.add(metric.StorageProvisionedBytes, used+float64(s.Uncommitted), b.host, s.Name, typ)
		if s.Accessible {
			b.add(metric.StorageHealth, float64(health.OK), b.host, s.Name, typ, "accessible")
		} else {
			b.add(metric.StorageHealth, float64(health.Critical), b.host, s.Name, typ, "inaccessible")
		}
	}
}

// vmSamples adds the samples of the VM properties. starts is the result of
// startActions: nil if the read has no autostart config. Then the VM has no
// autostart series. A template has no autostart series.
func (b *builder) vmSamples(vm *vmInfo, starts map[string]string) {
	host, name, id := b.host, vm.name, vm.id
	b.add(metric.VMInfo, 1, host, name, id, vm.guestID)
	b.add(metric.VMRunning, boolValue(vm.running()), host, name, id)
	if starts != nil && !vm.template {
		// A VM that is not in powerInfo does not start with the host.
		b.add(metric.VMAutostartEnabled, boolValue(strings.EqualFold(starts[vm.ref.Value], "powerOn")), host, name, id)
	}
	if vm.running() && vm.bootTime != nil {
		b.add(metric.VMBootTimeSeconds, unixSeconds(*vm.bootTime), host, name, id)
	}
	b.add(metric.VMSnapshots, float64(vm.snapshots), host, name, id)
	if vm.snapshots > 0 {
		b.add(metric.VMSnapshotOldestTimestampSeconds, unixSeconds(vm.oldest), host, name, id)
	}
	b.add(metric.VMToolsRunning, boolValue(vm.tools == "guestToolsRunning"), host, name, id)
	b.add(metric.VMCPUCount, float64(vm.numCPU), host, name, id)
	b.add(metric.VMMemoryAssignedBytes, float64(vm.memoryMB)*1024*1024, host, name, id)
	for _, d := range vm.disks {
		b.add(metric.VMDiskCapacityBytes, d.capacity, host, name, id, d.label, d.storage)
	}
}

// perfSamples adds the counter samples of one entity. vm is nil for the
// host.
func (c *Client) perfSamples(b *builder, m *types.PerfEntityMetric, set *counterSet, vm *vmInfo) {
	if m == nil || set == nil {
		return
	}
	s := &c.scratch
	s.times = s.times[:0]
	for i := range m.SampleInfo {
		s.times = append(s.times, m.SampleInfo[i].Timestamp.Unix())
	}
	s.series, s.refs = s.series[:0], s.refs[:0]
	for _, x := range m.Value {
		ser, ok := x.(*types.PerfMetricIntSeries)
		if !ok {
			continue
		}
		r := set.byID[ser.Id.CounterId]
		if r == nil {
			continue
		}
		inst := ser.Id.Instance
		switch r.def.inst {
		case instAggregate:
			if inst != "" {
				continue
			}
		case instHostDisk, instVMDisk:
			if inst == "" {
				continue
			}
		case instHostNIC:
			if !strings.HasPrefix(inst, "vmnic") {
				continue
			}
		case instVMNIC:
			if vm == nil {
				continue
			}
			if inst = vm.nicInstance(inst); inst == "" {
				continue
			}
		}
		s.series = append(s.series, perf.Series{
			Counter:  r.key,
			Instance: inst,
			Conv:     r.def.conv,
			ReadOps:  r.readOps,
			WriteOps: r.writeOps,
			Values:   ser.Value,
		})
		s.refs = append(s.refs, r)
	}
	s.values = c.state.Update(m.Entity.Value, s.times, s.series, b.hostMHz, s.values)

	p := s.pending[:0]
	shared, sharedCommon := math.NaN(), math.NaN()
	sharedOrder := 0
	for i, v := range s.values {
		if math.IsNaN(v) {
			continue
		}
		r := s.refs[i]
		d := r.def
		inst := s.series[i].Instance
		if d.inst == instVMNIC {
			_, inst, _ = strings.Cut(inst, "/") // "<key>/net<N>": the label.
		}
		switch d.special {
		case specialMemUsed:
			p = append(p, pending{desc: d.desc, extra: "used", order: r.order * 2, value: v})
			if b.memory > 0 {
				p = append(p, pending{desc: d.desc, extra: "free", order: r.order*2 + 1, value: b.memory - v})
			}
			continue
		case specialShared:
			shared, sharedOrder = v, r.order*2
			continue
		case specialSharedCommon:
			sharedCommon = v
			continue
		}
		p = append(p, pending{desc: d.desc, inst: inst, extra: d.stage, order: r.order * 2, value: v})
	}
	if !math.IsNaN(shared) && !math.IsNaN(sharedCommon) {
		// Not below 0, also if the two samples do not match.
		p = append(p, pending{desc: metric.HostMemorySharingSavedBytes, order: sharedOrder, value: max(0, shared-sharedCommon)})
	}
	slices.SortFunc(p, func(a, b pending) int {
		if c := strings.Compare(a.inst, b.inst); c != 0 {
			return c
		}
		return cmp.Compare(a.order, b.order)
	})
	for i := range p {
		x := &p[i]
		switch {
		case vm != nil && x.inst != "":
			b.add(x.desc, x.value, b.host, vm.name, vm.id, x.inst)
		case vm != nil:
			b.add(x.desc, x.value, b.host, vm.name, vm.id)
		case x.desc == metric.HostMemoryBytes:
			b.add(x.desc, x.value, b.host, x.extra)
		case x.inst == "":
			b.add(x.desc, x.value, b.host)
		case len(x.desc.Labels) == 3 && x.extra != "":
			b.add(x.desc, x.value, b.host, x.inst, x.extra)
		case len(x.desc.Labels) == 3:
			b.add(x.desc, x.value, b.host, x.inst, "physical")
		default:
			b.add(x.desc, x.value, b.host, x.inst)
		}
	}
	clear(p)
	s.pending = p[:0]
}
