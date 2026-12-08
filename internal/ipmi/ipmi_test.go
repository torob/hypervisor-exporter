// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package ipmi

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/torob/hypervisor-exporter/internal/loop"
	"github.com/torob/hypervisor-exporter/internal/metric"
	"github.com/torob/hypervisor-exporter/internal/sensor"
)

var update = flag.Bool("update", false, "write the golden files in testdata")

var _ loop.Reader = (*Reader)(nil)

func testRoles(t *testing.T) *sensor.Roles {
	t.Helper()
	roles, errs := sensor.Compile([]sensor.RuleSpec{
		{Match: "01-Inlet Ambient|System Temp", SensorType: "temperature", Role: "inlet"},
		{Match: `0[0-9]-CPU [0-9]+|CPU[0-9]+ Temp`, SensorType: "temperature", Role: "cpu"},
		{Match: "PS Status #2", Role: "psu2"},
	})
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	return roles
}

// readText reads once and returns the samples in the text format.
func readText(t *testing.T, r *Reader) string {
	t.Helper()
	samples, err := r.Read(context.Background())
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	res, errs := metric.NewResult(samples)
	if len(errs) > 0 {
		t.Fatalf("NewResult: %v", errs)
	}
	var buf bytes.Buffer
	if err := metric.Write(&buf, metric.WriteOptions{}, res); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func TestGolden(t *testing.T) {
	for _, name := range []string{"hpe", "supermicro"} {
		t.Run(name, func(t *testing.T) {
			bmc := loadBMC(t, name)
			r, sleeps := testReader(bmc, testRoles(t))
			got := readText(t, r)
			golden := filepath.Join("testdata", name+".golden")
			if *update {
				if err := os.WriteFile(golden, []byte(got), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			if got != string(want) {
				t.Errorf("output differs from %s (run with -update to write it):\n%s", golden, got)
			}
			if len(*sleeps) != 0 {
				t.Errorf("%d sleeps, want 0", len(*sleeps))
			}

			// The second read uses the SDR in memory.
			n := bmc.count(netFnStorage, cmdGetSDR)
			if again := readText(t, r); again != got {
				t.Errorf("second read differs:\n%s", again)
			}
			if m := bmc.count(netFnStorage, cmdGetSDR); m != n {
				t.Errorf("second read sent %d Get SDR requests, want 0", m-n)
			}
			if c := bmc.count(netFnStorage, cmdReserveSDRRepository); c != 1 {
				t.Errorf("%d reservations, want 1", c)
			}
		})
	}
}

// tempSensor returns a Full temperature record and sets its reading.
func tempSensor(bmc *fakeBMC, id uint16, num byte, name string, raw byte) {
	bmc.records = append(bmc.records, sdrRec{id: id, num: num, stype: 0x01, base: 1, m: 1, name: name}.bytes())
	bmc.readings[[2]byte{0, num}] = []byte{0, raw, 0xc0, 0}
}

func TestSDRReadOnlyOnChange(t *testing.T) {
	bmc := newBMC()
	tempSensor(bmc, 1, 1, "Temp A", 30)
	r, _ := testReader(bmc, nil)

	steps := []struct {
		name           string
		added, erased  uint32
		rename         string // Not empty: the BMC has a new SDR with this name.
		wantSDR        bool
		wantSensorName string
	}{
		{name: "first read", added: 1, wantSDR: true, wantSensorName: "Temp A"},
		{name: "same times", added: 1, wantSensorName: "Temp A"},
		{name: "new addition time", added: 5, rename: "Temp B", wantSDR: true, wantSensorName: "Temp B"},
		{name: "new erase time", added: 5, erased: 9, rename: "Temp C", wantSDR: true, wantSensorName: "Temp C"},
		{name: "same times again", added: 5, erased: 9, rename: "Temp D", wantSensorName: "Temp C"},
		{name: "same maximum", added: 9, erased: 3, rename: "Temp D", wantSDR: true, wantSensorName: "Temp D"},
		{name: "older times", added: 2, erased: 2, rename: "Temp E", wantSDR: true, wantSensorName: "Temp E"},
	}
	for _, s := range steps {
		bmc.added, bmc.erased = s.added, s.erased
		if s.rename != "" {
			bmc.records = nil
			tempSensor(bmc, 1, 1, s.rename, 30)
		}
		before := bmc.count(netFnStorage, cmdReserveSDRRepository)
		got := mustRead(t, r)
		if read := bmc.count(netFnStorage, cmdReserveSDRRepository) > before; read != s.wantSDR {
			t.Errorf("%s: SDR read = %v, want %v", s.name, read, s.wantSDR)
		}
		want := []string{
			`sensor_value{sensor="` + s.wantSensorName + `",sensor_type="temperature",unit="celsius",role=""} 30`,
			`sensor_health{sensor="` + s.wantSensorName + `",sensor_type="temperature",role="",state="nominal"} 0`,
		}
		diffLines(t, got, want)
	}
}

func TestSDRReadAgain(t *testing.T) {
	const none = 0xffffffff
	type step struct {
		name          string
		after         time.Duration // The time since the previous step.
		added, erased uint32
		records       int // The number of records in the SDR.
		wantSDR       bool
	}
	tests := []struct {
		name  string
		steps []step
	}{
		{
			name: "record count",
			steps: []step{
				{name: "first read", added: 7, records: 1, wantSDR: true},
				{name: "same", added: 7, records: 1},
				{name: "record added", added: 7, records: 2, wantSDR: true},
				{name: "record removed", added: 7, records: 1, wantSDR: true},
				{name: "timestamps work, no refresh", after: time.Hour, added: 7, records: 1},
			},
		},
		{
			name: "only the addition timestamp",
			steps: []step{
				{name: "first read", added: 7, records: 1, wantSDR: true},
				{name: "no refresh", after: time.Hour, added: 7, records: 1},
			},
		},
		{
			name: "addition changes, erase 0xFFFFFFFF",
			steps: []step{
				{name: "first read", added: 7, erased: none, records: 1, wantSDR: true},
				{name: "same", added: 7, erased: none, records: 1},
				{name: "record replaced", added: 8, erased: none, records: 1, wantSDR: true},
			},
		},
		{
			name: "addition 0xFFFFFFFF, erase changes",
			steps: []step{
				{name: "first read", added: none, erased: 7, records: 1, wantSDR: true},
				{name: "same", added: none, erased: 7, records: 1},
				{name: "record replaced", added: none, erased: 8, records: 1, wantSDR: true},
			},
		},
		{
			name: "only the erase timestamp",
			steps: []step{
				{name: "first read", added: none, erased: 7, records: 1, wantSDR: true},
				{name: "no refresh", after: time.Hour, added: none, erased: 7, records: 1},
			},
		},
		{
			name: "timestamps 0",
			steps: []step{
				{name: "first read", records: 1, wantSDR: true},
				{name: "before the refresh", after: 10*time.Minute - time.Second, records: 1},
				{name: "refresh", after: time.Second, records: 1, wantSDR: true},
				{name: "record added", after: 3 * time.Minute, records: 2, wantSDR: true},
				{name: "before the next refresh", after: 10*time.Minute - time.Second, records: 2},
				{name: "next refresh", after: time.Second, records: 2, wantSDR: true},
			},
		},
		{
			name: "timestamps 0xFFFFFFFF",
			steps: []step{
				{name: "first read", added: none, erased: none, records: 1, wantSDR: true},
				{name: "before the refresh", after: 9 * time.Minute, added: none, erased: none, records: 1},
				{name: "refresh", after: 2 * time.Minute, added: none, erased: none, records: 1, wantSDR: true},
			},
		},
		{
			name: "addition 0, erase 0xFFFFFFFF",
			steps: []step{
				{name: "first read", erased: none, records: 1, wantSDR: true},
				{name: "refresh", after: 10 * time.Minute, erased: none, records: 1, wantSDR: true},
			},
		},
		{
			name: "timestamps start to work",
			steps: []step{
				{name: "first read", records: 1, wantSDR: true},
				{name: "timestamp set", after: time.Minute, added: 7, records: 1, wantSDR: true},
				{name: "no refresh", after: time.Hour, added: 7, records: 1},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bmc := newBMC()
			r, _ := testReader(bmc, nil)
			now := time.Unix(1_000_000, 0)
			r.now = func() time.Time { return now }
			for _, s := range tt.steps {
				now = now.Add(s.after)
				bmc.added, bmc.erased, bmc.records = s.added, s.erased, nil
				for i := range s.records {
					tempSensor(bmc, uint16(i+1), byte(i+1), fmt.Sprintf("Temp %d", i+1), 30)
				}
				before := bmc.count(netFnStorage, cmdReserveSDRRepository)
				got := mustRead(t, r)
				if read := bmc.count(netFnStorage, cmdReserveSDRRepository) > before; read != s.wantSDR {
					t.Errorf("%s: SDR read = %v, want %v", s.name, read, s.wantSDR)
				}
				if want := 2 * s.records; len(got) != want {
					t.Errorf("%s: %d samples, want %d", s.name, len(got), want)
				}
			}
		})
	}
}

func TestSDRReadLogLevel(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{
		Level: slog.LevelDebug,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	}))
	bmc := newBMC()
	bmc.added = 0
	tempSensor(bmc, 1, 1, "Temp", 30)
	r := New(Options{Host: "pve01", Logger: log, Open: func() (Transport, error) { return bmc, nil }})
	now := time.Unix(1_000_000, 0)
	r.now = func() time.Time { return now }
	mustRead(t, r) // The first read is a change.
	now = now.Add(sdrRefresh)
	mustRead(t, r) // The refresh is not a change.
	var got []string
	for line := range strings.Lines(buf.String()) {
		if strings.Contains(line, "read the ipmi sdr") {
			got = append(got, strings.TrimSpace(line))
		}
	}
	diffLines(t, got, []string{
		`level=INFO msg="read the ipmi sdr" records=1 sensors=1`,
		`level=DEBUG msg="read the ipmi sdr" records=1 sensors=1`,
	})
}

func TestOpenFailsThenWorks(t *testing.T) {
	bmc := newBMC()
	tempSensor(bmc, 1, 1, "Temp", 25)
	opens := 0
	r := New(Options{Host: "pve01", Open: func() (Transport, error) {
		opens++
		if opens == 1 {
			return nil, errors.New("open /dev/ipmi0: no such file or directory")
		}
		return bmc, nil
	}})
	_, err := r.Read(context.Background())
	if err == nil || !strings.Contains(err.Error(), "open ipmi device") {
		t.Fatalf("first Read error = %v, want an open error", err)
	}
	if len(mustRead(t, r)) != 2 {
		t.Error("second read: want 2 samples")
	}
	mustRead(t, r)
	if opens != 2 {
		t.Errorf("%d opens, want 2 (the device stays open)", opens)
	}
	if err := r.Close(); err != nil || bmc.closed != 1 {
		t.Errorf("Close = %v, %d closes, want 1", err, bmc.closed)
	}
	mustRead(t, r)
	if opens != 3 {
		t.Errorf("%d opens after Close, want 3", opens)
	}
}

func TestReadErrors(t *testing.T) {
	ioErr := errors.New("ioctl: no such device")
	tests := []struct {
		name string
		// fail returns the error for a request, or nil.
		fail       func(req Request) error
		ctx        func() (context.Context, context.CancelFunc)
		wantErr    error
		wantClosed int
	}{
		{
			name: "transport error at a reading",
			fail: func(req Request) error {
				if req.Cmd == cmdGetSensorReading && req.Data[0] == 2 {
					return ioErr
				}
				return nil
			},
			wantErr:    ioErr,
			wantClosed: 1,
		},
		{
			name: "transport error at the SDR",
			fail: func(req Request) error {
				if req.Cmd == cmdGetSDR {
					return ioErr
				}
				return nil
			},
			wantErr:    ioErr,
			wantClosed: 1,
		},
		{
			name: "transport error at DCMI",
			fail: func(req Request) error {
				if req.NetFn == netFnGroup {
					return ioErr
				}
				return nil
			},
			wantErr:    ioErr,
			wantClosed: 1,
		},
		{
			name: "device timeout at SEL",
			fail: func(req Request) error {
				if req.Cmd == cmdGetSELInfo {
					return errTimeout
				}
				return nil
			},
			wantErr: errTimeout,
		},
		{
			name: "context deadline",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(context.Background(), time.Unix(1, 0))
			},
			wantErr: context.DeadlineExceeded,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bmc := newBMC()
			tempSensor(bmc, 1, 1, "Temp 1", 25)
			tempSensor(bmc, 2, 2, "Temp 2", 26)
			bmc.hook = func(req Request) (byte, []byte, error, bool) {
				if tt.fail != nil {
					if err := tt.fail(req); err != nil {
						return 0, nil, err, true
					}
				}
				return 0, nil, nil, false
			}
			opens := 0
			r := New(Options{Host: "pve01", Open: func() (Transport, error) { opens++; return bmc, nil }})
			ctx, cancel := context.Background(), context.CancelFunc(func() {})
			if tt.ctx != nil {
				ctx, cancel = tt.ctx()
			}
			defer cancel()
			samples, err := r.Read(ctx)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Read error = %v, want %v", err, tt.wantErr)
			}
			if samples != nil {
				t.Errorf("Read returned %d samples with the error", len(samples))
			}
			if bmc.closed != tt.wantClosed {
				t.Errorf("%d closes, want %d", bmc.closed, tt.wantClosed)
			}
			// The next read works, and opens the device again only after
			// a transport error.
			bmc.hook = nil
			mustRead(t, r)
			if want := 1 + tt.wantClosed; opens != want {
				t.Errorf("%d opens, want %d", opens, want)
			}
		})
	}
}

func TestBusyRetry(t *testing.T) {
	tests := []struct {
		name      string
		cmd       byte
		busy      int
		want      []string
		wantErr   string
		wantSleep int
	}{
		{
			name: "reading busy 3 times", cmd: cmdGetSensorReading, busy: 3, wantSleep: 3,
			want: []string{
				`sensor_value{sensor="Temp",sensor_type="temperature",unit="celsius",role=""} 25`,
				`sensor_health{sensor="Temp",sensor_type="temperature",role="",state="nominal"} 0`,
			},
		},
		{
			name: "reading busy 4 times", cmd: cmdGetSensorReading, busy: 4, wantSleep: 3,
			want: []string{`sensor_health{sensor="Temp",sensor_type="temperature",role="",state="no reading"} 3`},
		},
		{
			name: "SDR busy 3 times", cmd: cmdGetSDR, busy: 3, wantSleep: 3,
			want: []string{
				`sensor_value{sensor="Temp",sensor_type="temperature",unit="celsius",role=""} 25`,
				`sensor_health{sensor="Temp",sensor_type="temperature",role="",state="nominal"} 0`,
			},
		},
		{name: "repository info busy 4 times", cmd: cmdGetSDRRepositoryInfo, busy: 4, wantSleep: 3, wantErr: "completion code 0xc0"},
		{name: "reserve busy 4 times", cmd: cmdReserveSDRRepository, busy: 4, wantSleep: 3, wantErr: "completion code 0xc0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bmc := newBMC()
			tempSensor(bmc, 1, 1, "Temp", 25)
			busy := 0
			bmc.hook = func(req Request) (byte, []byte, error, bool) {
				if req.Cmd == tt.cmd && busy < tt.busy {
					busy++
					return ccBusy, nil, nil, true
				}
				return 0, nil, nil, false
			}
			r, sleeps := testReader(bmc, nil)
			samples, err := r.Read(context.Background())
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("Read error = %v, want %q", err, tt.wantErr)
				}
			} else {
				if err != nil {
					t.Fatalf("Read: %v", err)
				}
				diffLines(t, formatAll(samples), tt.want)
			}
			if len(*sleeps) != tt.wantSleep {
				t.Errorf("%d sleeps, want %d", len(*sleeps), tt.wantSleep)
			}
			for _, d := range *sleeps {
				if d != 100*time.Millisecond {
					t.Errorf("sleep %v, want 100ms", d)
				}
			}
		})
	}

	t.Run("context ends in the wait", func(t *testing.T) {
		bmc := newBMC()
		bmc.hook = func(Request) (byte, []byte, error, bool) { return ccBusy, nil, nil, true }
		r, _ := testReader(bmc, nil)
		r.sleep = func(context.Context, time.Duration) error { return context.DeadlineExceeded }
		if _, err := r.Read(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Read error = %v, want context.DeadlineExceeded", err)
		}
		if bmc.closed != 0 {
			t.Error("the transport was closed after a timeout")
		}
	})
}

func TestPowerAndSEL(t *testing.T) {
	dcmi := func(state byte) []byte {
		b := []byte{0x00, 0xdc, 0x1d, 0x01}
		b = append(b, make([]byte, 14)...)
		return append(b, state)
	}
	sel := []byte{0x00, 0x51, 0x2a, 0x01, 0x00, 0x10}
	tests := []struct {
		name      string
		dcmi, sel []byte
		want      []string
	}{
		{"both", dcmi(0x40), sel, []string{`power_watts{} 285`, `sel_entries{} 298`}},
		{"power not active", dcmi(0xbf), sel, []string{`sel_entries{} 298`}},
		{"DCMI not supported", []byte{0xc1}, sel, []string{`sel_entries{} 298`}},
		{"DCMI response short", dcmi(0x40)[:18], sel, []string{`sel_entries{} 298`}},
		{"SEL not supported", dcmi(0x40), []byte{0xc1}, []string{`power_watts{} 285`}},
		{"SEL response short", dcmi(0x40), []byte{0x00, 0x51, 0x2a}, []string{`power_watts{} 285`}},
		{"none", nil, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bmc := newBMC()
			bmc.dcmi, bmc.sel = tt.dcmi, tt.sel
			r, _ := testReader(bmc, nil)
			diffLines(t, mustRead(t, r), tt.want)
		})
	}
}

func TestNamesAndRoles(t *testing.T) {
	ps := func(id uint16, num byte) []byte {
		return sdrRec{id: id, compact: true, num: num, stype: 0x08, name: "PS Status"}.bytes()
	}
	bmc := newBMC(
		ps(1, 1), ps(2, 2), ps(3, 3),
		sdrRec{id: 4, num: 4, stype: 0x01, base: 1, m: 1, name: "Inlet"}.bytes(),
		sdrRec{id: 5, num: 5, stype: 0x04, base: 18, m: 1, name: "Inlet"}.bytes(),
		sdrRec{id: 6, num: 6, stype: 0x04, base: 18, m: 1, name: "Inlet #2"}.bytes(),
	)
	for n := byte(1); n <= 6; n++ {
		bmc.readings[[2]byte{0, n}] = []byte{0, 10, 0xc0, 0x01}
	}
	roles, errs := sensor.Compile([]sensor.RuleSpec{
		{Match: "PS Status #2", Role: "psu2"},
		{Match: "Inlet", SensorType: "fan", Role: "inlet_fan"},
		{Match: "Inlet.*", SensorType: "temperature", Role: "inlet"},
		{Match: "Inl", Role: "partial"},
		{Match: "Inlet #2.*", Role: "fan2"},
	})
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	r, _ := testReader(bmc, roles)
	diffLines(t, mustRead(t, r), []string{
		`sensor_health{sensor="PS Status",sensor_type="other",role="",state="nominal"} 0`,
		`sensor_health{sensor="PS Status #2",sensor_type="other",role="psu2",state="nominal"} 0`,
		`sensor_health{sensor="PS Status #3",sensor_type="other",role="",state="nominal"} 0`,
		`sensor_value{sensor="Inlet",sensor_type="temperature",unit="celsius",role="inlet"} 10`,
		`sensor_health{sensor="Inlet",sensor_type="temperature",role="inlet",state="warning"} 1`,
		`sensor_value{sensor="Inlet #2",sensor_type="fan",unit="rpm",role="fan2"} 10`,
		`sensor_health{sensor="Inlet #2",sensor_type="fan",role="fan2",state="warning"} 1`,
		`sensor_value{sensor="Inlet #2 #2",sensor_type="fan",unit="rpm",role="fan2"} 10`,
		`sensor_health{sensor="Inlet #2 #2",sensor_type="fan",role="fan2",state="warning"} 1`,
	})
}

func TestRecordSelection(t *testing.T) {
	bmc := newBMC(
		sdrRec{id: 1, num: 1, stype: 0x01, base: 1, m: 1, name: "LUN 0"}.bytes(),
		sdrRec{id: 2, num: 1, lun: 2, stype: 0x01, base: 1, m: 1, name: "LUN 2"}.bytes(),
		sdrRec{id: 3, num: 7, owner: 0x2c, stype: 0x01, base: 1, m: 1, name: "ME"}.bytes(),
		sdrRec{id: 4, compact: true, num: 8, owner: 0x2c, stype: 0x08, name: "ME PS"}.bytes(),
		// An Event-Only record (type 0x03) and an OEM record (type 0xC0).
		[]byte{0x05, 0x00, 0x51, 0x03, 0x0c, 0x20, 0x00, 0x09, 0x07, 0x01, 0x10, 0x6f, 0x01, 0x00, 0x00, 0x00, 0xc0},
		[]byte{0x06, 0x00, 0x51, 0xc0, 0x05, 0x0b, 0x00, 0x00, 0x01, 0x02},
	)
	bmc.readings[[2]byte{0, 1}] = []byte{0, 20, 0xc0, 0}
	bmc.readings[[2]byte{2, 1}] = []byte{0, 21, 0xc0, 0}
	r, _ := testReader(bmc, nil)
	diffLines(t, mustRead(t, r), []string{
		`sensor_value{sensor="LUN 0",sensor_type="temperature",unit="celsius",role=""} 20`,
		`sensor_health{sensor="LUN 0",sensor_type="temperature",role="",state="nominal"} 0`,
		`sensor_value{sensor="LUN 2",sensor_type="temperature",unit="celsius",role=""} 21`,
		`sensor_health{sensor="LUN 2",sensor_type="temperature",role="",state="nominal"} 0`,
	})
	if n := bmc.count(netFnSensor, cmdGetSensorReading); n != 2 {
		t.Errorf("%d readings, want 2", n)
	}
	// The body of records that are not Full or Compact is not read. Full
	// records: header and 2 chunks; the Compact record: header and 1
	// chunk; other records: header.
	if n, want := bmc.count(netFnStorage, cmdGetSDR), 3*3+2+2*1; n != want {
		t.Errorf("%d Get SDR requests, want %d", n, want)
	}
}
