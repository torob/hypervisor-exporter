// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package raid

import (
	"bytes"
	"context"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/torob/hypervisor-exporter/internal/loop"
	"github.com/torob/hypervisor-exporter/internal/metric"
)

var _ loop.Reader = (*Reader)(nil)

var update = flag.Bool("update", false, "write the golden files again")

// ssacliScript writes a fake ssacli that prints the status and config files.
// Other arguments give exit code 2.
func ssacliScript(t *testing.T, dir, status, config string) string {
	t.Helper()
	abs := func(f string) string {
		p, err := filepath.Abs(f)
		must(t, err)
		return quote(p)
	}
	return writeScript(t, dir, "ssacli", `case "$*" in
"ctrl all show status") cat `+abs(status)+` ;;
"ctrl all show config") cat `+abs(config)+` ;;
*) exit 2 ;;
esac
`)
}

// storcliScript writes a fake storcli64 that prints file.
func storcliScript(t *testing.T, dir, file string) string {
	t.Helper()
	p, err := filepath.Abs(file)
	must(t, err)
	return writeScript(t, dir, "storcli64", `[ "$*" = "/call show all J nolog" ] || exit 2
cat `+quote(p)+"\n")
}

func format(t *testing.T, samples []metric.Sample) string {
	t.Helper()
	res, errs := metric.NewResult(samples)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	var b bytes.Buffer
	must(t, metric.Write(&b, metric.WriteOptions{}, res))
	return b.String()
}

// TestReadMixedHost reads a host with an HPE controller, a MegaRAID
// controller and three RAID controllers that the reader does not support: a
// smartpqi card that is not from HPE, another driver and no driver. An Intel
// VMD device with the RAID class gives no series.
func TestReadMixedHost(t *testing.T) {
	root := fakePCI(t,
		fakeDev{addr: "0000:00:17.0", class: "0x010601", driver: "ahci"},
		fakeDev{addr: "0000:03:00.0", class: "0x010400", driver: "hpsa", vendor: "0x103c"},
		fakeDev{addr: "0000:18:00.0", class: "0x020000", driver: "ixgbe"},
		fakeDev{addr: "0000:3b:00.0", class: "0x010400", driver: "megaraid_sas"},
		fakeDev{addr: "0000:5e:00.0", class: "0x010400", driver: "aacraid"},
		fakeDev{addr: "0000:64:05.5", class: "0x010400", driver: "vmd"},
		fakeDev{addr: "0000:86:00.0", class: "0x010700", driver: "smartpqi", vendor: "0x9005"},
		fakeDev{addr: "0000:af:00.0", class: "0x010802", driver: "nvme"},
		fakeDev{addr: "0000:d8:00.0", class: "0x010400"},
	)
	dir := t.TempDir()
	r := New(Options{
		Root:        root,
		SSACLIPath:  ssacliScript(t, dir, "testdata/ssacli-status-two.txt", "testdata/ssacli-config-two.txt"),
		StorCLIPath: storcliScript(t, dir, "testdata/storcli-cachevault.json"),
		Timeout:     10 * time.Second,
		Host:        "pve01",
	})
	samples, err := r.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := format(t, samples)
	const golden = "testdata/mixed.golden"
	if *update {
		must(t, os.WriteFile(golden, []byte(got), 0o600))
	}
	want := string(readFile(t, golden))
	if got != want {
		t.Errorf("output differs from %s (run with -update to write it again)\ngot:\n%s", golden, got)
	}
}

// TestReadTools checks that the reader runs only the tools that the
// controllers need.
func TestReadTools(t *testing.T) {
	dir := t.TempDir()
	fail := writeScript(t, dir, "fail", "exit 1\n")
	ssacli := ssacliScript(t, dir, "testdata/ssacli-status-one.txt", "testdata/ssacli-config-one.txt")
	storcli := storcliScript(t, dir, "testdata/storcli-bbu.json")
	hpe := fakeDev{addr: "0000:5c:00.0", class: "0x010700", driver: "smartpqi", vendor: "0x1590"}
	lsi := fakeDev{addr: "0000:3b:00.0", class: "0x010400", driver: "megaraid_sas"}
	nic := fakeDev{addr: "0000:18:00.0", class: "0x020000", driver: "ixgbe"}

	other := fakeDev{addr: "0000:86:00.0", class: "0x010700", driver: "smartpqi", vendor: "0x9005"}

	tests := []struct {
		name            string
		devs            []fakeDev
		ssacli, storcli string
		want            int // Number of samples.
	}{
		{"no controller", []fakeDev{nic}, fail, fail, 0},
		{"smartpqi not from HPE", []fakeDev{other}, fail, fail, 1},
		{"HPE and other smartpqi", []fakeDev{hpe, other}, ssacli, fail, 12},
		{"hpe only", []fakeDev{hpe, nic}, ssacli, fail, 11},
		{"megaraid only", []fakeDev{lsi}, fail, storcli, 11},
		{"both", []fakeDev{hpe, lsi}, ssacli, storcli, 22},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := New(Options{Root: fakePCI(t, tt.devs...), SSACLIPath: tt.ssacli, StorCLIPath: tt.storcli, Host: "pve01"})
			samples, err := r.Read(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(samples) != tt.want {
				t.Errorf("%d samples, want %d", len(samples), tt.want)
			}
		})
	}
}

func TestReadErrors(t *testing.T) {
	dir := t.TempDir()
	hpe := fakeDev{addr: "0000:5c:00.0", class: "0x010700", driver: "smartpqi", vendor: "0x1590"}
	lsi := fakeDev{addr: "0000:3b:00.0", class: "0x010400", driver: "megaraid_sas"}
	garbage := writeScript(t, dir, "garbage", "echo '<html>garbage</html>'\n")
	statusOnly := writeScript(t, dir, "status-only", `[ "$4" = status ] && cat `+quote(mustAbs(t, "testdata/ssacli-status-one.txt"))+"\n")
	okStorcli := storcliScript(t, dir, "testdata/storcli-cachevault.json")
	exit1 := writeScript(t, dir, "exit1", "exit 1\n")

	tests := []struct {
		name            string
		dev             fakeDev
		ssacli, storcli string
		want            string
	}{
		{"missing ssacli", hpe, filepath.Join(dir, "missing"), okStorcli, "missing ctrl all show status: "},
		{"ssacli exit code", hpe, exit1, okStorcli, "exit status 1"},
		{"ssacli config fails", hpe, statusOnly, okStorcli, "status-only ctrl all show config: exit status 1"},
		{"ssacli garbage", hpe, garbage, okStorcli, "ssacli status: no controller status"},
		{"missing storcli", lsi, exit1, filepath.Join(dir, "missing"), "missing /call show all J nolog: "},
		{"storcli exit code", lsi, garbage, exit1, "exit status 1"},
		{"storcli garbage", lsi, exit1, garbage, "storcli: invalid character"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := New(Options{Root: fakePCI(t, tt.dev), SSACLIPath: tt.ssacli, StorCLIPath: tt.storcli, Host: "pve01"})
			samples, err := r.Read(context.Background())
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %v, want %q", err, tt.want)
			}
			if samples != nil {
				t.Errorf("samples %v with an error", samples)
			}
		})
	}
}

func TestReadNoPCI(t *testing.T) {
	r := New(Options{Root: t.TempDir(), Host: "pve01"})
	if _, err := r.Read(context.Background()); err == nil || !strings.Contains(err.Error(), "read pci devices") {
		t.Fatalf("error %v, want a pci error", err)
	}
}

func mustAbs(t *testing.T, file string) string {
	t.Helper()
	p, err := filepath.Abs(file)
	must(t, err)
	return p
}

func TestSamples(t *testing.T) {
	got := format(t, samples("pve01", parts(
		compController, "c0", "Optimal",
		compPhysical, "c0/e252/s0", "Onln",
		compPhysical, "c0/e252/s0", "Rbld",
		compPhysical, "c0/e252/s0", "OfLn",
		compPhysical, "c0/e252/s1", "Something new",
		compController, "0000:5e:00.0", "unsupported driver aacraid",
		compBattery, "c0/battery", "",
		compBattery, "P440ar/battery", "Failed (Replace Batteries/Capacitors)",
		compCache, "P440ar/cache", "Permanently Disabled",
		compLogical, "c0/v2", "Rec",
	)))
	want := `hypervisor_host_storage_health{host="pve01",component="controller",name="c0",state="Optimal"} 0
hypervisor_host_storage_health{host="pve01",component="physical_drive",name="c0/e252/s0",state="Onln"} 0
hypervisor_host_storage_health{host="pve01",component="physical_drive",name="c0/e252/s0 #2",state="Rbld"} 1
hypervisor_host_storage_health{host="pve01",component="physical_drive",name="c0/e252/s0 #3",state="OfLn"} 2
hypervisor_host_storage_health{host="pve01",component="physical_drive",name="c0/e252/s1",state="Something new"} 3
hypervisor_host_storage_health{host="pve01",component="controller",name="0000:5e:00.0",state="unsupported driver aacraid"} 3
hypervisor_host_storage_health{host="pve01",component="battery",name="c0/battery"} 3
hypervisor_host_storage_health{host="pve01",component="battery",name="P440ar/battery",state="Failed (Replace Batteries/Capacitors)"} 2
hypervisor_host_storage_health{host="pve01",component="cache",name="P440ar/cache",state="Permanently Disabled"} 1
hypervisor_host_storage_health{host="pve01",component="logical_drive",name="c0/v2",state="Rec"} 1
`
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}
