// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package ipmi

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/torob/hypervisor-exporter/internal/metric"
	"github.com/torob/hypervisor-exporter/internal/sensor"
)

// fixture is the format of testdata/*.json. Each response is hex with the
// completion code first.
type fixture struct {
	Comment           string `json:"comment"`
	SDRRepositoryInfo string `json:"sdr_repository_info"`
	SDR               []struct {
		Name string `json:"name"`
		Note string `json:"note"`
		Hex  string `json:"hex"`
	} `json:"sdr"`
	// Readings has the Get Sensor Reading responses. The key is
	// "<owner>/<lun>/<sensor number>" in hex, for example "20/0/1a".
	Readings         map[string]string `json:"readings"`
	DCMIPowerReading string            `json:"dcmi_power_reading"`
	SELInfo          string            `json:"sel_info"`
}

// fakeBMC is a Transport that answers like a BMC.
type fakeBMC struct {
	// info is the Get SDR Repository Info response. If it is nil, the
	// response has added, erased and the number of records.
	info          []byte
	added, erased uint32
	records       [][]byte           // SDR records with header, in SDR order.
	readings      map[[2]byte][]byte // Key: LUN and sensor number.
	dcmi          []byte             // Nil: completion code 0xC1.
	sel           []byte             // Nil: completion code 0xC1.
	// maxRead > 0: a Get SDR for more bytes gives completion code 0xCA.
	maxRead int
	// hook, if set, sees each request first. If ok is true, its answer is
	// the response.
	hook func(req Request) (cc byte, data []byte, err error, ok bool)

	res    uint16    // The current reservation ID.
	reqs   []Request // All requests.
	closed int
}

func unhex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		t.Fatalf("hex %q: %v", s, err)
	}
	return b
}

func loadBMC(t testing.TB, name string) *fakeBMC {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var f fixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	b := &fakeBMC{
		info:     unhex(t, f.SDRRepositoryInfo),
		readings: make(map[[2]byte][]byte),
		dcmi:     unhex(t, f.DCMIPowerReading),
		sel:      unhex(t, f.SELInfo),
	}
	for _, r := range f.SDR {
		b.records = append(b.records, unhex(t, r.Hex))
	}
	for k, v := range f.Readings {
		parts := strings.Split(k, "/")
		if len(parts) != 3 {
			t.Fatalf("reading key %q", k)
		}
		var key [2]byte
		for i, p := range parts[1:] {
			n, err := strconv.ParseUint(p, 16, 8)
			if err != nil {
				t.Fatalf("reading key %q: %v", k, err)
			}
			key[i] = byte(n)
		}
		b.readings[key] = unhex(t, v)
	}
	return b
}

// newBMC returns a fake BMC with the records and the SDR addition timestamp 1.
func newBMC(records ...[]byte) *fakeBMC {
	return &fakeBMC{
		added:    1,
		records:  records,
		readings: make(map[[2]byte][]byte),
	}
}

func split(resp []byte) (byte, []byte, error) {
	if len(resp) == 0 {
		return 0xc1, nil, nil
	}
	return resp[0], slices.Clone(resp[1:]), nil
}

func (f *fakeBMC) Do(ctx context.Context, req Request) (byte, []byte, error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	req.Data = slices.Clone(req.Data)
	f.reqs = append(f.reqs, req)
	if f.hook != nil {
		if cc, data, err, ok := f.hook(req); ok {
			return cc, data, err
		}
	}
	switch [2]byte{req.NetFn, req.Cmd} {
	case [2]byte{netFnStorage, cmdGetSDRRepositoryInfo}:
		if f.info != nil {
			return split(f.info)
		}
		b := binary.LittleEndian.AppendUint16([]byte{0x51}, uint16(len(f.records)))
		b = binary.LittleEndian.AppendUint16(b, 0x1000)
		b = binary.LittleEndian.AppendUint32(b, f.added)
		b = binary.LittleEndian.AppendUint32(b, f.erased)
		return 0, append(b, 0x23), nil
	case [2]byte{netFnStorage, cmdReserveSDRRepository}:
		f.res++
		return 0, binary.LittleEndian.AppendUint16(nil, f.res), nil
	case [2]byte{netFnStorage, cmdGetSDR}:
		return f.getSDR(req.Data)
	case [2]byte{netFnSensor, cmdGetSensorReading}:
		if len(req.Data) != 1 {
			return 0xc7, nil, nil
		}
		resp, ok := f.readings[[2]byte{req.LUN, req.Data[0]}]
		if !ok {
			return 0xcb, nil, nil
		}
		return split(resp)
	case [2]byte{netFnGroup, cmdDCMIGetPowerReading}:
		if !slices.Equal(req.Data, []byte{0xdc, 0x01, 0x00, 0x00}) {
			return 0xcc, nil, nil
		}
		return split(f.dcmi)
	case [2]byte{netFnStorage, cmdGetSELInfo}:
		return split(f.sel)
	}
	return 0xc1, nil, nil
}

func (f *fakeBMC) getSDR(data []byte) (byte, []byte, error) {
	if len(data) != 6 {
		return 0xc7, nil, nil
	}
	res := binary.LittleEndian.Uint16(data)
	id := binary.LittleEndian.Uint16(data[2:])
	off, n := int(data[4]), int(data[5])
	i := 0
	if id != 0 {
		i = slices.IndexFunc(f.records, func(r []byte) bool { return binary.LittleEndian.Uint16(r) == id })
	}
	switch {
	case i < 0 || i >= len(f.records):
		return 0xcb, nil, nil
	case off != 0 && res != f.res:
		return ccReservationCanceled, nil, nil
	case f.maxRead > 0 && n > f.maxRead:
		return ccCannotReturn, nil, nil
	case off > len(f.records[i]):
		return 0xc9, nil, nil
	}
	rec := f.records[i]
	next := uint16(lastRecord)
	if i+1 < len(f.records) {
		next = binary.LittleEndian.Uint16(f.records[i+1])
	}
	out := binary.LittleEndian.AppendUint16(nil, next)
	return 0, append(out, rec[off:min(off+n, len(rec))]...), nil
}

func (f *fakeBMC) Close() error {
	f.closed++
	return nil
}

// count returns the number of requests with the command cmd of netfn.
func (f *fakeBMC) count(netFn, cmd byte) int {
	n := 0
	for _, r := range f.reqs {
		if r.NetFn == netFn && r.Cmd == cmd {
			n++
		}
	}
	return n
}

// sdrRec describes an SDR record for a test.
type sdrRec struct {
	id      uint16
	compact bool
	owner   byte // 0 means 0x20.
	lun     byte
	num     byte
	stype   byte
	etype   byte // 0 means threshold (0x01) for Full, 0x6F for Compact.
	units1  byte
	base    byte
	lin     byte
	m, b    int
	k1, k2  int
	name    string
	typeLen byte   // 0 means 8-bit ASCII with the length of name.
	idBytes []byte // Nil means name.
}

func (s sdrRec) bytes() []byte {
	fixed := fullMinLen
	if s.compact {
		fixed = compactMinLen
	}
	id := s.idBytes
	if id == nil {
		id = []byte(s.name)
	}
	r := make([]byte, fixed, fixed+len(id))
	binary.LittleEndian.PutUint16(r, s.id)
	r[2] = 0x51
	r[3] = recordFull
	r[5] = 0x20
	if s.owner != 0 {
		r[5] = s.owner
	}
	r[6] = s.lun
	r[7] = s.num
	r[12] = s.stype
	r[13] = s.etype
	r[20] = s.units1
	r[21] = s.base
	typeLen := s.typeLen
	if typeLen == 0 {
		typeLen = 0xc0 | byte(len(id))
	}
	if s.compact {
		r[3] = recordCompact
		if r[13] == 0 {
			r[13] = eventSensorSpecific
		}
		r[compactIDAt] = typeLen
	} else {
		if r[13] == 0 {
			r[13] = eventThreshold
		}
		r[23] = s.lin
		m, b := s.m&0x3ff, s.b&0x3ff
		r[24], r[25] = byte(m), byte(m>>8)<<6
		r[26], r[27] = byte(b), byte(b>>8)<<6
		r[29] = byte(s.k2&0xf)<<4 | byte(s.k1&0xf)
		r[fullIDAt] = typeLen
	}
	r = append(r, id...)
	r[4] = byte(len(r) - headerLen)
	return r
}

// testReader returns a reader for bmc. The sleeps of the reader go to
// *sleeps and do not wait.
func testReader(bmc Transport, roles *sensor.Roles) (*Reader, *[]time.Duration) {
	r := New(Options{Host: "pve01", Roles: roles, Open: func() (Transport, error) { return bmc, nil }})
	sleeps := new([]time.Duration)
	r.sleep = func(ctx context.Context, d time.Duration) error {
		*sleeps = append(*sleeps, d)
		return ctx.Err()
	}
	return r, sleeps
}

// format writes a sample as name{label="value",...} value, without the
// hypervisor_host_ prefix and the host label. It writes empty labels too.
func format(s metric.Sample) string {
	var labels []string
	for i, l := range s.Desc.Labels {
		if l != "host" {
			labels = append(labels, l+"="+strconv.Quote(s.Labels[i]))
		}
	}
	return strings.TrimPrefix(s.Desc.Name, "hypervisor_host_") + "{" + strings.Join(labels, ",") + "} " +
		strconv.FormatFloat(s.Value, 'g', -1, 64)
}

func formatAll(samples []metric.Sample) []string {
	out := make([]string, len(samples))
	for i, s := range samples {
		out[i] = format(s)
	}
	return out
}

// mustRead reads once and fails the test on an error.
func mustRead(t *testing.T, r *Reader) []string {
	t.Helper()
	samples, err := r.Read(context.Background())
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	return formatAll(samples)
}

func diffLines(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("samples:\n got: %s\nwant: %s", strings.Join(got, "\n      "), strings.Join(want, "\n      "))
	}
}
