// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package ipmi

import (
	"math"
	"testing"

	"github.com/torob/hypervisor-exporter/internal/health"
	"github.com/torob/hypervisor-exporter/internal/sensor"
)

func TestValue(t *testing.T) {
	tests := []struct {
		name   string
		format byte
		lin    byte
		m, b   int
		k1, k2 int
		raw    byte
		want   float64
		noVal  bool
	}{
		// Analog data formats.
		{name: "unsigned 0", m: 1, raw: 0x00, want: 0},
		{name: "unsigned 0x7f", m: 1, raw: 0x7f, want: 127},
		{name: "unsigned 0x80", m: 1, raw: 0x80, want: 128},
		{name: "unsigned 0xff", m: 1, raw: 0xff, want: 255},
		{name: "ones 0x00", format: formatOnes, m: 1, raw: 0x00, want: 0},
		{name: "ones 0x7f", format: formatOnes, m: 1, raw: 0x7f, want: 127},
		{name: "ones 0x80", format: formatOnes, m: 1, raw: 0x80, want: -127},
		{name: "ones 0xfe", format: formatOnes, m: 1, raw: 0xfe, want: -1},
		{name: "ones 0xff (negative zero)", format: formatOnes, m: 1, raw: 0xff, want: 0},
		{name: "twos 0x7f", format: formatTwos, m: 1, raw: 0x7f, want: 127},
		{name: "twos 0x80", format: formatTwos, m: 1, raw: 0x80, want: -128},
		{name: "twos 0xff", format: formatTwos, m: 1, raw: 0xff, want: -1},
		{name: "twos 0xfb", format: formatTwos, m: 2, raw: 0xfb, want: -10},
		{name: "no analog value", format: formatNone, m: 1, raw: 0x10, noVal: true},

		// M and B signs.
		{name: "M negative", m: -1, raw: 10, want: -10},
		{name: "M minimum", m: -512, raw: 1, want: -512},
		{name: "M maximum", m: 511, raw: 2, want: 1022},
		{name: "M zero", m: 0, b: 7, raw: 200, want: 7},
		{name: "B negative", m: 1, b: -5, raw: 10, want: 5},
		{name: "B minimum", m: 1, b: -512, raw: 0, want: -512},
		{name: "B maximum", m: 1, b: 511, raw: 1, want: 512},
		{name: "M and B negative", format: formatTwos, m: -3, b: -100, raw: 0xf6, want: -70},

		// K1 (B exponent) and K2 (result exponent) signs.
		{name: "K1 positive", m: 1, b: 3, k1: 2, raw: 5, want: 305},
		{name: "K1 maximum", m: 1, b: 1, k1: 7, raw: 0, want: 1e7},
		{name: "K1 negative", m: 5, b: 500, k1: -1, k2: -3, raw: 156, want: 0.83},
		{name: "K1 minimum", m: 0, b: 1, k1: -8, raw: 0, want: 1e-8},
		{name: "K2 positive", m: 1, k2: 3, raw: 2, want: 2000},
		{name: "K2 maximum", m: 511, k2: 7, raw: 255, want: 1.30305e12},
		{name: "K2 negative is exact", m: 1, k2: -1, raw: 3, want: 0.3},
		{name: "K2 -2", m: 6, k2: -2, raw: 0xc8, want: 12},
		{name: "K2 -3", m: 27, k2: -3, raw: 0xba, want: 5.022},
		{name: "K2 minimum", m: 1, k2: -8, raw: 7, want: 7e-8},
		{name: "K1 and K2 minimum", m: 1, b: 1, k1: -8, k2: -8, raw: 1, want: 1.00000001e-8},
		{name: "K1 positive, K2 negative", m: 1, b: 1, k1: 1, k2: -1, raw: 5, want: 1.5},
		{name: "K1 negative, K2 positive", m: 1, b: 5, k1: -1, k2: 1, raw: 5, want: 55},

		// Linearization.
		{name: "linear", lin: 0x00, m: 1, raw: 20, want: 20},
		{name: "ln", lin: 0x01, m: 1, raw: 20, want: math.Log(20)},
		{name: "log10", lin: 0x02, m: 1, raw: 100, want: math.Log10(100)},
		{name: "log2", lin: 0x03, m: 1, raw: 8, want: 3},
		{name: "e", lin: 0x04, m: 1, raw: 2, want: math.Exp(2)},
		{name: "exp10", lin: 0x05, m: 1, raw: 2, want: 100},
		{name: "exp2", lin: 0x06, m: 1, raw: 5, want: 32},
		{name: "1/x", lin: 0x07, m: 1, raw: 4, want: 0.25},
		{name: "sqr", lin: 0x08, m: 1, raw: 3, want: 9},
		{name: "cube", lin: 0x09, m: 1, raw: 3, want: 27},
		{name: "sqrt", lin: 0x0a, m: 1, raw: 16, want: 4},
		{name: "cube root", lin: 0x0b, m: 1, raw: 27, want: 3},
		{name: "1/x after factors", lin: 0x07, m: 5, k2: -1, raw: 4, want: 0.5},
		{name: "reserved code is linear", lin: 0x0c, m: 1, raw: 20, want: 20},
		{name: "OEM code is linear", lin: 0x70, m: 1, raw: 20, want: 20},
		{name: "1/0", lin: 0x07, m: 1, raw: 0, noVal: true},
		{name: "ln(0)", lin: 0x01, m: 1, raw: 0, noVal: true},
		{name: "sqrt(-1)", lin: 0x0a, format: formatTwos, m: 1, raw: 0xff, noVal: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := sensorDesc{analog: true, format: tt.format, linear: tt.lin, m: tt.m, b: tt.b, k1: tt.k1, k2: tt.k2}
			got, ok := d.value(tt.raw)
			if ok == tt.noVal {
				t.Fatalf("value(%#x) ok = %v, want %v", tt.raw, ok, !tt.noVal)
			}
			if ok && got != tt.want {
				t.Errorf("value(%#x) = %v, want %v", tt.raw, got, tt.want)
			}
		})
	}
}

func TestThresholdHealth(t *testing.T) {
	tests := []struct {
		states uint16
		want   health.Value
	}{
		{0x00, health.OK},
		{1 << 0, health.Warning},  // Lower non-critical.
		{1 << 1, health.Critical}, // Lower critical.
		{1 << 2, health.Critical}, // Lower non-recoverable.
		{1 << 3, health.Warning},  // Upper non-critical.
		{1 << 4, health.Critical}, // Upper critical.
		{1 << 5, health.Critical}, // Upper non-recoverable.
		{1<<0 | 1<<1, health.Critical},
		{1<<3 | 1<<4, health.Critical},
		{1<<0 | 1<<3, health.Warning},
		{1<<6 | 1<<7, health.OK},
		{0x7f00, health.OK}, // Byte 5 is not used for thresholds.
	}
	for _, tt := range tests {
		if got := thresholdHealth(tt.states); got != tt.want {
			t.Errorf("thresholdHealth(%#x) = %d, want %d", tt.states, got, tt.want)
		}
	}
}

func TestDiscreteHealth(t *testing.T) {
	const specific, severity = eventSensorSpecific, eventSeverity
	tests := []struct {
		name         string
		stype, etype byte
		offsets      []int
		want         health.Value
	}{
		{"power supply presence", 0x08, specific, []int{0}, health.OK},
		{"power supply failure", 0x08, specific, []int{0, 1}, health.Critical},
		{"power supply predictive failure", 0x08, specific, []int{0, 2}, health.Warning},
		{"power supply input lost", 0x08, specific, []int{0, 3}, health.Critical},
		{"power supply input lost or out of range", 0x08, specific, []int{4}, health.Critical},
		{"power supply input out of range", 0x08, specific, []int{5}, health.Warning},
		{"power supply configuration error", 0x08, specific, []int{6}, health.Warning},
		{"power supply inactive", 0x08, specific, []int{7}, health.OK},
		{"power supply warning and critical", 0x08, specific, []int{2, 4}, health.Critical},
		{"drive presence", 0x0d, specific, []int{0}, health.OK},
		{"drive fault", 0x0d, specific, []int{1}, health.Critical},
		{"drive predictive failure", 0x0d, specific, []int{2}, health.Warning},
		{"drive hot spare", 0x0d, specific, []int{3}, health.OK},
		{"drive in critical array", 0x0d, specific, []int{5}, health.Critical},
		{"drive in failed array", 0x0d, specific, []int{6}, health.Critical},
		{"drive rebuild", 0x0d, specific, []int{7}, health.Warning},
		{"drive rebuild aborted", 0x0d, specific, []int{8}, health.OK},
		{"processor IERR", 0x07, specific, []int{0}, health.Critical},
		{"processor thermal trip", 0x07, specific, []int{1}, health.Critical},
		{"processor presence", 0x07, specific, []int{7}, health.OK},
		{"memory correctable ECC", 0x0c, specific, []int{0}, health.Warning},
		{"memory uncorrectable ECC", 0x0c, specific, []int{1}, health.Critical},
		{"memory ECC log limit", 0x0c, specific, []int{5}, health.Warning},
		{"memory presence", 0x0c, specific, []int{6}, health.OK},
		{"chassis intrusion", 0x05, specific, []int{0}, health.OK},
		{"severity OK", 0x10, severity, []int{0}, health.OK},
		{"severity non-critical", 0x10, severity, []int{1}, health.Warning},
		{"severity critical", 0x10, severity, []int{2}, health.Critical},
		{"severity non-recoverable", 0x10, severity, []int{3}, health.Critical},
		{"severity non-critical from more severe", 0x10, severity, []int{4}, health.Warning},
		{"severity critical from non-recoverable", 0x10, severity, []int{5}, health.Critical},
		{"severity non-recoverable 6", 0x10, severity, []int{6}, health.Critical},
		{"severity monitor", 0x10, severity, []int{7}, health.OK},
		{"severity on a power supply", 0x08, severity, []int{1}, health.Warning},
		// The sensor-type rules use sensor-specific offsets: a generic
		// event/reading type does not use them.
		{"processor with device present", 0x07, 0x08, []int{1}, health.OK},
		{"memory with device present", 0x0c, 0x08, []int{1}, health.OK},
		{"redundancy full", 0x08, 0x0b, []int{0}, health.OK},
		{"redundancy no bit", 0x04, 0x0b, nil, health.OK},
		{"redundancy lost", 0x08, 0x0b, []int{1}, health.Critical},
		{"redundancy degraded", 0x04, 0x0b, []int{2}, health.Warning},
		{"non-redundant sufficient from redundant", 0x08, 0x0b, []int{3}, health.Warning},
		{"non-redundant sufficient from insufficient", 0x08, 0x0b, []int{4}, health.Warning},
		{"non-redundant insufficient", 0x08, 0x0b, []int{5}, health.Critical},
		{"redundancy degraded from fully redundant", 0x10, 0x0b, []int{6}, health.Warning},
		{"redundancy degraded from non-redundant", 0x10, 0x0b, []int{7}, health.Warning},
		{"redundancy offset 8 is not used", 0x10, 0x0b, []int{8}, health.OK},
		{"redundancy warning and critical", 0x08, 0x0b, []int{2, 5}, health.Critical},
		{"redundancy full and degraded", 0x08, 0x0b, []int{0, 6}, health.Warning},
		{"OEM event type", 0x08, 0x70, []int{1}, health.OK},
		{"no state", 0x08, specific, nil, health.OK},
	}
	for _, tt := range tests {
		var states uint16
		for _, o := range tt.offsets {
			states |= 1 << o
		}
		if got := discreteHealth(tt.stype, tt.etype, states); got != tt.want {
			t.Errorf("%s: discreteHealth(%#x, %#x, %#x) = %d, want %d", tt.name, tt.stype, tt.etype, states, got, tt.want)
		}
	}
}

func TestAppendSamples(t *testing.T) {
	analog := sensorDesc{
		name: "Temp", typ: sensor.Temperature, unit: sensor.Celsius, role: "inlet",
		eventType: eventThreshold, analog: true, m: 1,
	}
	discrete := sensorDesc{name: "PS", typ: sensor.Other, unit: sensor.UnitNone, sensorType: 0x08, eventType: eventSensorSpecific}
	inf := analog
	inf.linear = 0x07 // 1/x of 0.

	const (
		value     = `sensor_value{sensor="Temp",sensor_type="temperature",unit="celsius",role="inlet"} 40`
		nominal   = `sensor_health{sensor="Temp",sensor_type="temperature",role="inlet",state="nominal"} 0`
		noReading = `sensor_health{sensor="Temp",sensor_type="temperature",role="inlet",state="no reading"} 3`
	)
	tests := []struct {
		name string
		d    sensorDesc
		cc   byte
		data []byte
		want []string
	}{
		{"reading", analog, 0, []byte{40, 0xc0, 0x00}, []string{value, nominal}},
		{"events disabled", analog, 0, []byte{40, 0x40, 0x00}, []string{value, nominal}},
		{"no state byte", analog, 0, []byte{40, 0xc0}, []string{value, nominal}},
		{"threshold warning", analog, 0, []byte{40, 0xc0, 0x08, 0x80}, []string{
			value, `sensor_health{sensor="Temp",sensor_type="temperature",role="inlet",state="warning"} 1`,
		}},
		{"completion code", analog, 0xcb, nil, []string{noReading}},
		{"completion code with data", analog, 0xd5, []byte{40, 0xc0, 0x00}, []string{noReading}},
		{"busy after retries", analog, ccBusy, nil, []string{noReading}},
		{"short response", analog, 0, []byte{40}, []string{noReading}},
		{"scanning disabled", analog, 0, []byte{40, 0x80, 0x00}, []string{noReading}},
		{"reading unavailable", analog, 0, []byte{40, 0xe0, 0x00}, []string{noReading}},
		{"value not finite", inf, 0, []byte{0, 0xc0, 0x00}, []string{nominal}},
		{"discrete", discrete, 0, []byte{0, 0xc0, 0x04, 0x00}, []string{
			`sensor_health{sensor="PS",sensor_type="other",role="",state="warning"} 1`,
		}},
		{"discrete state 8", sensorDesc{name: "Drive", typ: sensor.Other, sensorType: 0x0d, eventType: eventSensorSpecific},
			0, []byte{0, 0xc0, 0x01, 0x01}, []string{
				`sensor_health{sensor="Drive",sensor_type="other",role="",state="nominal"} 0`,
			}},
		{"discrete no reading", discrete, 0, []byte{0, 0xa0, 0x02}, []string{
			`sensor_health{sensor="PS",sensor_type="other",role="",state="no reading"} 3`,
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			samples := tt.d.appendSamples(nil, "pve01", tt.cc, tt.data)
			for _, s := range samples {
				if s.Labels[0] != "pve01" {
					t.Errorf("host label %q, want pve01", s.Labels[0])
				}
			}
			diffLines(t, formatAll(samples), tt.want)
		})
	}
}
