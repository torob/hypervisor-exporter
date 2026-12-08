// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package ipmi

import (
	"math"

	"github.com/torob/hypervisor-exporter/internal/health"
	"github.com/torob/hypervisor-exporter/internal/metric"
	"github.com/torob/hypervisor-exporter/internal/sensor"
)

// Event/reading type codes and analog data formats.
const (
	eventThreshold      = 0x01
	eventSeverity       = 0x07
	eventRedundancy     = 0x0b
	eventSensorSpecific = 0x6f

	formatUnsigned = 0
	formatOnes     = 1
	formatTwos     = 2
	formatNone     = 3
)

// sensorDesc is one sensor from a Full or Compact SDR record.
type sensorDesc struct {
	name string // With the " #2" suffix.
	typ  sensor.Type
	unit sensor.Unit
	role string

	lun, number           byte
	sensorType, eventType byte

	// analog is true if the sensor has a value: a threshold sensor in a
	// Full record with an analog data format. The fields after it are the
	// conversion factors.
	analog bool
	format byte
	linear byte
	m, b   int // Signed 10-bit.
	k1, k2 int // Signed 4-bit: the B and the result exponents.
}

// appendSamples appends the samples of one Get Sensor Reading response:
// the completion code cc and the data after it.
func (d *sensorDesc) appendSamples(out []metric.Sample, host string, cc byte, data []byte) []metric.Sample {
	// Data: 0 reading, 1 flags (bit 6: scanning enabled, bit 5: reading
	// unavailable), 2 threshold or state bits 0-7, 3 state bits 8-14.
	if cc != 0 || len(data) < 2 || data[1]&0x40 == 0 || data[1]&0x20 != 0 {
		return append(out, metric.HostSensorHealth.New(float64(health.Unknown),
			host, d.name, string(d.typ), d.role, health.StateNoReading))
	}
	var states uint16
	if len(data) > 2 {
		states = uint16(data[2])
	}
	if len(data) > 3 {
		states |= uint16(data[3]&0x7f) << 8
	}
	if d.analog {
		if v, ok := d.value(data[0]); ok {
			out = append(out, metric.HostSensorValue.New(v, host, d.name, string(d.typ), string(d.unit), d.role))
		}
	}
	h := d.health(states)
	return append(out, metric.HostSensorHealth.New(float64(h), host, d.name, string(d.typ), d.role, stateText[h]))
}

var stateText = [...]string{
	health.OK:       health.StateNominal,
	health.Warning:  health.StateWarning,
	health.Critical: health.StateCritical,
	health.Unknown:  health.StateNoReading,
}

// Exact powers of ten. Each is exact in float64.
var (
	pow10  = [...]float64{1, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8, 1e9, 1e10, 1e11, 1e12, 1e13, 1e14, 1e15, 1e16}
	ipow10 = [...]int64{1, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8}
)

// value converts the raw reading x: L((M*x + B*10^K1) * 10^K2). ok is false
// if the result is not a finite number.
func (d *sensorDesc) value(raw byte) (v float64, ok bool) {
	var x int64
	switch d.format {
	case formatUnsigned:
		x = int64(raw)
	case formatOnes:
		x = int64(raw)
		if raw&0x80 != 0 {
			x = -int64(^raw)
		}
	case formatTwos:
		x = int64(int8(raw))
	default:
		return 0, false
	}
	// Compute an integer n and an exponent e with value = n * 10^e, then
	// do one multiplication or division. So the result is the decimal
	// value, correctly rounded.
	m, b := int64(d.m), int64(d.b)
	var n int64
	e := d.k2
	if d.k1 >= 0 {
		n = m*x + b*ipow10[d.k1]
	} else {
		n = m*x*ipow10[-d.k1] + b
		e += d.k1
	}
	v = float64(n)
	if e >= 0 {
		v *= pow10[e]
	} else {
		v /= pow10[-e]
	}
	v = linearize(d.linear, v)
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// linearize applies the linearization function of the SDR. Unknown codes
// (also the non-linear OEM codes 0x70-0x7F) are linear.
func linearize(code byte, v float64) float64 {
	switch code {
	case 0x01:
		return math.Log(v)
	case 0x02:
		return math.Log10(v)
	case 0x03:
		return math.Log2(v)
	case 0x04:
		return math.Exp(v)
	case 0x05:
		return math.Pow(10, v)
	case 0x06:
		return math.Exp2(v)
	case 0x07:
		return 1 / v
	case 0x08:
		return v * v
	case 0x09:
		return v * v * v
	case 0x0a:
		return math.Sqrt(v)
	case 0x0b:
		return math.Cbrt(v)
	}
	return v
}

// health returns the health value from the state bits of a reading.
func (d *sensorDesc) health(states uint16) health.Value {
	if d.eventType == eventThreshold {
		return thresholdHealth(states)
	}
	return discreteHealth(d.sensorType, d.eventType, states)
}

// thresholdHealth: at or past a critical or non-recoverable threshold
// (bits 1, 2, 4, 5) is critical; past a non-critical threshold (bits 0, 3)
// is a warning.
func thresholdHealth(states uint16) health.Value {
	switch {
	case states&(1<<1|1<<2|1<<4|1<<5) != 0:
		return health.Critical
	case states&(1<<0|1<<3) != 0:
		return health.Warning
	}
	return health.OK
}

// discreteHealth applies the rules for discrete sensors. The rules for a
// sensor type use the sensor-specific offsets, so they apply only with the
// event/reading type 0x6F. The severity (0x07) and redundancy (0x0B) rules
// apply to all sensor types.
func discreteHealth(sensorType, eventType byte, states uint16) health.Value {
	var critical, warning uint16
	switch {
	case eventType == eventSeverity:
		critical, warning = 1<<2|1<<3|1<<5|1<<6, 1<<1|1<<4
	case eventType == eventRedundancy:
		// 1 redundancy lost, 5 non-redundant with insufficient resources;
		// 2, 6 degraded, 3, 4, 7 non-redundant with sufficient resources.
		critical, warning = 1<<1|1<<5, 1<<2|1<<3|1<<4|1<<6|1<<7
	case eventType != eventSensorSpecific:
	case sensorType == 0x08: // Power Supply.
		critical, warning = 1<<1|1<<3|1<<4, 1<<2|1<<5|1<<6
	case sensorType == 0x0d: // Drive Slot.
		critical, warning = 1<<1|1<<5|1<<6, 1<<2|1<<7
	case sensorType == 0x07: // Processor.
		critical = 1<<0 | 1<<1
	case sensorType == 0x0c: // Memory.
		critical, warning = 1<<1, 1<<0|1<<5
	}
	switch {
	case states&critical != 0:
		return health.Critical
	case states&warning != 0:
		return health.Warning
	}
	return health.OK
}
