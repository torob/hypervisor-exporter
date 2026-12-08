// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package ipmi

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/torob/hypervisor-exporter/internal/sensor"
)

const (
	recordFull    = 0x01
	recordCompact = 0x02

	headerLen     = 5
	fullMinLen    = 48 // The record without the ID string bytes.
	fullMaxLen    = 64
	compactMinLen = 32
	compactMaxLen = 48
	fullIDAt      = 47 // The index of the ID string type/length byte.
	compactIDAt   = 31

	bmcOwner   = 0x20
	lastRecord = 0xffff

	firstChunk = 32
	lastChunk  = 8
	// maxReserve is the number of times one record is read again after
	// completion code 0xC5 (reservation canceled).
	maxReserve = 8
)

// errCanceled means that the BMC canceled the SDR reservation.
var errCanceled = errors.New("sdr reservation canceled")

// sdrScan reads all SDR records.
type sdrScan struct {
	r     *Reader
	res   [2]byte // The reservation ID, LS byte first.
	chunk int     // The number of bytes for each body request.
}

// readSDR reads the SDR from the first record and returns the sensor
// descriptors in SDR order, and the number of records.
func (r *Reader) readSDR(ctx context.Context) ([]sensorDesc, int, error) {
	s := &sdrScan{r: r, chunk: firstChunk}
	if err := s.reserve(ctx); err != nil {
		return nil, 0, err
	}
	var (
		sensors []sensorDesc
		names   sensor.Names
		records int
		seen    = make(map[uint16]bool)
	)
	for id := uint16(0); ; {
		rec, next, err := s.record(ctx, id)
		if err != nil {
			return nil, 0, err
		}
		records++
		own := binary.LittleEndian.Uint16(rec)
		seen[id], seen[own] = true, true
		if d, ok := decodeRecord(rec); ok {
			d.name = names.Unique(d.name)
			d.role = r.roles.Role(d.name, d.typ)
			sensors = append(sensors, d)
		}
		switch {
		case next == lastRecord:
			return sensors, records, nil
		case next == id || next == own:
			return nil, 0, fmt.Errorf("sdr record %#04x points to itself", own)
		case seen[next]:
			return nil, 0, fmt.Errorf("sdr record %#04x points back to record %#04x", own, next)
		}
		id = next
	}
}

func (s *sdrScan) reserve(ctx context.Context) error {
	cc, data, err := s.r.do(ctx, Request{NetFn: netFnStorage, Cmd: cmdReserveSDRRepository})
	switch {
	case err != nil:
		return err
	case cc != 0:
		return fmt.Errorf("reserve sdr repository: completion code %#02x", cc)
	case len(data) < 2:
		return fmt.Errorf("reserve sdr repository: response has %d bytes, want 2", len(data))
	}
	copy(s.res[:], data)
	return nil
}

// record reads the record id. It returns the record bytes and the ID of the
// next record. After completion code 0xC5, it reserves again and reads the
// record again from the start, at most maxReserve times.
func (s *sdrScan) record(ctx context.Context, id uint16) ([]byte, uint16, error) {
	for n := 0; ; n++ {
		rec, next, err := s.tryRecord(ctx, id)
		if !errors.Is(err, errCanceled) {
			return rec, next, err
		}
		if n == maxReserve {
			return nil, 0, fmt.Errorf("get sdr record %#04x: reservation canceled %d times", id, n+1)
		}
		if err := s.reserve(ctx); err != nil {
			return nil, 0, err
		}
	}
}

// tryRecord reads the header of the record id, then the body of Full and
// Compact records. The body of other records is not necessary.
func (s *sdrScan) tryRecord(ctx context.Context, id uint16) ([]byte, uint16, error) {
	cc, next, hdr, err := s.get(ctx, id, 0, headerLen)
	switch {
	case err != nil:
		return nil, 0, err
	case cc == ccReservationCanceled:
		return nil, 0, errCanceled
	case cc != 0:
		return nil, 0, fmt.Errorf("get sdr record %#04x header: completion code %#02x", id, cc)
	case len(hdr) < headerLen:
		return nil, 0, fmt.Errorf("get sdr record %#04x header: %d bytes, want %d", id, len(hdr), headerLen)
	}
	size := headerLen + int(hdr[4])
	switch hdr[3] {
	case recordFull:
		size = min(size, fullMaxLen)
	case recordCompact:
		size = min(size, compactMaxLen)
	default:
		return hdr[:headerLen:headerLen], next, nil
	}
	rec := make([]byte, size)
	copy(rec, hdr[:headerLen])
	for off := headerLen; off < size; {
		n := min(s.chunk, size-off)
		cc, _, b, err := s.get(ctx, id, off, n)
		switch {
		case err != nil:
			return nil, 0, err
		case cc == 0:
		case cc == ccReservationCanceled:
			return nil, 0, errCanceled
		case (cc == ccCannotReturn || cc == ccUnspecified) && s.chunk > lastChunk:
			// Use smaller chunks for the rest of this SDR read.
			s.chunk /= 2
			continue
		default:
			return nil, 0, fmt.Errorf("get sdr record %#04x, %d bytes at offset %d: completion code %#02x", id, n, off, cc)
		}
		if len(b) == 0 {
			return nil, 0, fmt.Errorf("get sdr record %#04x, %d bytes at offset %d: no data", id, n, off)
		}
		off += copy(rec[off:off+n], b)
	}
	return rec, next, nil
}

// get sends Get SDR for n bytes at offset off of the record id. If the
// completion code is 0, it returns the next record ID and the bytes.
func (s *sdrScan) get(ctx context.Context, id uint16, off, n int) (cc byte, next uint16, b []byte, err error) {
	req := Request{NetFn: netFnStorage, Cmd: cmdGetSDR, Data: []byte{
		s.res[0], s.res[1], byte(id), byte(id >> 8), byte(off), byte(n),
	}}
	cc, data, err := s.r.do(ctx, req)
	if err != nil || cc != 0 {
		return cc, 0, nil, err
	}
	if len(data) < 2 {
		return 0, 0, nil, fmt.Errorf("get sdr record %#04x: response has %d bytes", id, len(data))
	}
	return 0, binary.LittleEndian.Uint16(data), data[2:], nil
}

// decodeRecord returns the sensor descriptor of a Full or Compact record
// of the BMC (owner 0x20). ok is false for other records.
func decodeRecord(rec []byte) (d sensorDesc, ok bool) {
	if len(rec) < headerLen {
		return d, false
	}
	idAt := 0
	switch rec[3] {
	case recordFull:
		if len(rec) < fullMinLen {
			return d, false
		}
		idAt = fullIDAt
	case recordCompact:
		if len(rec) < compactMinLen {
			return d, false
		}
		idAt = compactIDAt
	default:
		return d, false
	}
	if rec[5] != bmcOwner {
		return d, false
	}
	units1, base := rec[20], rec[21]
	d = sensorDesc{
		lun:        rec[6] & 3,
		number:     rec[7],
		sensorType: rec[12],
		eventType:  rec[13],
		typ:        sensorTypeOf(rec[12], base),
		unit:       unitOf(units1, base),
	}
	d.name = idString(rec[idAt], rec[idAt+1:])
	if d.name == "" {
		d.name = fmt.Sprintf("sensor 0x%02x", d.number)
	}
	// Only a threshold sensor in a Full record with an analog data format
	// has a value.
	if rec[3] == recordFull && d.eventType == eventThreshold && units1>>6 != formatNone {
		d.analog = true
		d.format = units1 >> 6
		d.linear = rec[23] & 0x7f
		d.m = signed(int(rec[24])|int(rec[25]>>6)<<8, 10)
		d.b = signed(int(rec[26])|int(rec[27]>>6)<<8, 10)
		d.k1 = signed(int(rec[29]&0x0f), 4)
		d.k2 = signed(int(rec[29]>>4), 4)
	}
	return d, true
}

// signed returns the n-bit two's complement value v.
func signed(v, n int) int {
	if v&(1<<(n-1)) != 0 {
		return v - 1<<n
	}
	return v
}

// sensorTypeOf returns the sensor_type label. The unit watts gives power
// for each sensor type.
func sensorTypeOf(ipmiType, baseUnit byte) sensor.Type {
	if baseUnit == 6 {
		return sensor.Power
	}
	switch ipmiType {
	case 0x01:
		return sensor.Temperature
	case 0x02:
		return sensor.Voltage
	case 0x03:
		return sensor.Current
	case 0x04:
		return sensor.Fan
	}
	return sensor.Other
}

// unitOf returns the unit label from the sensor units 1 and 2 bytes.
func unitOf(units1, baseUnit byte) sensor.Unit {
	if units1&1 != 0 {
		return sensor.Percent
	}
	switch baseUnit {
	case 1:
		return sensor.Celsius
	case 4:
		return sensor.Volts
	case 5:
		return sensor.Amperes
	case 6:
		return sensor.Watts
	case 18:
		return sensor.RPM
	}
	return sensor.UnitNone
}

// idString decodes the sensor name. typeLen is the ID string type/length
// byte, b the bytes after it.
func idString(typeLen byte, b []byte) string {
	b = b[:min(int(typeLen&0x1f), len(b))]
	var s string
	switch typeLen >> 6 {
	case 0b10:
		s = sixBitASCII(b)
	case 0b01:
		s = bcdPlus(b)
	default:
		// Unicode and 8-bit ASCII + Latin-1: the bytes as they are, up to
		// the first NUL. Bytes that are not UTF-8 are Latin-1, so that the
		// label is valid UTF-8.
		if i := bytes.IndexByte(b, 0); i >= 0 {
			b = b[:i]
		}
		if utf8.Valid(b) {
			s = string(b)
		} else {
			r := make([]rune, len(b))
			for i, c := range b {
				r[i] = rune(c)
			}
			s = string(r)
		}
	}
	return strings.TrimRight(s, " ")
}

// sixBitASCII decodes 6-bit packed ASCII: 4 characters in 3 bytes, the first
// character in the low bits of the first byte.
func sixBitASCII(b []byte) string {
	out := make([]byte, 0, len(b)*4/3)
	var acc, bits uint
	for _, c := range b {
		acc |= uint(c) << bits
		bits += 8
		for bits >= 6 {
			out = append(out, byte(acc&0x3f)+' ')
			acc >>= 6
			bits -= 6
		}
	}
	return string(out)
}

// bcdPlus decodes BCD plus: 2 characters in each byte, high nibble first.
func bcdPlus(b []byte) string {
	const chars = "0123456789 -.:,_"
	out := make([]byte, 0, 2*len(b))
	for _, c := range b {
		out = append(out, chars[c>>4], chars[c&0x0f])
	}
	return string(out)
}
