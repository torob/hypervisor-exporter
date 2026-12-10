// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

// Package esxitest runs a simulated ESXi host for tests. Only tests import
// it.
//
// The host is the govmomi simulator (simulator.ESX()) with changes, so that
// it acts more like a real host:
//
//   - QueryPerf returns deterministic samples at 20 s aligned times for each
//     real instance (disks, vmnics, virtual disks, NIC device keys and the
//     "" aggregate), with zero values, oldest sample first. sys.uptime.latest
//     agrees with the boot times.
//   - The host has a serial number, sensors and hardware status, and fixed
//     boot times.
//   - An ESXi host has an autostart manager "ha-autostart-mgr" (the
//     simulator has only the reference in configManager). Its defaults are
//     the defaults of the simulator, but enabled: start and stop delay 120 s,
//     no wait for the heartbeat, stop action "PowerOff". In powerInfo, the
//     first VM (by name) has the start action "PowerOn" and the second VM
//     "None". The other VMs are not in powerInfo.
//   - A call without a session (other than RetrieveServiceContent and Login)
//     gets NotAuthenticated, as on a real host. EndSessions ends the
//     sessions.
//   - Tests can make faults: SOAP faults, HTTP status codes, requests that
//     hang, and ManagedObjectNotFound for an entity of QueryPerf.
//   - Only DefaultUsername and DefaultPassword can log in.
package esxitest

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
)

// Default credentials of the simulated host.
const (
	DefaultUsername = "monitor"
	DefaultPassword = "test-password"
)

// bootTime is the boot time of the host and of the running VMs.
var bootTime = time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)

// Options configures a simulated host.
type Options struct {
	// VMs is the number of VMs. All VMs run.
	VMs int
	// VCenter makes a vCenter Server (simulator.VPX()) in place of an ESXi
	// host.
	VCenter bool
	// Now is the clock of the performance samples. Nil: time.Now.
	Now func() time.Time
	// Value gives the value of each performance sample. Nil: a
	// deterministic value that depends on the entity, the counter name, the
	// instance and the sample time. It is never -1 and can be 0, and
	// mem.shared is at least mem.sharedcommon. sys.uptime.latest is the
	// time in seconds from the boot time to the sample time.
	Value func(Point) int64
}

// Point identifies one performance sample.
type Point struct {
	Entity   types.ManagedObjectReference
	Counter  string // <group>.<name>.<rollup>
	Instance string
	Time     time.Time
}

// defaultValue is the default of Options.Value.
func defaultValue(p Point) int64 {
	switch p.Counter {
	case "mem.shared.average":
		// As on a real host: the shared memory is at least the common
		// shared memory.
		common := p
		common.Counter = "mem.sharedcommon.average"
		return hashValue(p) + hashValue(common)
	case "sys.uptime.latest":
		return Uptime(p.Entity, p.Time)
	}
	return hashValue(p)
}

// BootTime returns the boot time of the simulated host. It is also the
// first value of runtime.bootTime of the host. A running VM started 5
// minutes later.
func BootTime() time.Time { return bootTime }

// Uptime returns the sys.uptime.latest value of the entity at the time t:
// the seconds since the boot time of the host or of the VM.
func Uptime(entity types.ManagedObjectReference, t time.Time) int64 {
	boot := bootTime
	if entity.Type == "VirtualMachine" {
		boot = boot.Add(5 * time.Minute)
	}
	return int64(t.Sub(boot) / time.Second)
}

// hashValue is a deterministic value from 0 to 51.
func hashValue(p Point) int64 {
	var h int64
	for _, c := range p.Entity.Value {
		h = (h*13 + int64(c)) % 1000
	}
	for _, c := range p.Counter {
		h = (h*31 + int64(c)) % 1000
	}
	for _, c := range p.Instance {
		h = (h*7 + int64(c)) % 1000
	}
	return h%50 + (p.Time.Unix()/20)%3
}

// Server is a simulated ESXi host.
type Server struct {
	// Host is the entry for esxi.hosts: 127.0.0.1:<port>.
	Host string
	// RootCAs holds the certificate of the server.
	RootCAs *x509.CertPool
	// Username and Password are the valid credentials: DefaultUsername and
	// DefaultPassword.
	Username, Password string

	model    *simulator.Model
	ts       *httptest.Server
	mux      http.Handler
	now      func() time.Time
	requests atomic.Int64

	mu      sync.Mutex
	value   func(Point) int64
	calls   map[string]int
	faults  map[string][]types.BaseMethodFault
	status  []int
	block   chan struct{}
	seen    map[string]bool // Session keys.
	ended   map[string]bool
	blocked chan struct{} // Closed when a request blocks.
	query   []types.PerfQuerySpec
	missing map[types.ManagedObjectReference]bool // See NotFound.

	autoStart *mo.HostAutoStartManager // nil for a vCenter Server.
}

// New starts a simulated host. The test cleanup stops it.
func New(tb testing.TB, opt Options) *Server {
	tb.Helper()
	m := simulator.ESX()
	if opt.VCenter {
		m = simulator.VPX()
	}
	m.Machine = opt.VMs
	m.Autostart = true
	if err := m.Create(); err != nil {
		tb.Fatalf("esxitest: create simulator: %v", err)
	}
	s := &Server{
		Username: DefaultUsername,
		Password: DefaultPassword,
		model:    m,
		now:      opt.Now,
		value:    opt.Value,
		calls:    make(map[string]int),
		faults:   make(map[string][]types.BaseMethodFault),
		seen:     make(map[string]bool),
		ended:    make(map[string]bool),
		missing:  make(map[types.ManagedObjectReference]bool),
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.value == nil {
		s.value = defaultValue
	}

	svc := m.Service
	reg := svc.Context.Map
	svc.Listen = &url.URL{User: url.UserPassword(s.Username, s.Password)}
	svc.RegisterSDK(reg)
	svc.ServeMux.HandleFunc(reg.Path+"/vimServiceVersions.xml", svc.ServiceVersions)
	s.mux = svc.ServeMux
	reg.Handler = s.handler

	pm, ok := reg.Get(*m.ServiceContent.PerfManager).(*simulator.PerformanceManager)
	if !ok {
		tb.Fatal("esxitest: the simulator has no performance manager")
	}
	reg.Put(&perfManager{PerformanceManager: pm, srv: s})
	s.setup()

	s.ts = httptest.NewUnstartedServer(http.HandlerFunc(s.serveHTTP))
	s.ts.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.ts.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
	s.ts.StartTLS()
	tb.Cleanup(s.Close)

	u, err := url.Parse(s.ts.URL)
	if err != nil {
		tb.Fatalf("esxitest: %v", err)
	}
	s.Host = u.Host
	s.RootCAs = x509.NewCertPool()
	s.RootCAs.AddCert(s.ts.Certificate())
	return s
}

// CAPEM returns the certificate of the server in PEM format, for an
// esxi.ca_file.
func (s *Server) CAPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.ts.Certificate().Raw})
}

// Close stops the server.
func (s *Server) Close() {
	s.mu.Lock()
	if s.block != nil {
		close(s.block)
		s.block = nil
	}
	s.mu.Unlock()
	s.ts.CloseClientConnections()
	s.ts.Close()
	s.model.Remove()
}

// registry returns the inventory of the simulator.
func (s *Server) registry() *simulator.Registry { return s.model.Map() }

// HostSystem returns the host. Change objects only before or between the
// reads.
func (s *Server) HostSystem() *simulator.HostSystem {
	return s.registry().Any("HostSystem").(*simulator.HostSystem)
}

// VMs returns the VMs, sorted by name. Change objects only before or
// between the reads.
func (s *Server) VMs() []*simulator.VirtualMachine {
	var vms []*simulator.VirtualMachine
	for _, ref := range s.registry().All("VirtualMachine") {
		vms = append(vms, ref.(*simulator.VirtualMachine))
	}
	slices.SortFunc(vms, func(a, b *simulator.VirtualMachine) int { return strings.Compare(a.Name, b.Name) })
	return vms
}

// AutoStartManager returns the autostart manager of the host, or nil for a
// vCenter Server. Change it only before or between the reads.
func (s *Server) AutoStartManager() *mo.HostAutoStartManager { return s.autoStart }

// LastQuery returns the query specs of the last QueryPerf call, also of a
// call that failed.
func (s *Server) LastQuery() []types.PerfQuerySpec {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.query
}

// Requests returns the number of HTTP requests that the server got.
func (s *Server) Requests() int64 { return s.requests.Load() }

// Calls returns the number of calls of a SOAP method, for example "Login".
func (s *Server) Calls(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[method]
}

// Fail makes the next calls of the method fail with the faults, one fault
// for each call.
func (s *Server) Fail(method string, faults ...types.BaseMethodFault) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults[method] = append(s.faults[method], faults...)
}

// NotFound makes each later QueryPerf call with a spec for the entity fail
// with ManagedObjectNotFound, as for a VM that was removed after
// RetrievePropertiesEx. The property reads still have the entity.
func (s *Server) NotFound(entity types.ManagedObjectReference) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.missing[objRef(entity)] = true
}

// objRef returns the type and the value of a reference, for a map key.
func objRef(r types.ManagedObjectReference) types.ManagedObjectReference {
	return types.ManagedObjectReference{Type: r.Type, Value: r.Value}
}

// FailHTTP makes the next SOAP requests get the HTTP status codes, one
// code for each request, with no body.
func (s *Server) FailHTTP(codes ...int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = append(s.status, codes...)
}

// EndSessions ends all sessions. Each later call with one of these
// sessions gets NotAuthenticated.
func (s *Server) EndSessions() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.seen {
		s.ended[k] = true
	}
}

// Block makes each later request wait until the client closes the
// connection or until release is called. The returned channel is closed
// when the first request waits.
func (s *Server) Block() (waiting <-chan struct{}, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.block = make(chan struct{})
	s.blocked = make(chan struct{})
	block := s.block
	return s.blocked, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.block == block {
			close(s.block)
			s.block = nil
		}
	}
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	s.requests.Add(1)
	s.mu.Lock()
	block, blocked := s.block, s.blocked
	if block != nil && blocked != nil {
		close(blocked)
		s.blocked = nil
	}
	code := 0
	if r.Method == http.MethodPost && len(s.status) > 0 {
		code, s.status = s.status[0], s.status[1:]
	}
	s.mu.Unlock()

	if block != nil {
		select {
		case <-block:
		case <-r.Context().Done():
			return
		}
	}
	if code != 0 {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(code)
		return
	}
	s.mux.ServeHTTP(w, r)
}

// handler is the simulator method hook: it counts the calls, makes the
// faults and checks the session.
func (s *Server) handler(ctx *simulator.Context, m *simulator.Method) (mo.Reference, types.BaseMethodFault) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[m.Name]++
	perfReq, _ := m.Body.(*types.QueryPerf)
	if perfReq != nil {
		s.query = perfReq.QuerySpec
	}
	if f := s.faults[m.Name]; len(f) > 0 {
		s.faults[m.Name] = f[1:]
		return nil, f[0]
	}
	if ctx.Session == nil {
		if m.Name != "RetrieveServiceContent" && m.Name != "Login" {
			return nil, &types.NotAuthenticated{NoPermission: types.NoPermission{Object: &m.This, PrivilegeId: "System.View"}}
		}
		return nil, nil
	}
	if s.ended[ctx.Session.Key] {
		return nil, &types.NotAuthenticated{NoPermission: types.NoPermission{Object: &m.This, PrivilegeId: "System.View"}}
	}
	s.seen[ctx.Session.Key] = true
	if perfReq != nil {
		for _, spec := range perfReq.QuerySpec {
			if s.missing[objRef(spec.Entity)] {
				return nil, &types.ManagedObjectNotFound{Obj: spec.Entity}
			}
		}
	}
	return nil, nil
}

// setup adds the data that the stock simulator does not have.
func (s *Server) setup() {
	reg := s.registry()
	for _, obj := range reg.All("HostSystem") {
		h := obj.(*simulator.HostSystem)
		boot := bootTime
		h.Runtime.BootTime = &boot
		hw := *h.Hardware
		hw.SystemInfo.SerialNumber = "CZ0000TEST"
		h.Hardware = &hw
		h.Runtime.HealthSystemRuntime = healthSystemRuntime()
	}
	for _, obj := range reg.All("VirtualMachine") {
		vm := obj.(*simulator.VirtualMachine)
		if vm.Runtime.PowerState == types.VirtualMachinePowerStatePoweredOn {
			boot := bootTime.Add(5 * time.Minute)
			vm.Runtime.BootTime = &boot
		}
		vm.Guest.ToolsRunningStatus = string(types.VirtualMachineToolsRunningStatusGuestToolsRunning)
	}
	for _, obj := range reg.All("Datastore") {
		ds := obj.(*simulator.Datastore)
		ds.Summary.Type = "VMFS"
		ds.Summary.Uncommitted = 5 << 30
	}
	if s.model.ServiceContent.About.ApiType == "HostAgent" {
		s.addAutoStartManager()
	}
}

// addAutoStartManager registers the autostart manager of the host, which
// the simulator does not have.
func (s *Server) addAutoStartManager() {
	ref := types.ManagedObjectReference{Type: "HostAutoStartManager", Value: "ha-autostart-mgr"}
	cfg := types.HostAutoStartManagerConfig{
		Defaults: &types.AutoStartDefaults{
			Enabled:          types.NewBool(true),
			StartDelay:       120,
			StopDelay:        120,
			WaitForHeartbeat: types.NewBool(false),
			StopAction:       "PowerOff",
		},
	}
	// As on a real host: the start action is in title case, and -1 means
	// the default of the host.
	for i, vm := range s.VMs() {
		info := types.AutoStartPowerInfo{
			Key:              vm.Self,
			StartOrder:       -1,
			StartDelay:       -1,
			WaitForHeartbeat: types.AutoStartWaitHeartbeatSettingSystemDefault,
			StartAction:      "None",
			StopDelay:        -1,
			StopAction:       "SystemDefault",
		}
		switch i {
		case 0:
			info.StartOrder, info.StartAction = 1, "PowerOn"
		case 1:
		default:
			continue
		}
		cfg.PowerInfo = append(cfg.PowerInfo, info)
	}
	s.autoStart = &mo.HostAutoStartManager{Self: ref, Config: cfg}
	s.registry().Put(s.autoStart)
	s.HostSystem().ConfigManager.AutoStartManager = &ref
}

// healthSystemRuntime returns the sensors and hardware status of the
// simulated host. It has a repeated sensor name, a sensor with a value
// with a decimal, a timestamp that does not parse, and each state.
func healthSystemRuntime() *types.HealthSystemRuntime {
	state := func(key string) *types.ElementDescription {
		return &types.ElementDescription{Key: key, Description: types.Description{Label: key, Summary: key}}
	}
	upper := func(key string) *types.ElementDescription {
		return state(strings.ToUpper(key[:1]) + key[1:])
	}
	return &types.HealthSystemRuntime{
		SystemHealthInfo: &types.HostSystemHealthInfo{
			NumericSensorInfo: []types.HostNumericSensorInfo{
				{Name: "System Board 1 Inlet Temp", HealthState: state("green"), CurrentReading: 235, UnitModifier: -1, BaseUnits: "Degrees C", SensorType: "temperature", TimeStamp: "2026-12-07T10:00:00Z"},
				{Name: "Fan 1", HealthState: state("yellow"), CurrentReading: 7200, BaseUnits: "RPM", SensorType: "fan", TimeStamp: "2026-12-07T10:00:00.500Z"},
				{Name: "Fan 1", HealthState: state("green"), CurrentReading: 7000, BaseUnits: "RPM", SensorType: "Fan", TimeStamp: "not a time"},
				{Name: "PS 1 Voltage", HealthState: state("red"), CurrentReading: 23000, UnitModifier: -2, BaseUnits: "Volts", SensorType: "voltage"},
				{Name: "System Board 1 Pwr Consumption", HealthState: state("green"), CurrentReading: 2, UnitModifier: 2, BaseUnits: "Watts", SensorType: "power", TimeStamp: "2026-12-07T11:00:00+01:00"},
				{Name: "Processor 1 Status", HealthState: state("unknown"), CurrentReading: 0, BaseUnits: "", SensorType: "processor"},
				{Name: "Cooling Unit 1 Fan Redundancy", CurrentReading: 50, BaseUnits: "%", SensorType: "other"},
			},
		},
		HardwareStatusInfo: &types.HostHardwareStatusInfo{
			MemoryStatusInfo: []types.BaseHostHardwareElementInfo{
				&types.HostHardwareElementInfo{Name: "DIMM A1", Status: upper("green")},
				&types.HostHardwareElementInfo{Name: "DIMM A1", Status: upper("yellow")},
			},
			CpuStatusInfo: []types.BaseHostHardwareElementInfo{
				&types.HostHardwareElementInfo{Name: "CPU 1", Status: upper("green")},
				&types.HostHardwareElementInfo{Name: "CPU 2", Status: upper("gray")},
			},
			StorageStatusInfo: []types.HostStorageElementInfo{
				{HostHardwareElementInfo: types.HostHardwareElementInfo{Name: "Smart Array P440ar Controller", Status: upper("green")}},
				{HostHardwareElementInfo: types.HostHardwareElementInfo{Name: "Smart Array P440ar Cache", Status: upper("green")}},
				{HostHardwareElementInfo: types.HostHardwareElementInfo{Name: "Smart Array P440ar Battery", Status: upper("yellow")}},
				{HostHardwareElementInfo: types.HostHardwareElementInfo{Name: "Logical Volume 1", Status: upper("green")}},
				{HostHardwareElementInfo: types.HostHardwareElementInfo{Name: "Disk 1 on HPSA1", Status: upper("red")}},
				{HostHardwareElementInfo: types.HostHardwareElementInfo{Name: "Disk 1 on HPSA1", Status: upper("green")}},
				{HostHardwareElementInfo: types.HostHardwareElementInfo{Name: "Enclosure 1", Status: upper("unknown")}},
			},
		},
	}
}

// perfManager replaces QueryPerf of the simulator.
type perfManager struct {
	*simulator.PerformanceManager
	srv *Server
}

// The response types of QueryPerf. They write zero values, which the
// simulator types leave out.
type queryPerfBody struct {
	Res       *queryPerfResponse `xml:"QueryPerfResponse,omitempty"`
	FaultBody *soap.Fault        `xml:"http://schemas.xmlsoap.org/soap/envelope/ Fault,omitempty"`
}

func (b *queryPerfBody) Fault() *soap.Fault { return b.FaultBody }

type queryPerfResponse struct {
	Returnval []entityMetric `xml:"returnval"`
}

type entityMetric struct {
	Type       string                       `xml:"xsi:type,attr"`
	Entity     types.ManagedObjectReference `xml:"entity"`
	SampleInfo []types.PerfSampleInfo       `xml:"sampleInfo"`
	Value      []intSeries                  `xml:"value"`
}

type intSeries struct {
	Type  string             `xml:"xsi:type,attr"`
	ID    types.PerfMetricId `xml:"id"`
	Value []int64            `xml:"value"`
}

// QueryPerf returns deterministic samples.
func (p *perfManager) QueryPerf(ctx *simulator.Context, req *types.QueryPerf) soap.HasFault {
	names := make(map[int32]string, len(p.PerfCounter))
	for _, c := range p.PerfCounter {
		names[c.Key] = c.GroupInfo.GetElementDescription().Key + "." +
			c.NameInfo.GetElementDescription().Key + "." + string(c.RollupType)
	}
	p.srv.mu.Lock()
	value := p.srv.value
	p.srv.mu.Unlock()

	newest := p.srv.now().UTC().Truncate(20 * time.Second)
	res := &queryPerfResponse{}
	for _, spec := range req.QuerySpec {
		n := int(spec.MaxSample)
		if n <= 0 || n > 180 {
			n = 180
		}
		m := entityMetric{Type: "PerfEntityMetric", Entity: spec.Entity}
		for i := n - 1; i >= 0; i-- {
			m.SampleInfo = append(m.SampleInfo, types.PerfSampleInfo{
				Timestamp: newest.Add(-time.Duration(i) * 20 * time.Second),
				Interval:  20,
			})
		}
		inst := instances(ctx.Map, spec.Entity)
		for _, id := range spec.MetricId {
			name, ok := names[id.CounterId]
			if !ok {
				continue
			}
			list := []string{id.Instance}
			if id.Instance == "*" {
				group, _, _ := strings.Cut(name, ".")
				list = inst[group]
				// Virtual disks and the latency counters have no aggregate
				// instance "".
				if group != "virtualDisk" && !strings.Contains(name, "Latency") {
					list = append([]string{""}, list...)
				}
			}
			for _, in := range list {
				ser := intSeries{Type: "PerfMetricIntSeries", ID: types.PerfMetricId{CounterId: id.CounterId, Instance: in}}
				for _, si := range m.SampleInfo {
					ser.Value = append(ser.Value, value(Point{Entity: spec.Entity, Counter: name, Instance: in, Time: si.Timestamp}))
				}
				m.Value = append(m.Value, ser)
			}
		}
		res.Returnval = append(res.Returnval, m)
	}
	return &queryPerfBody{Res: res}
}

// instances returns the instances of each counter group of the entity.
func instances(reg *simulator.Registry, ref types.ManagedObjectReference) map[string][]string {
	out := make(map[string][]string)
	switch obj := reg.Get(ref).(type) {
	case *simulator.HostSystem:
		if obj.Config != nil && obj.Config.StorageDevice != nil {
			for _, l := range obj.Config.StorageDevice.ScsiLun {
				if d, ok := l.(*types.HostScsiDisk); ok {
					out["disk"] = append(out["disk"], d.CanonicalName)
				}
			}
		}
		if obj.Config != nil && obj.Config.Network != nil {
			for _, n := range obj.Config.Network.Pnic {
				out["net"] = append(out["net"], n.Device)
			}
		}
	case *simulator.VirtualMachine:
		if obj.Config == nil {
			break
		}
		bus := make(map[int32]string)
		for _, d := range obj.Config.Hardware.Device {
			switch c := d.(type) {
			case types.BaseVirtualSCSIController:
				bus[c.GetVirtualSCSIController().Key] = "scsi" + strconv.Itoa(int(c.GetVirtualSCSIController().BusNumber))
			case *types.VirtualIDEController:
				bus[c.Key] = "ide" + strconv.Itoa(int(c.BusNumber))
			case types.BaseVirtualSATAController:
				bus[c.GetVirtualSATAController().Key] = "sata" + strconv.Itoa(int(c.GetVirtualSATAController().BusNumber))
			case *types.VirtualNVMEController:
				bus[c.Key] = "nvme" + strconv.Itoa(int(c.BusNumber))
			}
		}
		for _, d := range obj.Config.Hardware.Device {
			switch x := d.(type) {
			case *types.VirtualDisk:
				if b, ok := bus[x.ControllerKey]; ok && x.UnitNumber != nil {
					out["virtualDisk"] = append(out["virtualDisk"], b+":"+strconv.Itoa(int(*x.UnitNumber)))
				}
			case types.BaseVirtualEthernetCard:
				out["net"] = append(out["net"], strconv.Itoa(int(x.GetVirtualEthernetCard().Key)))
			}
		}
	}
	return out
}
