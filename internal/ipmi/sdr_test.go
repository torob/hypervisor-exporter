// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package ipmi

import (
	"context"
	"encoding/binary"
	"slices"
	"strings"
	"testing"

	"github.com/torob/hypervisor-exporter/internal/sensor"
)

// longSensors returns a BMC with two Full records of 64 bytes (59 body
// bytes) and their readings.
func longSensors() *fakeBMC {
	bmc := newBMC()
	tempSensor(bmc, 1, 1, "Temperature ABCD", 30)
	tempSensor(bmc, 2, 2, "Temperature EFGH", 31)
	return bmc
}

// bodySizes returns the byte counts of the Get SDR body requests.
func bodySizes(reqs []Request) []int {
	var out []int
	for _, r := range reqs {
		if r.Cmd == cmdGetSDR && r.Data[4] != 0 {
			out = append(out, int(r.Data[5]))
		}
	}
	return out
}

func TestChunkFallback(t *testing.T) {
	tests := []struct {
		name    string
		maxRead int  // The fake BMC answers 0xCA for more bytes.
		ff      bool // Answer 0xFF in place of 0xCA.
		want    []int
		wantErr string
	}{
		{name: "32", want: []int{32, 27, 32, 27}},
		{name: "16", maxRead: 16, want: []int{32, 16, 16, 16, 11, 16, 16, 16, 11}},
		{name: "8", maxRead: 8, want: []int{32, 16, 8, 8, 8, 8, 8, 8, 8, 3, 8, 8, 8, 8, 8, 8, 8, 3}},
		{name: "16 with 0xFF", maxRead: 16, ff: true, want: []int{32, 16, 16, 16, 11, 16, 16, 16, 11}},
		{name: "0xCA at 8", maxRead: 7, want: []int{32, 16, 8}, wantErr: "completion code 0xca"},
		{name: "0xFF at 8", maxRead: 7, ff: true, want: []int{32, 16, 8}, wantErr: "completion code 0xff"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bmc := longSensors()
			bmc.maxRead = tt.maxRead
			if tt.ff {
				bmc.hook = func(req Request) (byte, []byte, error, bool) {
					if req.Cmd == cmdGetSDR && int(req.Data[5]) > tt.maxRead {
						return ccUnspecified, nil, nil, true
					}
					return 0, nil, nil, false
				}
				bmc.maxRead = 0
			}
			r, _ := testReader(bmc, nil)
			samples, err := r.Read(context.Background())
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("Read error = %v, want %q", err, tt.wantErr)
				}
			} else if err != nil || len(samples) != 4 {
				t.Errorf("Read = %d samples, %v; want 4 samples", len(samples), err)
			}
			if got := bodySizes(bmc.reqs); !slices.Equal(got, tt.want) {
				t.Errorf("body requests %v, want %v", got, tt.want)
			}
		})
	}

	t.Run("next SDR read starts with 32 again", func(t *testing.T) {
		bmc := longSensors()
		bmc.maxRead = 16
		r, _ := testReader(bmc, nil)
		mustRead(t, r)
		bmc.maxRead = 0
		bmc.added = 2
		bmc.reqs = nil
		mustRead(t, r)
		if got, want := bodySizes(bmc.reqs), []int{32, 27, 32, 27}; !slices.Equal(got, want) {
			t.Errorf("body requests %v, want %v", got, want)
		}
	})
}

func TestReservationCanceled(t *testing.T) {
	tests := []struct {
		name    string
		cancels int
		wantErr string
	}{
		{name: "once", cancels: 1},
		{name: "8 times", cancels: 8},
		{name: "9 times", cancels: 9, wantErr: "get sdr record 0x0002: reservation canceled 9 times"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bmc := longSensors()
			cancels := 0
			bmc.hook = func(req Request) (byte, []byte, error, bool) {
				// The BMC cancels the reservation before each body request
				// of record 2.
				if req.Cmd == cmdGetSDR && binary.LittleEndian.Uint16(req.Data[2:]) == 2 && req.Data[4] != 0 && cancels < tt.cancels {
					cancels++
					bmc.res++
				}
				return 0, nil, nil, false
			}
			r, _ := testReader(bmc, nil)
			samples, err := r.Read(context.Background())
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("Read error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || len(samples) != 4 {
				t.Fatalf("Read = %d samples, %v; want 4 samples", len(samples), err)
			}
			if n := bmc.count(netFnStorage, cmdReserveSDRRepository); n != 1+tt.cancels {
				t.Errorf("%d reservations, want %d", n, 1+tt.cancels)
			}
			// After the first 0xC5: reserve, then the header of the same
			// record.
			i := slices.IndexFunc(bmc.reqs, func(r Request) bool {
				return r.Cmd == cmdGetSDR && binary.LittleEndian.Uint16(r.Data[2:]) == 2 && r.Data[4] != 0
			})
			next := bmc.reqs[i+1 : i+3]
			if next[0].Cmd != cmdReserveSDRRepository || next[1].Cmd != cmdGetSDR ||
				binary.LittleEndian.Uint16(next[1].Data[2:]) != 2 || next[1].Data[4] != 0 {
				t.Errorf("after 0xC5: %+v, want reserve and the header of record 2", next)
			}
		})
	}
}

func TestRecordLinks(t *testing.T) {
	tests := []struct {
		name    string
		next    map[uint16]uint16 // Record ID (as requested) -> next record ID.
		wantErr string
	}{
		{name: "points to itself", next: map[uint16]uint16{2: 2}, wantErr: "sdr record 0x0002 points to itself"},
		{name: "first record points to itself", next: map[uint16]uint16{0: 1}, wantErr: "sdr record 0x0001 points to itself"},
		{name: "loop", next: map[uint16]uint16{3: 1}, wantErr: "sdr record 0x0003 points back to record 0x0001"},
		{name: "loop to the first record", next: map[uint16]uint16{3: 0}, wantErr: "sdr record 0x0003 points back to record 0x0000"},
		{name: "record not present", next: map[uint16]uint16{2: 7}, wantErr: "completion code 0xcb"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bmc := newBMC()
			tempSensor(bmc, 1, 1, "A", 1)
			tempSensor(bmc, 2, 2, "B", 2)
			tempSensor(bmc, 3, 3, "C", 3)
			bmc.hook = func(req Request) (byte, []byte, error, bool) {
				if req.Cmd != cmdGetSDR {
					return 0, nil, nil, false
				}
				cc, data, err := bmc.getSDR(req.Data)
				if next, ok := tt.next[binary.LittleEndian.Uint16(req.Data[2:])]; ok && cc == 0 {
					binary.LittleEndian.PutUint16(data, next)
				}
				return cc, data, err, true
			}
			r, _ := testReader(bmc, nil)
			if _, err := r.Read(context.Background()); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Read error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestSDRResponseErrors(t *testing.T) {
	tests := []struct {
		name    string
		hook    func(req Request) (byte, []byte, error, bool)
		wantErr string
	}{
		{
			name: "repository info short",
			hook: func(req Request) (byte, []byte, error, bool) {
				if req.Cmd == cmdGetSDRRepositoryInfo {
					return 0, make([]byte, 12), nil, true
				}
				return 0, nil, nil, false
			},
			wantErr: "get sdr repository info: response has 12 bytes",
		},
		{
			name: "repository info error",
			hook: func(req Request) (byte, []byte, error, bool) {
				if req.Cmd == cmdGetSDRRepositoryInfo {
					return 0xc1, nil, nil, true
				}
				return 0, nil, nil, false
			},
			wantErr: "get sdr repository info: completion code 0xc1",
		},
		{
			name: "reservation short",
			hook: func(req Request) (byte, []byte, error, bool) {
				if req.Cmd == cmdReserveSDRRepository {
					return 0, []byte{1}, nil, true
				}
				return 0, nil, nil, false
			},
			wantErr: "reserve sdr repository: response has 1 bytes",
		},
		{
			name: "header short",
			hook: func(req Request) (byte, []byte, error, bool) {
				if req.Cmd == cmdGetSDR {
					return 0, []byte{0xff, 0xff, 1, 0, 0x51, 1}, nil, true
				}
				return 0, nil, nil, false
			},
			wantErr: "header: 4 bytes",
		},
		{
			name: "header error",
			hook: func(req Request) (byte, []byte, error, bool) {
				if req.Cmd == cmdGetSDR {
					return ccCannotReturn, nil, nil, true
				}
				return 0, nil, nil, false
			},
			wantErr: "header: completion code 0xca",
		},
		{
			name: "no next record ID",
			hook: func(req Request) (byte, []byte, error, bool) {
				if req.Cmd == cmdGetSDR {
					return 0, []byte{0xff}, nil, true
				}
				return 0, nil, nil, false
			},
			wantErr: "response has 1 bytes",
		},
		{
			name: "body without data",
			hook: func(req Request) (byte, []byte, error, bool) {
				if req.Cmd == cmdGetSDR && req.Data[4] != 0 {
					return 0, []byte{0xff, 0xff}, nil, true
				}
				return 0, nil, nil, false
			},
			wantErr: "no data",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bmc := newBMC()
			tempSensor(bmc, 1, 1, "A", 1)
			bmc.hook = tt.hook
			r, _ := testReader(bmc, nil)
			if _, err := r.Read(context.Background()); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Read error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestShortBodyResponses(t *testing.T) {
	// The BMC returns at most 10 record bytes for each request, without an
	// error.
	bmc := longSensors()
	bmc.hook = func(req Request) (byte, []byte, error, bool) {
		if req.Cmd != cmdGetSDR {
			return 0, nil, nil, false
		}
		cc, data, err := bmc.getSDR(req.Data)
		if len(data) > 12 {
			data = data[:12]
		}
		return cc, data, err, true
	}
	r, _ := testReader(bmc, nil)
	diffLines(t, mustRead(t, r), []string{
		`sensor_value{sensor="Temperature ABCD",sensor_type="temperature",unit="celsius",role=""} 30`,
		`sensor_health{sensor="Temperature ABCD",sensor_type="temperature",role="",state="nominal"} 0`,
		`sensor_value{sensor="Temperature EFGH",sensor_type="temperature",unit="celsius",role=""} 31`,
		`sensor_health{sensor="Temperature EFGH",sensor_type="temperature",role="",state="nominal"} 0`,
	})
}

func TestDecodeRecord(t *testing.T) {
	tests := []struct {
		name string
		rec  []byte
		want *sensorDesc // Nil: skipped.
	}{
		{
			name: "full threshold",
			rec:  sdrRec{id: 1, lun: 1, num: 9, stype: 0x02, units1: 0x80, base: 4, lin: 0x8a, m: -3, b: 300, k1: -2, k2: 5, name: "12V"}.bytes(),
			want: &sensorDesc{
				name: "12V", typ: sensor.Voltage, unit: sensor.Volts, lun: 1, number: 9, sensorType: 0x02, eventType: 0x01,
				analog: true, format: formatTwos, linear: 0x0a, m: -3, b: 300, k1: -2, k2: 5,
			},
		},
		{
			name: "full threshold without analog reading",
			rec:  sdrRec{id: 1, num: 9, stype: 0x01, units1: 0xc0, base: 1, m: 1, name: "T"}.bytes(),
			want: &sensorDesc{name: "T", typ: sensor.Temperature, unit: sensor.Celsius, number: 9, sensorType: 0x01, eventType: 0x01},
		},
		{
			name: "full discrete with format 0",
			rec:  sdrRec{id: 1, num: 9, stype: 0x08, etype: 0x6f, m: 1, name: "PS1 Status"}.bytes(),
			want: &sensorDesc{name: "PS1 Status", typ: sensor.Other, unit: sensor.UnitNone, number: 9, sensorType: 0x08, eventType: 0x6f},
		},
		{
			name: "compact threshold",
			rec:  sdrRec{id: 1, compact: true, num: 3, stype: 0x01, etype: 0x01, base: 1, name: "T"}.bytes(),
			want: &sensorDesc{name: "T", typ: sensor.Temperature, unit: sensor.Celsius, number: 3, sensorType: 0x01, eventType: 0x01},
		},
		{
			name: "no name",
			rec:  sdrRec{id: 1, compact: true, num: 0x0b, stype: 0x07}.bytes(),
			want: &sensorDesc{name: "sensor 0x0b", typ: sensor.Other, unit: sensor.UnitNone, number: 0x0b, sensorType: 0x07, eventType: 0x6f},
		},
		{name: "other owner", rec: sdrRec{id: 1, owner: 0x2c, stype: 0x01, name: "ME"}.bytes()},
		{name: "full too short", rec: sdrRec{id: 1, stype: 0x01, name: "T"}.bytes()[:fullMinLen-1]},
		{name: "compact too short", rec: sdrRec{id: 1, compact: true, stype: 0x01, name: "T"}.bytes()[:compactMinLen-1]},
		{name: "header only", rec: []byte{1, 0, 0x51, 0x01, 0x3b}},
		{name: "short header", rec: []byte{1, 0, 0x51, 0x01}},
		{name: "event-only", rec: []byte{1, 0, 0x51, 0x03, 0x0c, 0x20, 0, 9, 7, 1, 0x10, 0x6f, 1, 0, 0, 0, 0xc0}},
		{name: "mc locator", rec: []byte{1, 0, 0x51, 0x12, 0x0b, 0x20, 0, 0, 0xbf, 0, 0, 0, 0x2e, 1, 0, 0xc0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := decodeRecord(tt.rec)
			switch {
			case tt.want == nil && ok:
				t.Errorf("decodeRecord = %+v, want skipped", got)
			case tt.want != nil && !ok:
				t.Error("decodeRecord skipped the record")
			case tt.want != nil && got != *tt.want:
				t.Errorf("decodeRecord =\n%+v\nwant\n%+v", got, *tt.want)
			}
		})
	}
}

func TestSigned(t *testing.T) {
	tests := []struct{ v, bits, want int }{
		{0x000, 10, 0}, {0x001, 10, 1}, {0x1ff, 10, 511}, {0x200, 10, -512}, {0x3fe, 10, -2}, {0x3ff, 10, -1},
		{0x0, 4, 0}, {0x7, 4, 7}, {0x8, 4, -8}, {0xf, 4, -1},
	}
	for _, tt := range tests {
		if got := signed(tt.v, tt.bits); got != tt.want {
			t.Errorf("signed(%#x, %d) = %d, want %d", tt.v, tt.bits, got, tt.want)
		}
	}
}

func TestIDString(t *testing.T) {
	tests := []struct {
		name    string
		typeLen byte
		b       []byte
		want    string
	}{
		{"8-bit", 0xc4, []byte("CPU1"), "CPU1"},
		{"8-bit, length shorter than the bytes", 0xc3, []byte("CPU1"), "CPU"},
		{"8-bit, length longer than the bytes", 0xd0, []byte("FAN1"), "FAN1"},
		{"8-bit, NUL padding", 0xc8, []byte("FAN1\x00\x00\x00\x00"), "FAN1"},
		{"8-bit, bytes after NUL", 0xc8, []byte("FAN1\x00xyz"), "FAN1"},
		{"8-bit, space padding", 0xc8, []byte("FAN1    "), "FAN1"},
		{"8-bit, Latin-1", 0xc5, []byte("Temp\xb0"), "Temp°"},
		{"8-bit, UTF-8", 0xc6, []byte("Temp°"), "Temp°"},
		{"Unicode as bytes", 0x04, []byte("PS 1"), "PS 1"},
		{"6-bit packed", 0x83, []byte{0x23, 0x5c, 0x47}, "CPU1"},
		{"6-bit packed with space", 0x83, []byte{0x66, 0xe8, 0x02}, "FAN"},
		{"6-bit packed, 2 bytes", 0x82, []byte{0x23, 0x5c}, "CP"},
		{"BCD plus", 0x43, []byte{0x12, 0xab, 0xcd}, "12 -.:"},
		{"BCD plus, all", 0x42, []byte{0x3c, 0xef}, "3.,_"},
		{"empty", 0xc0, []byte("abc"), ""},
		{"no bytes", 0xc4, nil, ""},
	}
	for _, tt := range tests {
		if got := idString(tt.typeLen, tt.b); got != tt.want {
			t.Errorf("%s: idString(%#x, %q) = %q, want %q", tt.name, tt.typeLen, tt.b, got, tt.want)
		}
	}
}

func TestSensorTypeAndUnit(t *testing.T) {
	tests := []struct {
		stype, units1, base byte
		wantType            sensor.Type
		wantUnit            sensor.Unit
	}{
		{0x01, 0x00, 1, sensor.Temperature, sensor.Celsius},
		{0x01, 0x00, 2, sensor.Temperature, sensor.UnitNone}, // Fahrenheit.
		{0x02, 0x80, 4, sensor.Voltage, sensor.Volts},
		{0x03, 0x00, 5, sensor.Current, sensor.Amperes},
		{0x03, 0x00, 6, sensor.Power, sensor.Watts}, // Current type with the unit watts.
		{0x04, 0x00, 18, sensor.Fan, sensor.RPM},
		{0x04, 0x01, 0, sensor.Fan, sensor.Percent},
		{0x04, 0x01, 18, sensor.Fan, sensor.Percent},
		{0x0b, 0x00, 6, sensor.Power, sensor.Watts},
		{0x08, 0x00, 6, sensor.Power, sensor.Watts},
		{0x08, 0x00, 0, sensor.Other, sensor.UnitNone},
		{0x07, 0x00, 0, sensor.Other, sensor.UnitNone},
		{0x0b, 0x00, 4, sensor.Other, sensor.Volts},
	}
	for _, tt := range tests {
		gotType, gotUnit := sensorTypeOf(tt.stype, tt.base), unitOf(tt.units1, tt.base)
		if gotType != tt.wantType || gotUnit != tt.wantUnit {
			t.Errorf("type %#x, units %#x %d: %s %s, want %s %s", tt.stype, tt.units1, tt.base, gotType, gotUnit, tt.wantType, tt.wantUnit)
		}
	}
}
