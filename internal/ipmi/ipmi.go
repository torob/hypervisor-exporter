// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

// Package ipmi reads the sensors of the BMC through /dev/ipmi0.
//
// The Reader keeps the Sensor Data Repository (SDR) of the BMC in memory as
// decoded sensor descriptors. Each read gets the SDR addition and erase
// timestamps and the record count, and reads the SDR again only when one of
// them changed. If the BMC
// gives no SDR timestamps, it also reads the SDR again every sdrRefresh. Then
// it reads each sensor, the DCMI power and the SEL entry count.
package ipmi

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/torob/hypervisor-exporter/internal/metric"
	"github.com/torob/hypervisor-exporter/internal/sensor"
)

// Request is one IPMI request to the BMC.
type Request struct {
	NetFn byte // The network function of the request (an even number).
	LUN   byte // The logical unit number of the responder (0 to 3).
	Cmd   byte
	Data  []byte
}

// Transport sends IPMI requests to the BMC. OpenDevice gives the Transport
// for /dev/ipmi0.
type Transport interface {
	// Do sends req and waits for the response. It returns the completion
	// code and the response data after the completion code. An error means
	// that there is no response: a transport error or a timeout. Do must
	// return when ctx ends.
	Do(ctx context.Context, req Request) (cc byte, data []byte, err error)
	// Close releases the transport.
	Close() error
}

// Network functions, commands and completion codes.
const (
	netFnSensor  = 0x04
	netFnStorage = 0x0a
	netFnGroup   = 0x2c

	cmdGetSensorReading     = 0x2d
	cmdGetSDRRepositoryInfo = 0x20
	cmdReserveSDRRepository = 0x22
	cmdGetSDR               = 0x23
	cmdGetSELInfo           = 0x40
	cmdDCMIGetPowerReading  = 0x02

	ccBusy                = 0xc0
	ccReservationCanceled = 0xc5
	ccCannotReturn        = 0xca
	ccUnspecified         = 0xff
)

const (
	// busyRetries is the number of times a command is sent again after
	// completion code 0xC0 (node busy).
	busyRetries = 3
	// busyDelay is the wait before a command is sent again after 0xC0.
	busyDelay = 100 * time.Millisecond
	// sdrRefresh is the time after which the SDR is read again if the BMC
	// gives no SDR timestamps.
	sdrRefresh = 10 * time.Minute
)

// Options configures a Reader.
type Options struct {
	// Host is the value of the host label.
	Host string
	// Roles gives the role label of the sensors. Nil gives no role labels.
	Roles *sensor.Roles
	// Open opens the transport. Nil opens DevicePath with OpenDevice.
	Open func() (Transport, error)
	// Logger gets the logs of the reader. Nil discards them.
	Logger *slog.Logger
}

// Reader is the ipmi reader of "proxmox run". It implements loop.Reader.
// Do not copy a Reader.
type Reader struct {
	host  string
	roles *sensor.Roles
	open  func() (Transport, error)
	log   *slog.Logger
	// sleep waits for d or until ctx ends. Tests replace it.
	sleep func(ctx context.Context, d time.Duration) error
	// now returns the current time. Tests replace it.
	now func() time.Time

	mu        sync.Mutex
	transport Transport // Nil until the next read opens it.
	sdrValid  bool
	sdrInfo   repoInfo  // The SDR repository info of sensors.
	sdrReadAt time.Time // The time of the SDR read of sensors.
	sensors   []sensorDesc
}

// repoInfo is the part of the Get SDR Repository Info response that shows a
// change of the SDR.
type repoInfo struct {
	count  uint16 // The record count.
	added  uint32 // The most recent addition timestamp.
	erased uint32 // The most recent erase timestamp.
}

// noTime reports whether the BMC gives no SDR timestamps: both timestamps
// are 0 or 0xFFFFFFFF.
func (i repoInfo) noTime() bool {
	unset := func(t uint32) bool { return t == 0 || t == 0xffffffff }
	return unset(i.added) && unset(i.erased)
}

// New returns a Reader. It opens the transport at the first read.
func New(opt Options) *Reader {
	r := &Reader{
		host:  opt.Host,
		roles: opt.Roles,
		open:  opt.Open,
		log:   opt.Logger,
		sleep: sleep,
		now:   time.Now,
	}
	if r.open == nil {
		r.open = func() (Transport, error) { return OpenDevice(DevicePath) }
	}
	if r.log == nil {
		r.log = slog.New(slog.DiscardHandler)
	}
	return r
}

// Read reads all sensors, the DCMI power and the SEL entry count. If the
// transport does not open, Read fails, and the next Read tries again. A
// transport error or a timeout fails the whole read.
func (r *Reader) Read(ctx context.Context) ([]metric.Sample, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.transport == nil {
		t, err := r.open()
		if err == nil && t == nil {
			err = errors.New("no transport")
		}
		if err != nil {
			return nil, fmt.Errorf("open ipmi device: %w", err)
		}
		r.transport = t
	}
	samples, err := r.read(ctx)
	if err != nil {
		// Keep the device open after a timeout: the next command drops a
		// late response. After another error, for example when the driver
		// was removed, the next read opens the device again.
		if !isTimeout(err) && ctx.Err() == nil {
			_ = r.closeTransport()
		}
		return nil, err
	}
	return samples, nil
}

// Close closes the transport. A later Read opens it again.
func (r *Reader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closeTransport()
}

func (r *Reader) closeTransport() error {
	if r.transport == nil {
		return nil
	}
	err := r.transport.Close()
	r.transport = nil
	return err
}

func (r *Reader) read(ctx context.Context) ([]metric.Sample, error) {
	info, err := r.repositoryInfo(ctx)
	if err != nil {
		return nil, err
	}
	now := r.now()
	// Compare each timestamp: if one of them is always 0xFFFFFFFF, the
	// later of the two never changes.
	changed := !r.sdrValid || info != r.sdrInfo
	if changed || (info.noTime() && now.Sub(r.sdrReadAt) >= sdrRefresh) {
		var (
			sensors []sensorDesc
			records int
		)
		if info.count > 0 {
			if sensors, records, err = r.readSDR(ctx); err != nil {
				return nil, err
			}
		}
		r.sensors, r.sdrInfo, r.sdrReadAt, r.sdrValid = sensors, info, now, true
		// The read every sdrRefresh is not a change, so it logs at debug.
		level := slog.LevelInfo
		if !changed {
			level = slog.LevelDebug
		}
		r.log.Log(ctx, level, "read the ipmi sdr", "records", records, "sensors", len(sensors))
	}

	samples := make([]metric.Sample, 0, 2*len(r.sensors)+2)
	for i := range r.sensors {
		s := &r.sensors[i]
		cc, data, err := r.do(ctx, Request{NetFn: netFnSensor, LUN: s.lun, Cmd: cmdGetSensorReading, Data: []byte{s.number}})
		if err != nil {
			return nil, err
		}
		samples = s.appendSamples(samples, r.host, cc, data)
	}

	// A completion code that is not 0 only omits the series.
	cc, data, err := r.do(ctx, Request{NetFn: netFnGroup, Cmd: cmdDCMIGetPowerReading, Data: []byte{0xdc, 0x01, 0x00, 0x00}})
	if err != nil {
		return nil, err
	}
	// Bytes after the completion code: 0 group extension (DCh), 1-2 the
	// current power, ..., 17 the state (bit 6: power measurement active).
	if cc == 0 && len(data) >= 18 && data[17]&0x40 != 0 {
		samples = append(samples, metric.HostPowerWatts.New(float64(binary.LittleEndian.Uint16(data[1:3])), r.host))
	} else {
		r.log.Debug("no dcmi power reading", "cc", cc, "bytes", len(data))
	}

	cc, data, err = r.do(ctx, Request{NetFn: netFnStorage, Cmd: cmdGetSELInfo})
	if err != nil {
		return nil, err
	}
	// Bytes after the completion code: 0 SEL version, 1-2 the entry count.
	if cc == 0 && len(data) >= 3 {
		samples = append(samples, metric.HostSELEntries.New(float64(binary.LittleEndian.Uint16(data[1:3])), r.host))
	} else {
		r.log.Debug("no sel info", "cc", cc, "bytes", len(data))
	}
	return samples, nil
}

// repositoryInfo sends Get SDR Repository Info and returns the record count
// and the timestamps.
func (r *Reader) repositoryInfo(ctx context.Context) (repoInfo, error) {
	cc, data, err := r.do(ctx, Request{NetFn: netFnStorage, Cmd: cmdGetSDRRepositoryInfo})
	switch {
	case err != nil:
		return repoInfo{}, err
	case cc != 0:
		return repoInfo{}, fmt.Errorf("get sdr repository info: completion code %#02x", cc)
	case len(data) < 13:
		return repoInfo{}, fmt.Errorf("get sdr repository info: response has %d bytes, want 13", len(data))
	}
	// Bytes after the completion code: 0 version, 1-2 record count, 3-4
	// free space, 5-8 addition timestamp, 9-12 erase timestamp.
	return repoInfo{
		count:  binary.LittleEndian.Uint16(data[1:3]),
		added:  binary.LittleEndian.Uint32(data[5:9]),
		erased: binary.LittleEndian.Uint32(data[9:13]),
	}, nil
}

// do sends req. After completion code 0xC0 (node busy), it sends req again,
// up to busyRetries times, busyDelay apart. Then it returns 0xC0.
func (r *Reader) do(ctx context.Context, req Request) (byte, []byte, error) {
	for i := 0; ; i++ {
		cc, data, err := r.transport.Do(ctx, req)
		if err != nil {
			return 0, nil, fmt.Errorf("ipmi netfn %#02x cmd %#02x: %w", req.NetFn, req.Cmd, err)
		}
		if cc != ccBusy || i == busyRetries {
			return cc, data, nil
		}
		if err := r.sleep(ctx, busyDelay); err != nil {
			return 0, nil, fmt.Errorf("ipmi netfn %#02x cmd %#02x: %w", req.NetFn, req.Cmd, err)
		}
	}
}

func isTimeout(err error) bool {
	return errors.Is(err, errTimeout) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// sleep waits for d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
