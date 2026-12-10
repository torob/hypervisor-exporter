// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package esxi

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"flag"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/torob/hypervisor-exporter/internal/esxi/esxitest"
	"github.com/torob/hypervisor-exporter/internal/metric"
	"github.com/torob/hypervisor-exporter/internal/sensor"
)

var update = flag.Bool("update", false, "update the golden files")

// testHost is the host label in the golden files.
const testHost = "esxi01.example.com"

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 12, 7, 10, 0, 5, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newClient(t *testing.T, srv *esxitest.Server, clock *fakeClock, mod ...func(*Options)) *Client {
	t.Helper()
	opt := Options{
		Host:         srv.Host,
		Username:     srv.Username,
		Password:     srv.Password,
		RootCAs:      srv.RootCAs,
		Interval:     60 * time.Second,
		LoginBackoff: 15 * time.Minute,
		Now:          clock.Now,
	}
	for _, f := range mod {
		f(&opt)
	}
	c, err := New(opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

// text writes the samples in the text format, with the host label of the
// golden files.
func text(t *testing.T, host string, samples []metric.Sample) string {
	t.Helper()
	res, errs := metric.NewResult(samples)
	if len(errs) > 0 {
		t.Fatalf("invalid samples: %v", errs)
	}
	var buf bytes.Buffer
	if err := metric.Write(&buf, metric.WriteOptions{}, res); err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(buf.String(), `host="`+host+`"`, `host="`+testHost+`"`)
}

func mustRead(t *testing.T, c *Client) []metric.Sample {
	t.Helper()
	samples, err := c.Read(context.Background())
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	return samples
}

// goldenSetup changes the simulated VMs: VM0 gets a second disk, a second
// NIC and two snapshots; VM2 is a template and is powered off. In the
// autostart config, VM0 has the start action PowerOn and VM1 None.
func goldenSetup(t *testing.T, srv *esxitest.Server) {
	t.Helper()
	vms := srv.VMs()
	if len(vms) != 3 {
		t.Fatalf("%d VMs, want 3", len(vms))
	}
	vm0 := vms[0]
	var scsiKey int32
	for _, d := range vm0.Config.Hardware.Device {
		if c, ok := d.(types.BaseVirtualSCSIController); ok {
			scsiKey = c.GetVirtualSCSIController().Key
		}
	}
	unit := int32(1)
	vm0.Config.Hardware.Device = append(vm0.Config.Hardware.Device,
		&types.VirtualDisk{
			VirtualDevice: types.VirtualDevice{
				Key:           2001,
				ControllerKey: scsiKey,
				UnitNumber:    &unit,
				Backing: &types.VirtualDiskFlatVer2BackingInfo{
					VirtualDeviceFileBackingInfo: types.VirtualDeviceFileBackingInfo{FileName: "[datastore2] ha-host_VM0/disk2.vmdk"},
				},
			},
			CapacityInBytes: 20 << 30,
		},
		&types.VirtualVmxnet3{VirtualVmxnet: types.VirtualVmxnet{VirtualEthernetCard: types.VirtualEthernetCard{
			VirtualDevice: types.VirtualDevice{Key: 4001},
		}}},
	)
	t1 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	vm0.Snapshot = &types.VirtualMachineSnapshotInfo{
		RootSnapshotList: []types.VirtualMachineSnapshotTree{{
			Name:       "before upgrade",
			CreateTime: t1.Add(time.Hour),
			ChildSnapshotList: []types.VirtualMachineSnapshotTree{{
				Name:       "child",
				CreateTime: t1,
			}},
		}},
	}
	vm0.Guest.ToolsRunningStatus = string(types.VirtualMachineToolsRunningStatusGuestToolsNotRunning)

	vm2 := vms[2]
	vm2.Config.Template = true
	vm2.Runtime.PowerState = types.VirtualMachinePowerStatePoweredOff
	vm2.Runtime.BootTime = nil
	vm2.Guest.ToolsRunningStatus = string(types.VirtualMachineToolsRunningStatusGuestToolsNotRunning)
}

func TestGolden(t *testing.T) {
	clock := newClock()
	srv := esxitest.New(t, esxitest.Options{VMs: 3, Now: clock.Now})
	goldenSetup(t, srv)
	roles, errs := sensor.Compile([]sensor.RuleSpec{
		{Match: ".*Inlet Temp", SensorType: "temperature", Role: "inlet"},
		{Match: "Fan 1 #2", Role: "second_fan"},
	})
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	c := newClient(t, srv, clock, func(o *Options) { o.Roles = roles })

	mustRead(t, c)
	clock.Add(60 * time.Second)
	got := text(t, srv.Host, mustRead(t, c))

	path := filepath.Join("testdata", "golden.prom")
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("output differs from %s (run with -update to write it):\n%s", path, diff(string(want), got))
	}
}

// diff returns the lines that are only in a or only in b.
func diff(a, b string) string {
	in := func(s string) map[string]bool {
		m := make(map[string]bool)
		for _, l := range strings.Split(s, "\n") {
			m[l] = true
		}
		return m
	}
	ma, mb := in(a), in(b)
	var out strings.Builder
	for _, l := range strings.Split(a, "\n") {
		if !mb[l] {
			out.WriteString("- " + l + "\n")
		}
	}
	for _, l := range strings.Split(b, "\n") {
		if !ma[l] {
			out.WriteString("+ " + l + "\n")
		}
	}
	return out.String()
}

// find returns the value of the sample with the metric and the label
// values, or NaN.
func find(samples []metric.Sample, d *metric.Desc, labels ...string) float64 {
	for _, s := range samples {
		if s.Desc != d || len(s.Labels) != len(labels) {
			continue
		}
		match := true
		for i := range labels {
			if labels[i] != "*" && s.Labels[i] != labels[i] {
				match = false
				break
			}
		}
		if match {
			return s.Value
		}
	}
	return math.NaN()
}

func TestCounterValues(t *testing.T) {
	values := map[string]int64{
		"cpu.usagemhz.average":             1147, // Half of 2294 MHz: 10 s for each sample.
		"mem.consumed.average":             1 << 20,
		"mem.active.average":               -1,
		"mem.shared.average":               300,
		"mem.sharedcommon.average":         100,
		"power.power.average":              250,
		"disk.numberReadAveraged.average":  5,
		"disk.numberWriteAveraged.average": 1,
		"disk.totalReadLatency.average":    2,
		"disk.totalWriteLatency.average":   10,
		"disk.deviceLatency.average":       3,
		"net.bytesRx.average":              10,
		"net.packetsRx.summation":          7,
		"net.broadcastRx.summation":        3,
		"net.multicastTx.summation":        2,
		"cpu.ready.summation":              500,
		"cpu.costop.summation":             -1,
		"virtualDisk.read.average":         1,
	}
	clock := newClock()
	srv := esxitest.New(t, esxitest.Options{VMs: 1, Now: clock.Now, Value: func(p esxitest.Point) int64 {
		return values[p.Counter]
	}})
	c := newClient(t, srv, clock)
	mustRead(t, c) // Adds the newest sample.
	clock.Add(60 * time.Second)
	s := mustRead(t, c) // Adds 3 samples.

	vm := srv.VMs()[0]
	name, id := vm.Name, vm.Config.InstanceUuid
	h := srv.Host
	disk := "mpx.vmhba0:C0:T0:L0"
	total := float64(srv.HostSystem().Summary.Hardware.MemorySize)
	tests := []struct {
		name   string
		d      *metric.Desc
		labels []string
		want   float64
	}{
		{"host cpu", metric.HostCPUUsedSecondsTotal, []string{h}, 4 * 10},
		{"host memory used", metric.HostMemoryBytes, []string{h, "used"}, 1 << 30},
		{"host memory free", metric.HostMemoryBytes, []string{h, "free"}, total - 1<<30},
		{"host memory active -1", metric.HostMemoryActiveBytes, []string{h}, math.NaN()},
		{"sharing saved", metric.HostMemorySharingSavedBytes, []string{h}, 200 * 1024},
		{"power", metric.HostPowerWatts, []string{h}, 250},
		{"disk reads", metric.HostDiskReadsCompletedTotal, []string{h, disk}, 4 * 5 * 20},
		{"disk read time", metric.HostDiskReadTimeSecondsTotal, []string{h, disk}, 4 * 2 * 5 * 20 / 1000.0},
		{"disk write time", metric.HostDiskWriteTimeSecondsTotal, []string{h, disk}, 4 * 10 * 1 * 20 / 1000.0},
		{"disk device time", metric.HostDiskStageTimeSecondsTotal, []string{h, disk, "device"}, 4 * 3 * (5 + 1) * 20 / 1000.0},
		{"disk kernel time 0", metric.HostDiskStageTimeSecondsTotal, []string{h, disk, "kernel"}, 0},
		{"nic bytes", metric.HostNetworkReceiveBytesTotal, []string{h, "vmnic0", "physical"}, 4 * 10 * 1024 * 20},
		{"nic packets", metric.HostNetworkReceivePacketsTotal, []string{h, "vmnic1", "physical"}, 4 * 7},
		{"nic broadcast packets", metric.HostNetworkReceiveBroadcastPacketsTotal, []string{h, "vmnic0", "physical"}, 4 * 3},
		{"vm cpu", metric.VMCPUUsedSecondsTotal, []string{h, name, id}, 4 * 10},
		{"vm ready", metric.VMCPUReadySecondsTotal, []string{h, name, id}, 4 * 0.5},
		{"vm costop -1 is 0", metric.VMCPUCostopSecondsTotal, []string{h, name, id}, 0},
		{"vm disk read", metric.VMDiskReadBytesTotal, []string{h, name, id, "scsi0:0"}, 4 * 1024 * 20},
		{"vm net packets", metric.VMNetworkReceivePacketsTotal, []string{h, name, id, "net0"}, 4 * 7},
		{"vm net multicast packets", metric.VMNetworkTransmitMulticastPacketsTotal, []string{h, name, id, "net0"}, 4 * 2},
		{"vm memory used", metric.VMMemoryUsedBytes, []string{h, name, id}, 1 << 30},
	}
	for _, tc := range tests {
		got := find(s, tc.d, tc.labels...)
		if math.IsNaN(tc.want) != math.IsNaN(got) || (!math.IsNaN(got) && math.Abs(got-tc.want) > 1e-9*math.Max(1, tc.want)) {
			t.Errorf("%s: %s = %v, want %v", tc.name, tc.d.Name, got, tc.want)
		}
	}
	// No series for the aggregate instance "".
	for _, x := range s {
		if (x.Desc == metric.HostDiskReadBytesTotal || x.Desc == metric.HostNetworkReceiveBytesTotal) && x.Labels[1] == "" {
			t.Errorf("series for the aggregate instance: %s %v", x.Desc.Name, x.Labels)
		}
	}
}

func TestRequestsAndMaxSample(t *testing.T) {
	clock := newClock()
	srv := esxitest.New(t, esxitest.Options{VMs: 2, Now: clock.Now})
	c := newClient(t, srv, clock)

	mustRead(t, c)
	// Versions, RetrieveServiceContent, Login, CreateContainerView,
	// configManager.autoStartManager, perfCounter, RetrievePropertiesEx,
	// QueryPerf.
	if n := srv.Requests(); n != 8 {
		t.Errorf("first read: %d requests, want 8", n)
	}
	checkMaxSample(t, srv, 5) // ceil(60 s / 20 s) + 2

	clock.Add(45 * time.Second)
	before := srv.Requests()
	mustRead(t, c)
	if n := srv.Requests() - before; n != 2 {
		t.Errorf("second read: %d requests, want 2", n)
	}
	if n := srv.Calls("RetrievePropertiesEx"); n != 4 {
		t.Errorf("RetrievePropertiesEx calls = %d, want 4", n)
	}
	// 45 s on the local clock since the last query: ceil(45/20)+2.
	checkMaxSample(t, srv, 5)

	// A long pause: at most 30 samples.
	clock.Add(3 * time.Hour)
	mustRead(t, c)
	checkMaxSample(t, srv, 30)
	if n := srv.Calls("Login"); n != 1 {
		t.Errorf("Login calls = %d, want 1", n)
	}
}

func checkMaxSample(t *testing.T, srv *esxitest.Server, want int32) {
	t.Helper()
	q := srv.LastQuery()
	if len(q) != 3 { // Host and 2 VMs.
		t.Fatalf("%d query specs, want 3", len(q))
	}
	// The simulator has all counters of the table.
	if len(q[0].MetricId) != len(hostCounters) || len(q[1].MetricId) != len(vmCounters) {
		t.Errorf("%d host and %d VM metric IDs, want %d and %d",
			len(q[0].MetricId), len(q[1].MetricId), len(hostCounters), len(vmCounters))
	}
	for _, s := range q {
		if s.MaxSample != want || s.IntervalId != 20 || s.Format != "normal" || len(s.MetricId) == 0 {
			t.Errorf("spec %s: maxSample %d, interval %d, format %q, %d metric IDs; want maxSample %d",
				s.Entity.Value, s.MaxSample, s.IntervalId, s.Format, len(s.MetricId), want)
		}
	}
}

func TestPaging(t *testing.T) {
	clock := newClock()
	srv := esxitest.New(t, esxitest.Options{VMs: 3, Now: clock.Now})
	c := newClient(t, srv, clock)
	want := text(t, srv.Host, mustRead(t, c))

	c.props.Options.MaxObjects = 1
	got := text(t, srv.Host, mustRead(t, c))
	if n := srv.Calls("ContinueRetrievePropertiesEx"); n < 3 {
		t.Errorf("ContinueRetrievePropertiesEx calls = %d, want at least 3", n)
	}
	// No new samples (same time): the output is the same.
	if got != want {
		t.Errorf("output with paging differs:\n%s", diff(want, got))
	}
}

func TestSessionEnds(t *testing.T) {
	tests := []struct {
		name  string
		fault func(*esxitest.Server)
	}{
		{"NotAuthenticated", func(s *esxitest.Server) { s.EndSessions() }},
		{"HTTP 401", func(s *esxitest.Server) { s.FailHTTP(http.StatusUnauthorized) }},
		{"HTTP 403", func(s *esxitest.Server) { s.FailHTTP(http.StatusForbidden) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clock := newClock()
			srv := esxitest.New(t, esxitest.Options{VMs: 1, Now: clock.Now})
			var logs bytes.Buffer
			c := newClient(t, srv, clock, func(o *Options) {
				o.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			})
			mustRead(t, c)
			tc.fault(srv)
			clock.Add(60 * time.Second)
			mustRead(t, c)
			if n := srv.Calls("Login"); n != 2 {
				t.Errorf("Login calls = %d, want 2", n)
			}
			if n := srv.Calls("QueryPerf"); n != 2 {
				t.Errorf("QueryPerf calls = %d, want 2", n)
			}
			if l := logs.String(); !strings.Contains(l, "level=INFO msg=\"session ended, logging in again\" host=") ||
				!strings.Contains(l, " error=") || strings.Contains(l, " err=") {
				t.Errorf("log does not have the session end with the key error:\n%s", l)
			}
		})
	}
}

func TestSecondAuthFailure(t *testing.T) {
	notAuth := func() types.BaseMethodFault { return &types.NotAuthenticated{} }
	clock := newClock()
	srv := esxitest.New(t, esxitest.Options{VMs: 1, Now: clock.Now})
	c := newClient(t, srv, clock)
	mustRead(t, c)

	// The fault comes again after the new login: the read fails, with no
	// second new login.
	srv.Fail("RetrievePropertiesEx", notAuth(), notAuth())
	if _, err := c.Read(context.Background()); err == nil || !isAuthError(err) {
		t.Fatalf("Read error = %v, want NotAuthenticated", err)
	}
	if n := srv.Calls("Login"); n != 2 {
		t.Errorf("Login calls = %d, want 2", n)
	}

	// The next read logs in again and works.
	mustRead(t, c)
	if n := srv.Calls("Login"); n != 3 {
		t.Errorf("Login calls = %d, want 3", n)
	}

	// A fault right after the first login of a read: no second login.
	c2 := newClient(t, srv, clock)
	srv.Fail("QueryPerf", notAuth())
	if _, err := c2.Read(context.Background()); err == nil {
		t.Fatal("Read worked, want an error")
	}
	if n := srv.Calls("Login"); n != 4 {
		t.Errorf("Login calls = %d, want 4", n)
	}
}

func TestInvalidLoginBackoff(t *testing.T) {
	const wrongValue = "Wrong-Value-77" // A wrong password.
	clock := newClock()
	srv := esxitest.New(t, esxitest.Options{VMs: 1, Now: clock.Now})
	var logs bytes.Buffer
	c := newClient(t, srv, clock, func(o *Options) {
		o.Password = wrongValue
		o.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})

	_, err := c.Read(context.Background())
	if err == nil || !strings.Contains(err.Error(), "InvalidLogin") {
		t.Fatalf("Read error = %v, want InvalidLogin", err)
	}
	if !c.InBackoff() {
		t.Fatal("InBackoff = false after InvalidLogin")
	}

	// During the wait: no network call.
	before := srv.Requests()
	for range 3 {
		clock.Add(4 * time.Minute)
		if _, err := c.Read(context.Background()); err == nil {
			t.Fatal("Read worked during the backoff")
		}
		if !c.InBackoff() {
			t.Fatal("InBackoff = false during login_backoff")
		}
	}
	if n := srv.Requests() - before; n != 0 {
		t.Fatalf("%d requests during the backoff, want 0", n)
	}
	clock.Add(3 * time.Minute)
	if c.InBackoff() {
		t.Fatal("InBackoff = true after login_backoff")
	}

	// The backoff ended: the next read logs in again.
	c.opt.Password = srv.Password
	mustRead(t, c)
	if c.InBackoff() {
		t.Fatal("InBackoff = true after a good login")
	}
	if n := srv.Calls("Login"); n != 2 {
		t.Errorf("Login calls = %d, want 2", n)
	}
	// The loop logs the read error: the client logs the failed login only
	// at debug level, and the end of the wait at info level.
	for _, want := range []string{
		`level=DEBUG msg="login failed, waiting before the next login" host=`,
		`level=INFO msg="the wait after a failed login ended, logging in again" host=`,
	} {
		if n := strings.Count(logs.String(), want); n != 1 {
			t.Errorf("log has %d lines %q, want 1:\n%s", n, want, logs.String())
		}
	}
	if strings.Contains(logs.String(), "level=WARN") || strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("log has a warning or error:\n%s", logs.String())
	}
	for _, pw := range []string{wrongValue, srv.Password} {
		if strings.Contains(logs.String(), pw) || strings.Contains(err.Error(), pw) {
			t.Error("a log message or the error has the password")
		}
	}
}

func TestVCenter(t *testing.T) {
	clock := newClock()
	srv := esxitest.New(t, esxitest.Options{VCenter: true, Now: clock.Now})
	c := newClient(t, srv, clock)
	_, err := c.Read(context.Background())
	if err == nil || !strings.Contains(err.Error(), "vCenter") {
		t.Fatalf("Read error = %v, want a vCenter error", err)
	}
	if n := srv.Calls("Login"); n != 0 {
		t.Errorf("Login calls = %d, want 0 (no password to a vCenter)", n)
	}
}

func TestContextCancel(t *testing.T) {
	clock := newClock()
	srv := esxitest.New(t, esxitest.Options{VMs: 1, Now: clock.Now})
	c := newClient(t, srv, clock)
	mustRead(t, c)

	waiting, release := srv.Block()
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := c.Read(ctx)
		done <- err
	}()
	<-waiting
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Read error = %v, want context.Canceled", err)
	}
	release()

	// The client works again after the cancel.
	mustRead(t, c)
}

// TestHungHandshake checks that the end of a read also stops a TLS
// handshake that does not end.
func TestHungHandshake(t *testing.T) {
	var lc net.ListenConfig
	l, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	closed := make(chan struct{})
	accepted := make(chan struct{})
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		close(accepted)
		// Never answer the TLS client hello. Read until the client closes
		// the connection.
		buf := make([]byte, 1024)
		for {
			if _, err := conn.Read(buf); err != nil {
				close(closed)
				return
			}
		}
	}()

	c, err := New(Options{Host: l.Addr().String(), Username: "u", Password: "p", RootCAs: x509.NewCertPool()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := c.Read(ctx)
		done <- err
	}()
	<-accepted
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Read error = %v, want context.Canceled", err)
	}
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the client did not close the connection of the hung handshake")
	}
}

func TestTLSVerification(t *testing.T) {
	clock := newClock()
	srv := esxitest.New(t, esxitest.Options{VMs: 1, Now: clock.Now})
	c := newClient(t, srv, clock, func(o *Options) { o.RootCAs = x509.NewCertPool() })
	_, err := c.Read(context.Background())
	var unknown x509.UnknownAuthorityError
	if !errors.As(err, &unknown) {
		t.Fatalf("Read error = %v, want an unknown authority error", err)
	}
	if srv.Calls("RetrieveServiceContent") != 0 {
		t.Fatal("a SOAP call went through without a verified certificate")
	}
}

func TestClose(t *testing.T) {
	clock := newClock()
	srv := esxitest.New(t, esxitest.Options{VMs: 1, Now: clock.Now})
	c := newClient(t, srv, clock)
	mustRead(t, c)
	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if n := srv.Calls("Logout"); n != 1 {
		t.Errorf("Logout calls = %d, want 1", n)
	}
	if _, err := c.Read(context.Background()); err == nil {
		t.Error("Read after Close worked")
	}
	// A second Close does nothing.
	if err := c.Close(context.Background()); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if n := srv.Calls("Logout"); n != 1 {
		t.Errorf("Logout calls = %d, want 1", n)
	}
}

func TestVMStateChanges(t *testing.T) {
	clock := newClock()
	srv := esxitest.New(t, esxitest.Options{VMs: 2, Now: clock.Now})
	c := newClient(t, srv, clock)
	mustRead(t, c)
	n := c.state.Len()

	// A VM stops: its counter state is deleted, and it has no counters.
	vm := srv.VMs()[1]
	vm.Runtime.PowerState = types.VirtualMachinePowerStatePoweredOff
	clock.Add(60 * time.Second)
	s := mustRead(t, c)
	if c.state.Len() >= n {
		t.Errorf("state has %d series after the VM stopped, had %d", c.state.Len(), n)
	}
	id := vm.Config.InstanceUuid
	if v := find(s, metric.VMRunning, "*", "*", id); v != 0 {
		t.Errorf("vm_running = %v, want 0", v)
	}
	if v := find(s, metric.VMCPUUsedSecondsTotal, "*", "*", id); !math.IsNaN(v) {
		t.Errorf("stopped VM has cpu_used = %v", v)
	}
	if len(srv.LastQuery()) != 2 {
		t.Errorf("%d query specs, want 2 (host and the running VM)", len(srv.LastQuery()))
	}

	// A VM with no instanceUuid is skipped.
	vm.Config.InstanceUuid = ""
	s = mustRead(t, c)
	for _, x := range s {
		if x.Desc == metric.VMInfo && x.Labels[1] == vm.Name {
			t.Errorf("VM without instanceUuid has %v", x.Labels)
		}
	}
}

// TestHostBootTimeFromUptime checks that the host boot time comes from
// sys.uptime.latest and not from runtime.bootTime. hostd keeps the clock time
// at boot in runtime.bootTime, also when the clock was wrong at boot and
// changed later. A small change of the calculated boot time does not change
// the value; a clock step or a reboot does.
func TestHostBootTimeFromUptime(t *testing.T) {
	clock := newClock()
	var offset atomic.Int64 // Seconds added to the uptime.
	srv := esxitest.New(t, esxitest.Options{Now: clock.Now, Value: func(p esxitest.Point) int64 {
		if p.Counter == "sys.uptime.latest" {
			return esxitest.Uptime(p.Entity, p.Time) + offset.Load()
		}
		return 1
	}})
	// The value of a host whose clock showed 2001 at boot.
	wrong := time.Date(2001, 1, 1, 0, 58, 3, 985661000, time.UTC)
	srv.HostSystem().Runtime.BootTime = &wrong
	c := newClient(t, srv, clock)
	boot := esxitest.BootTime()
	read := func(name string, want time.Time) {
		t.Helper()
		if got := find(mustRead(t, c), metric.HostBootTimeSeconds, srv.Host); got != float64(want.Unix()) {
			t.Errorf("%s: boot time = %v, want %v (%s)", name, got, float64(want.Unix()), want)
		}
		clock.Add(60 * time.Second)
	}
	read("first read", boot)
	offset.Store(5)
	read("uptime 5 s more", boot)
	offset.Store(-60)
	read("uptime 60 s less", boot)
	offset.Store(3600)
	read("clock step of 1 h", boot.Add(-time.Hour))
	// A reboot 2 minutes before the read: the uptime starts again.
	reboot := clock.Now().Add(-2 * time.Minute).Truncate(time.Second)
	offset.Store(int64(boot.Sub(reboot) / time.Second))
	read("reboot", reboot)

	if slices.Contains(hostProperties, "runtime.bootTime") {
		t.Error("the host properties have runtime.bootTime")
	}
}

func TestNoDataValues(t *testing.T) {
	clock := newClock()
	srv := esxitest.New(t, esxitest.Options{VMs: 1, Now: clock.Now, Value: func(esxitest.Point) int64 { return -1 }})
	c := newClient(t, srv, clock)
	s := mustRead(t, c)
	clock.Add(60 * time.Second)
	s2 := mustRead(t, c)
	for _, x := range append(s, s2...) {
		if x.Desc.Kind == metric.Gauge && (x.Desc == metric.HostPowerWatts || x.Desc == metric.VMMemoryUsedBytes ||
			x.Desc == metric.HostBootTimeSeconds) {
			t.Errorf("gauge with only -1 has a value: %s", x.Desc.Name)
		}
	}
	if v := find(s2, metric.HostCPUUsedSecondsTotal, srv.Host); v != 0 {
		t.Errorf("cpu_used = %v, want 0", v)
	}
}

func TestSplitHost(t *testing.T) {
	tests := []struct {
		entry, host, port string
		err               bool
	}{
		{"esxi01.example.com", "esxi01.example.com", "443", false},
		{"esxi01.example.com:8443", "esxi01.example.com", "8443", false},
		{"192.0.2.10", "192.0.2.10", "443", false},
		{"192.0.2.10:444", "192.0.2.10", "444", false},
		{"2001:db8::1", "2001:db8::1", "443", false},
		{"[2001:db8::1]", "2001:db8::1", "443", false},
		{"[2001:db8::1]:8443", "2001:db8::1", "8443", false},
		{"", "", "", true},
		{"[esxi01]", "", "", true},
		{"esxi01.example.com:", "", "", true},
		{":443", "", "", true},
		{"a:b:c", "", "", true},
	}
	for _, tc := range tests {
		host, port, err := splitHost(tc.entry)
		if (err != nil) != tc.err || host != tc.host || port != tc.port {
			t.Errorf("splitHost(%q) = %q, %q, %v; want %q, %q, error %v", tc.entry, host, port, err, tc.host, tc.port, tc.err)
		}
	}
}

func TestSensorConversions(t *testing.T) {
	values := []struct {
		reading  int64
		modifier int32
		want     float64
	}{
		{235, -1, 23.5},
		{23000, -2, 230},
		{2, 2, 200},
		{7, 0, 7},
		{-15, -1, -1.5},
		{15, -3, 0.015},
		{1, -19, 1e-19},
		{1, 25, 1e25},
	}
	for _, tc := range values {
		if got := sensorValue(tc.reading, tc.modifier); got != tc.want {
			t.Errorf("sensorValue(%d, %d) = %v, want %v", tc.reading, tc.modifier, got, tc.want)
		}
	}
	units := map[string]sensor.Unit{
		"Degrees C": sensor.Celsius, "RPM": sensor.RPM, "percent": sensor.Percent, "%": sensor.Percent,
		"Volts": sensor.Volts, "Amps": sensor.Amperes, "Watts": sensor.Watts, "Degrees F": sensor.UnitNone, "": sensor.UnitNone,
	}
	for in, want := range units {
		if got := sensorUnit(in); got != want {
			t.Errorf("sensorUnit(%q) = %q, want %q", in, got, want)
		}
	}
	typesTable := map[string]sensor.Type{
		"temperature": sensor.Temperature, "Fan": sensor.Fan, "VOLTAGE": sensor.Voltage, "power": sensor.Power,
		"processor": sensor.Other, "battery": sensor.Other, "": sensor.Other,
	}
	for in, want := range typesTable {
		if got := sensorType(in); got != want {
			t.Errorf("sensorType(%q) = %q, want %q", in, got, want)
		}
	}
	components := map[string]string{
		"Controller 0 cache": "controller", "Battery cache": "cache", "BBU battery": "battery",
		"Logical Volume 1": "logical_drive", "Volume 2": "logical_drive", "Disk 3": "physical_drive",
		"Drive Bay 4": "physical_drive", "Enclosure": "other",
	}
	for in, want := range components {
		if got := storageComponent(in); got != want {
			t.Errorf("storageComponent(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"[datastore1] vm/vm.vmdk": "datastore1", "[] x": "", "vm.vmdk": "", "[broken": "",
	} {
		if got := datastoreName(in); got != want {
			t.Errorf("datastoreName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLimitedReader(t *testing.T) {
	l := limitedReader{r: strings.NewReader("0123456789"), n: 4, err: errTooLarge}
	b, err := io.ReadAll(&l)
	if string(b) != "0123" || !errors.Is(err, errTooLarge) {
		t.Fatalf("ReadAll = %q, %v; want \"0123\", errTooLarge", b, err)
	}
	l = limitedReader{r: strings.NewReader("012"), n: 4, err: errTooLarge}
	if b, err = io.ReadAll(&l); string(b) != "012" || err != nil {
		t.Fatalf("ReadAll = %q, %v; want \"012\", nil", b, err)
	}
}

func TestServiceVersion(t *testing.T) {
	tests := []struct {
		doc, want string
	}{
		{`<?xml version="1.0"?><namespaces version="1.0"><namespace><name>urn:vsan</name><version>9.0</version></namespace>` +
			`<namespace><name>urn:vim25</name><version>8.0.3.0</version><priorVersions><version>8.0.2.0</version><version>7.0</version></priorVersions></namespace></namespaces>`, "8.0.3.0"},
		{`<namespaces><namespace><name>urn:vsan</name><version>9.0</version></namespace></namespaces>`, ""},
		{`not xml`, ""},
	}
	for _, tc := range tests {
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/sdk/vimServiceVersions.xml" {
				http.NotFound(w, r)
				return
			}
			_, _ = io.WriteString(w, tc.doc)
		}))
		u, _ := url.Parse(ts.URL)
		roots := x509.NewCertPool()
		roots.AddCert(ts.Certificate())
		tr := newTransport(u.Host, "127.0.0.1", roots, time.Minute)
		got, err := tr.vim25Version(context.Background())
		ts.Close()
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("vim25Version(%.40q) = %q, %v; want %q", tc.doc, got, err, tc.want)
		}
	}
}

// addNIC gives the VM a second NIC with the device key 4001.
func addNIC(vm *simulator.VirtualMachine) {
	vm.Config.Hardware.Device = append(vm.Config.Hardware.Device,
		&types.VirtualVmxnet3{VirtualVmxnet: types.VirtualVmxnet{VirtualEthernetCard: types.VirtualEthernetCard{
			VirtualDevice: types.VirtualDevice{Key: 4001},
		}}})
}

// TestNICRemap removes the NIC net0 of a running VM: the NIC net1 becomes
// net0. The counter of net0 starts again with the newest sample of the
// other NIC, not with the total of the other NIC.
func TestNICRemap(t *testing.T) {
	clock := newClock()
	srv := esxitest.New(t, esxitest.Options{VMs: 1, Now: clock.Now, Value: func(p esxitest.Point) int64 {
		if p.Instance == "4001" {
			return 1000
		}
		return 1
	}})
	vm := srv.VMs()[0]
	addNIC(vm)
	c := newClient(t, srv, clock)
	mustRead(t, c)
	clock.Add(60 * time.Second)
	s := mustRead(t, c)
	id := vm.Config.InstanceUuid
	if net0, net1 := find(s, metric.VMNetworkReceivePacketsTotal, "*", "*", id, "net0"),
		find(s, metric.VMNetworkReceivePacketsTotal, "*", "*", id, "net1"); net0 != 4 || net1 != 4000 {
		t.Fatalf("before: net0 = %v, net1 = %v; want 4 and 4000", net0, net1)
	}

	var devices []types.BaseVirtualDevice
	for _, d := range vm.Config.Hardware.Device {
		if n, ok := d.(types.BaseVirtualEthernetCard); ok && n.GetVirtualEthernetCard().Key == 4000 {
			continue
		}
		devices = append(devices, d)
	}
	vm.Config.Hardware.Device = devices
	clock.Add(60 * time.Second)
	s = mustRead(t, c)
	if v := find(s, metric.VMNetworkReceivePacketsTotal, "*", "*", id, "net0"); v != 1000 {
		t.Errorf("after the removal: net0 = %v, want 1000 (only the newest sample)", v)
	}
	if v := find(s, metric.VMNetworkReceivePacketsTotal, "*", "*", id, "net1"); !math.IsNaN(v) {
		t.Errorf("after the removal: net1 = %v, want no sample", v)
	}

	// The next read adds the new samples to the new counter.
	clock.Add(60 * time.Second)
	s = mustRead(t, c)
	if v := find(s, metric.VMNetworkReceivePacketsTotal, "*", "*", id, "net0"); v != 4000 {
		t.Errorf("next read: net0 = %v, want 4000", v)
	}
}

// TestClockSkew checks that the ESXi clock does not change maxSample: each
// read adds the 3 new samples also when the ESXi clock is ahead or behind.
func TestClockSkew(t *testing.T) {
	for _, skew := range []time.Duration{-70 * time.Second, 0, 30 * time.Second, 45 * time.Second, 70 * time.Second} {
		t.Run(skew.String(), func(t *testing.T) {
			clock := newClock()
			srv := esxitest.New(t, esxitest.Options{
				VMs:   2,
				Now:   func() time.Time { return clock.Now().Add(skew) },
				Value: func(esxitest.Point) int64 { return 1 },
			})
			c := newClient(t, srv, clock)
			prev := find(mustRead(t, c), metric.HostNetworkReceivePacketsTotal, srv.Host, "vmnic0", "physical")
			for i := range 4 {
				clock.Add(60 * time.Second)
				v := find(mustRead(t, c), metric.HostNetworkReceivePacketsTotal, srv.Host, "vmnic0", "physical")
				if v-prev != 3 {
					t.Errorf("read %d: the counter grew by %v, want 3", i, v-prev)
				}
				prev = v
				checkMaxSample(t, srv, 5)
			}
		})
	}
}

// TestCatchUpAfterFailures checks that maxSample stops at 30 when QueryPerf
// fails for a long time, and that the counters then add at most 30 samples.
func TestCatchUpAfterFailures(t *testing.T) {
	clock := newClock()
	srv := esxitest.New(t, esxitest.Options{VMs: 2, Now: clock.Now, Value: func(esxitest.Point) int64 { return 1 }})
	c := newClient(t, srv, clock)
	before := find(mustRead(t, c), metric.HostNetworkReceivePacketsTotal, srv.Host, "vmnic0", "physical")
	for i := range 15 {
		clock.Add(60 * time.Second)
		srv.Fail("QueryPerf", &types.InvalidArgument{})
		if _, err := c.Read(context.Background()); err == nil {
			t.Fatal("Read worked, want an error")
		}
		// ceil(60 s * (i + 1) / 20 s) + 2, at most 30.
		checkMaxSample(t, srv, min(int32(3*(i+1)+2), 30))
	}
	clock.Add(60 * time.Second)
	after := find(mustRead(t, c), metric.HostNetworkReceivePacketsTotal, srv.Host, "vmnic0", "physical")
	checkMaxSample(t, srv, 30)
	if after-before != 30 {
		t.Errorf("the counter grew by %v after the failures, want 30", after-before)
	}
}

func TestSharingSavedNotNegative(t *testing.T) {
	tests := []struct {
		shared, common int64
		want           float64
	}{
		{300, 100, 200 * 1024},
		{100, 100, 0},
		{100, 300, 0},
	}
	for _, tc := range tests {
		clock := newClock()
		srv := esxitest.New(t, esxitest.Options{Now: clock.Now, Value: func(p esxitest.Point) int64 {
			switch p.Counter {
			case "mem.shared.average":
				return tc.shared
			case "mem.sharedcommon.average":
				return tc.common
			}
			return 1
		}})
		c := newClient(t, srv, clock)
		if v := find(mustRead(t, c), metric.HostMemorySharingSavedBytes, srv.Host); v != tc.want {
			t.Errorf("shared %d, sharedcommon %d: sharing saved = %v, want %v", tc.shared, tc.common, v, tc.want)
		}
	}
}

// TestQueryPerfNotFound checks a VM that is removed between
// RetrievePropertiesEx and QueryPerf.
func TestQueryPerfNotFound(t *testing.T) {
	clock := newClock()
	srv := esxitest.New(t, esxitest.Options{VMs: 3, Now: clock.Now})
	c := newClient(t, srv, clock)
	mustRead(t, c)
	vms := srv.VMs()
	slices.SortFunc(vms, func(a, b *simulator.VirtualMachine) int {
		return strings.Compare(a.Config.InstanceUuid, b.Config.InstanceUuid)
	})
	// The first VM of the query: the results of the other VMs are not at
	// the index of their spec (findMetric searches them).
	gone := vms[0]
	srv.NotFound(gone.Self)

	clock.Add(60 * time.Second)
	queries := srv.Calls("QueryPerf")
	s := mustRead(t, c)
	if n := srv.Calls("QueryPerf") - queries; n != 2 {
		t.Errorf("%d QueryPerf calls, want 2", n)
	}
	q := srv.LastQuery()
	if len(q) != 3 {
		t.Errorf("%d specs in the second query, want 3", len(q))
	}
	for _, spec := range q {
		if spec.Entity.Value == gone.Self.Value {
			t.Errorf("the second query has the VM that is not found")
		}
	}
	for _, vm := range vms {
		id := vm.Config.InstanceUuid
		if v := find(s, metric.VMInfo, "*", "*", id, "*"); v != 1 {
			t.Errorf("VM %s: vm_info = %v, want 1", vm.Name, v)
		}
		v := find(s, metric.VMCPUUsedSecondsTotal, "*", "*", id)
		if (vm == gone) != math.IsNaN(v) {
			t.Errorf("VM %s: cpu_used = %v", vm.Name, v)
		}
	}
	if v := find(s, metric.HostCPUUsedSecondsTotal, srv.Host); math.IsNaN(v) {
		t.Error("no host counter")
	}

	// More entities are not found than the retries: the read fails.
	srv.NotFound(srv.HostSystem().Self)
	for _, vm := range vms[1:] {
		srv.NotFound(vm.Self)
	}
	clock.Add(60 * time.Second)
	queries = srv.Calls("QueryPerf")
	_, err := c.Read(context.Background())
	if err == nil || !strings.Contains(err.Error(), "ManagedObjectNotFound") {
		t.Fatalf("Read error = %v, want ManagedObjectNotFound", err)
	}
	if n := srv.Calls("QueryPerf") - queries; n != 1+maxNotFound {
		t.Errorf("%d QueryPerf calls, want %d", n, 1+maxNotFound)
	}
}

func TestFindMetric(t *testing.T) {
	entity := func(v string) *types.PerfEntityMetric {
		return &types.PerfEntityMetric{PerfEntityMetricBase: types.PerfEntityMetricBase{
			Entity: types.ManagedObjectReference{Type: "VirtualMachine", Value: v},
		}}
	}
	res := []types.BasePerfEntityMetricBase{
		entity("ha-host"),
		&types.PerfEntityMetricCSV{PerfEntityMetricBase: types.PerfEntityMetricBase{
			Entity: types.ManagedObjectReference{Type: "VirtualMachine", Value: "4"},
		}},
		entity("3"),
		entity("2"),
	}
	tests := []struct {
		entity string
		hint   int
		want   int // Index in res; -1: nil.
	}{
		{"ha-host", 0, 0},
		{"3", 2, 2},
		{"2", 2, 3}, // Another order than the request.
		{"ha-host", 3, 0},
		{"2", 9, 3}, // The hint is out of range.
		{"4", 1, -1},
		{"5", 0, -1},
	}
	for _, tc := range tests {
		got := findMetric(res, tc.entity, tc.hint)
		if (tc.want < 0 && got != nil) || (tc.want >= 0 && got != res[tc.want]) {
			t.Errorf("findMetric(%q, %d) = %v, want index %d", tc.entity, tc.hint, got, tc.want)
		}
	}
	if findMetric(nil, "ha-host", 0) != nil {
		t.Error("findMetric of no result is not nil")
	}
}

// TestNewLoginFails checks a session that ends, and the new login fails.
func TestNewLoginFails(t *testing.T) {
	tests := []struct {
		name    string
		fault   types.BaseMethodFault
		backoff bool
	}{
		{"SystemError", &types.SystemError{Reason: "test"}, false},
		{"InvalidLogin", &types.InvalidLogin{}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clock := newClock()
			srv := esxitest.New(t, esxitest.Options{VMs: 1, Now: clock.Now})
			c := newClient(t, srv, clock)
			mustRead(t, c)
			srv.EndSessions()
			srv.Fail("Login", tc.fault)
			clock.Add(60 * time.Second)
			_, err := c.Read(context.Background())
			if err == nil || !strings.Contains(err.Error(), "login") {
				t.Fatalf("Read error = %v, want a login error", err)
			}
			if n := srv.Calls("Login"); n != 2 {
				t.Errorf("Login calls = %d, want 2", n)
			}
			if c.InBackoff() != tc.backoff {
				t.Errorf("InBackoff = %v, want %v", c.InBackoff(), tc.backoff)
			}
			if c.sess.loggedIn {
				t.Error("the client keeps the session after the failed login")
			}
			if tc.backoff {
				clock.Add(15 * time.Minute)
			}
			// The next read logs in again.
			mustRead(t, c)
			if n := srv.Calls("Login"); n != 3 {
				t.Errorf("Login calls = %d, want 3", n)
			}
		})
	}
}

// soapEnvelope returns the SOAP response with the body.
func soapEnvelope(body string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>` +
		`<soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" ` +
		`xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><soapenv:Body>` +
		body + `</soapenv:Body></soapenv:Envelope>`
}

// soapClient returns a client of a TLS server that answers each SOAP
// request with the body that answer returns. The client has a session.
func soapClient(t *testing.T, answer func(req string) string) *Client {
	t.Helper()
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		_, _ = io.WriteString(w, soapEnvelope(answer(string(req))))
	}))
	t.Cleanup(ts.Close)
	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ts.Certificate())
	c, err := New(Options{Host: u.Host, Username: "u", Password: "p", RootCAs: roots})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.t.tr.CloseIdleConnections() })
	pc := types.ManagedObjectReference{Type: "PropertyCollector", Value: "ha-property-collector"}
	c.sess.content = &types.ServiceContent{PropertyCollector: pc}
	c.props = propertyRequest(pc, types.ManagedObjectReference{Type: "ContainerView", Value: "session[1]1"}, nil)
	return c
}

func TestPagingLimits(t *testing.T) {
	page := func(method, token string) string {
		return `<` + method + `Response xmlns="urn:vim25"><returnval><token>` + token + `</token>` +
			`<objects><obj type="HostSystem">ha-host</obj></objects></returnval></` + method + `Response>`
	}
	tests := []struct {
		name  string
		token func(n int) string // Token of continue page n.
		pages int
		err   string
	}{
		{"last page", func(n int) string {
			if n == 5 {
				return ""
			}
			return "t" + strconv.Itoa(n)
		}, 6, ""},
		{"token comes again", func(n int) string { return "t" + strconv.Itoa(n%3) }, 4, "a page token came again"},
		{"too many pages", func(n int) string { return "t" + strconv.Itoa(n) }, maxPages, "more than 1000 pages"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pages := 0
			c := soapClient(t, func(req string) string {
				pages++
				if strings.Contains(req, "<ContinueRetrievePropertiesEx") {
					return page("ContinueRetrievePropertiesEx", tc.token(pages-1))
				}
				return page("RetrievePropertiesEx", tc.token(0))
			})
			_, err := c.inventory(context.Background())
			if (tc.err == "" && err != nil) || (tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err))) {
				t.Errorf("inventory error = %v, want %q", err, tc.err)
			}
			if pages != tc.pages {
				t.Errorf("%d pages, want %d", pages, tc.pages)
			}
		})
	}
}

func TestReadBytesLimit(t *testing.T) {
	body := `<RetrieveServiceContentResponse xmlns="urn:vim25"><returnval><rootFolder type="Folder">ha-folder-root</rootFolder>` +
		strings.Repeat(" ", 1000) + `</returnval></RetrieveServiceContentResponse>`
	c := soapClient(t, func(string) string { return body })
	size := int64(len(soapEnvelope(body)))
	ctx := context.Background()
	req := &types.RetrieveServiceContent{This: types.ManagedObjectReference{Type: "ServiceInstance", Value: "ServiceInstance"}}
	c.t.left = 2*size + 100
	for i := range 2 {
		if _, err := methods.RetrieveServiceContent(ctx, c.t, req); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if c.t.left != 100 {
		t.Fatalf("%d bytes left after two responses, want 100", c.t.left)
	}
	_, err := methods.RetrieveServiceContent(ctx, c.t, req)
	if !errors.Is(err, errReadTooLarge) {
		t.Fatalf("third call: error = %v, want errReadTooLarge", err)
	}
}

// TestReadResetsBytesLimit checks that each read starts with the full
// limit of response bytes.
func TestReadResetsBytesLimit(t *testing.T) {
	clock := newClock()
	srv := esxitest.New(t, esxitest.Options{VMs: 1, Now: clock.Now})
	c := newClient(t, srv, clock)
	mustRead(t, c)
	if c.t.left <= 0 || c.t.left >= maxReadBytes {
		t.Fatalf("%d bytes left after a read", c.t.left)
	}
	c.t.left = 0
	mustRead(t, c)
}

// autoStartDescs are the metrics of the autostart settings.
var autoStartDescs = []*metric.Desc{
	metric.HostAutostartEnabled, metric.HostAutostartStartDelaySeconds, metric.HostAutostartStopDelaySeconds,
	metric.HostAutostartWaitForHeartbeat, metric.HostAutostartStopAction, metric.VMAutostartEnabled,
}

// countSeries returns the number of samples of the metric.
func countSeries(samples []metric.Sample, d *metric.Desc) int {
	n := 0
	for _, s := range samples {
		if s.Desc == d {
			n++
		}
	}
	return n
}

func TestAutoStart(t *testing.T) {
	clock := newClock()
	srv := esxitest.New(t, esxitest.Options{VMs: 4, Now: clock.Now})
	// VM0: PowerOn, VM1: None, VM2 and VM3: not in powerInfo. VM3 is a
	// template.
	vms := srv.VMs()
	vms[3].Config.Template = true
	vms[3].Runtime.PowerState = types.VirtualMachinePowerStatePoweredOff
	vms[3].Runtime.BootTime = nil
	c := newClient(t, srv, clock)
	h := srv.Host

	type want struct {
		enabled, start, stop, heartbeat float64
		action                          string // "": no stop_action series.
		vms                             [4]float64
	}
	check := func(name string, s []metric.Sample, w want) {
		t.Helper()
		for _, tc := range []struct {
			d    *metric.Desc
			want float64
		}{
			{metric.HostAutostartEnabled, w.enabled},
			{metric.HostAutostartStartDelaySeconds, w.start},
			{metric.HostAutostartStopDelaySeconds, w.stop},
			{metric.HostAutostartWaitForHeartbeat, w.heartbeat},
		} {
			if got := find(s, tc.d, h); got != tc.want {
				t.Errorf("%s: %s = %v, want %v", name, tc.d.Name, got, tc.want)
			}
		}
		n := countSeries(s, metric.HostAutostartStopAction)
		switch {
		case w.action == "" && n != 0:
			t.Errorf("%s: %d stop_action series, want none", name, n)
		case w.action != "" && (n != 1 || find(s, metric.HostAutostartStopAction, h, w.action) != 1):
			t.Errorf("%s: %d stop_action series, want one with action %q", name, n, w.action)
		}
		for i, vm := range vms {
			got := find(s, metric.VMAutostartEnabled, h, vm.Name, vm.Config.InstanceUuid)
			if math.IsNaN(w.vms[i]) != math.IsNaN(got) || (!math.IsNaN(got) && got != w.vms[i]) {
				t.Errorf("%s: VM%d autostart_enabled = %v, want %v", name, i, got, w.vms[i])
			}
		}
		// A template has the other VM series.
		if v := find(s, metric.VMInfo, h, vms[3].Name, vms[3].Config.InstanceUuid, "*"); v != 1 {
			t.Errorf("%s: template vm_info = %v, want 1", name, v)
		}
	}
	noSeries := math.NaN()

	check("defaults of the fake host", mustRead(t, c), want{
		enabled: 1, start: 120, stop: 120, heartbeat: 0, action: "poweroff",
		vms: [4]float64{1, 0, 0, noSeries},
	})

	m := srv.AutoStartManager()
	m.Config.Defaults = &types.AutoStartDefaults{
		Enabled: types.NewBool(false), StartDelay: 15, StopDelay: 5,
		WaitForHeartbeat: types.NewBool(true), StopAction: "GuestShutdown",
	}
	m.Config.PowerInfo[1].StartAction = "powerOn" // Any case.
	calls := srv.Calls("RetrievePropertiesEx")
	clock.Add(60 * time.Second)
	check("changed settings", mustRead(t, c), want{
		enabled: 0, start: 15, stop: 5, heartbeat: 1, action: "guestshutdown",
		vms: [4]float64{1, 1, 0, noSeries},
	})
	// The autostart config is in the same RetrievePropertiesEx call.
	if n := srv.Calls("RetrievePropertiesEx") - calls; n != 1 {
		t.Errorf("%d RetrievePropertiesEx calls in one read, want 1", n)
	}

	// Values that are not set: the pointers to bool give 0, and an empty
	// stop action gives no series.
	m.Config.Defaults = &types.AutoStartDefaults{StartDelay: 10}
	m.Config.PowerInfo[0].StartAction = "systemDefault"
	clock.Add(60 * time.Second)
	check("values not set", mustRead(t, c), want{
		start: 10, vms: [4]float64{0, 1, 0, noSeries},
	})

	// No defaults: the zero values.
	m.Config.Defaults = nil
	m.Config.PowerInfo = nil
	clock.Add(60 * time.Second)
	check("no defaults", mustRead(t, c), want{vms: [4]float64{0, 0, 0, noSeries}})
}

// TestNoAutoStart checks a host whose autostart config the exporter cannot
// read: the reads work and have no autostart series, and the client logs
// this one time.
func TestNoAutoStart(t *testing.T) {
	tests := []struct {
		name   string
		change func(*esxitest.Server)
		log    string
	}{
		{
			name:   "no autostart manager",
			change: func(s *esxitest.Server) { s.HostSystem().ConfigManager.AutoStartManager = nil },
			log:    `level=INFO msg="no autostart metrics: the host has no autostart manager" host=`,
		},
		{
			// As in the govmomi simulator (vcsim): configManager has the
			// reference, but the object does not exist.
			name: "the autostart manager does not exist",
			change: func(s *esxitest.Server) {
				s.HostSystem().ConfigManager.AutoStartManager = &types.ManagedObjectReference{
					Type: "HostAutoStartManager", Value: "no-such-mgr",
				}
			},
			log: `level=INFO msg="no autostart metrics: cannot read the config of the autostart manager no-such-mgr" host=`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clock := newClock()
			srv := esxitest.New(t, esxitest.Options{VMs: 2, Now: clock.Now})
			tc.change(srv)
			var logs bytes.Buffer
			c := newClient(t, srv, clock, func(o *Options) {
				o.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			})
			for i := range 2 {
				s := mustRead(t, c)
				for _, d := range autoStartDescs {
					if n := countSeries(s, d); n != 0 {
						t.Errorf("read %d: %d series of %s, want none", i, n, d.Name)
					}
				}
				if v := find(s, metric.HostInfo, srv.Host, "*", "*", "*", "*", "*", "*"); v != 1 {
					t.Errorf("read %d: host_info = %v, want 1", i, v)
				}
				clock.Add(60 * time.Second)
			}
			if n := strings.Count(logs.String(), tc.log); n != 1 {
				t.Errorf("log has %d lines %q, want 1:\n%s", n, tc.log, logs.String())
			}
			if n := strings.Count(logs.String(), "no autostart metrics"); n != 1 {
				t.Errorf("log has %d lines about autostart, want 1:\n%s", n, logs.String())
			}
		})
	}
}

// TestDecodeAutoStart decodes autostart configs in the XML of a real ESXi
// host.
func TestDecodeAutoStart(t *testing.T) {
	const host = `<objects><obj type="HostSystem">ha-host</obj></objects>`
	tests := []struct {
		name    string
		objects string
		want    *types.HostAutoStartManagerConfig
	}{
		{
			name: "config",
			objects: `<objects><obj type="HostAutoStartManager">ha-autostart-mgr</obj><propSet><name>config</name>` +
				`<val xsi:type="HostAutoStartManagerConfig"><defaults><enabled>true</enabled><startDelay>15</startDelay>` +
				`<stopDelay>5</stopDelay><waitForHeartbeat>true</waitForHeartbeat><stopAction>GuestShutdown</stopAction></defaults>` +
				`<powerInfo><key type="VirtualMachine">1</key><startOrder>1</startOrder><startDelay>-1</startDelay>` +
				`<waitForHeartbeat>systemDefault</waitForHeartbeat><startAction>PowerOn</startAction><stopDelay>-1</stopDelay>` +
				`<stopAction>SystemDefault</stopAction></powerInfo></val></propSet></objects>`,
			want: &types.HostAutoStartManagerConfig{
				Defaults: &types.AutoStartDefaults{
					Enabled: types.NewBool(true), StartDelay: 15, StopDelay: 5,
					WaitForHeartbeat: types.NewBool(true), StopAction: "GuestShutdown",
				},
				PowerInfo: []types.AutoStartPowerInfo{{
					Key:        types.ManagedObjectReference{Type: "VirtualMachine", Value: "1"},
					StartOrder: 1, StartDelay: -1, WaitForHeartbeat: "systemDefault",
					StartAction: "PowerOn", StopDelay: -1, StopAction: "SystemDefault",
				}},
			},
		},
		{
			name: "no permission",
			objects: `<objects><obj type="HostAutoStartManager">ha-autostart-mgr</obj><missingSet><path>config</path>` +
				`<fault><fault xsi:type="NoPermission"><object type="HostAutoStartManager">ha-autostart-mgr</object>` +
				`<privilegeId>System.Read</privilegeId></fault><localizedMessage></localizedMessage></fault></missingSet></objects>`,
		},
		{
			name: "the object does not exist",
			objects: `<objects><obj type="HostAutoStartManager">ha-autostart-mgr</obj><missingSet><path></path>` +
				`<fault><fault xsi:type="ManagedObjectNotFound"><obj type="HostAutoStartManager">ha-autostart-mgr</obj></fault>` +
				`<localizedMessage></localizedMessage></fault></missingSet></objects>`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := soapClient(t, func(string) string {
				return `<RetrievePropertiesExResponse xmlns="urn:vim25"><returnval>` + host + tc.objects +
					`</returnval></RetrievePropertiesExResponse>`
			})
			inv, err := c.inventory(context.Background())
			if err != nil {
				t.Fatalf("inventory: %v", err)
			}
			if tc.want == nil {
				if inv.autoStart != nil {
					t.Fatalf("autoStart = %+v, want nil", inv.autoStart)
				}
				return
			}
			if inv.autoStart == nil {
				t.Fatal("autoStart = nil")
			}
			got, want := inv.autoStart, tc.want
			if *got.Defaults.Enabled != *want.Defaults.Enabled || got.Defaults.StartDelay != want.Defaults.StartDelay ||
				got.Defaults.StopDelay != want.Defaults.StopDelay ||
				*got.Defaults.WaitForHeartbeat != *want.Defaults.WaitForHeartbeat ||
				got.Defaults.StopAction != want.Defaults.StopAction {
				t.Errorf("defaults = %+v, want %+v", *got.Defaults, *want.Defaults)
			}
			if !slices.EqualFunc(got.PowerInfo, want.PowerInfo, func(a, b types.AutoStartPowerInfo) bool {
				return a.Key == b.Key && a.StartOrder == b.StartOrder && a.StartDelay == b.StartDelay &&
					a.WaitForHeartbeat == b.WaitForHeartbeat && a.StartAction == b.StartAction &&
					a.StopDelay == b.StopDelay && a.StopAction == b.StopAction
			}) {
				t.Errorf("powerInfo = %+v, want %+v", got.PowerInfo, want.PowerInfo)
			}
		})
	}
}
