// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package devmapper

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// minDataSize is offsetof(struct dm_ioctl, data): the smallest data_size
// that the kernel accepts, and its data_size of a result without targets.
const minDataSize = 305

// fakeTarget is one target of a fake device.
type fakeTarget struct {
	typ, table, status string
}

// fakeCall is one ioctl request, as the fake kernel saw it.
type fakeCall struct {
	req      uint
	version  [3]uint32
	dataSize int
	bufLen   int
	flags    uint32
	name     string
}

// fakeKernel emulates the ioctls DM_VERSION and DM_TABLE_STATUS of
// drivers/md/dm-ioctl.c, also the DM_BUFFER_FULL_FLAG logic of
// retrieve_status.
type fakeKernel struct {
	// devices maps a device name to its targets. A device with no targets
	// has no active table.
	devices map[string][]fakeTarget
	// err, if not nil, is the result of each ioctl.
	err error
	// edit, if not nil, changes the result buffer after a good ioctl.
	edit   func(buf []byte)
	calls  []fakeCall
	closed int
}

func (k *fakeKernel) ioctl(req uint, buf []byte) error {
	call := fakeCall{
		req:      req,
		dataSize: int(native.Uint32(buf[offDataSize:])),
		bufLen:   len(buf),
		flags:    native.Uint32(buf[offFlags:]),
	}
	for i := range call.version {
		call.version[i] = native.Uint32(buf[offVersion+4*i:])
	}
	call.name, _ = cString(buf[offName : offName+unix.DM_NAME_LEN])
	k.calls = append(k.calls, call)
	if k.err != nil {
		return k.err
	}
	if call.dataSize != len(buf) {
		return unix.EFAULT // The kernel would read or write past the buffer.
	}
	if call.version[0] != 4 || call.version[1] > 50 {
		return unix.EINVAL
	}
	native.PutUint32(buf[offVersion:], 4)
	native.PutUint32(buf[offVersion+4:], 50)
	native.PutUint32(buf[offVersion+8:], 0)
	switch req {
	case unix.DM_VERSION:
		return nil
	case unix.DM_TABLE_STATUS:
	default:
		return unix.ENOTTY
	}
	if call.dataSize < minDataSize {
		return unix.EINVAL
	}
	targets, ok := k.devices[call.name]
	if !ok {
		return unix.ENXIO
	}
	k.tableStatus(buf, targets, call.flags&unix.DM_STATUS_TABLE_FLAG != 0)
	if k.edit != nil {
		k.edit(buf)
	}
	return nil
}

// tableStatus writes the result as retrieve_status in dm-ioctl.c does.
func (k *fakeKernel) tableStatus(buf []byte, targets []fakeTarget, table bool) {
	native.PutUint32(buf[offDataSize:], minDataSize)
	native.PutUint32(buf[offDataStart:], ioctlSize)
	native.PutUint32(buf[offTargetCount:], uint32(len(targets)))
	setFull := func() {
		native.PutUint32(buf[offFlags:], native.Uint32(buf[offFlags:])|unix.DM_BUFFER_FULL_FLAG)
	}
	out := buf[ioctlSize:]
	pos, used := 0, 0
	for i, t := range targets {
		if len(out)-pos <= specSize {
			setFull()
			break
		}
		spec := out[pos:]
		native.PutUint64(spec[0:], uint64(i)*1000)
		native.PutUint64(spec[8:], 1000)
		copy(spec[offSpecType:offSpecType+unix.DM_MAX_TYPE_NAME-1], t.typ)
		pos += specSize
		text := t.status
		if table {
			text = t.table
		}
		// The target writes at most remaining-1 bytes, then a NUL.
		remaining := len(out) - pos
		n := min(len(text), remaining-1)
		copy(out[pos:], text[:n])
		out[pos+n] = 0
		if n+1 == remaining {
			setFull()
			break
		}
		pos += n + 1
		used = ioctlSize + pos
		pos = (pos + 7) &^ 7
		if pos > len(out) {
			setFull()
			break
		}
		native.PutUint32(spec[12:], uint32(pos))
	}
	if used > 0 {
		native.PutUint32(buf[offDataSize:], uint32(used))
	}
}

func (k *fakeKernel) close() error {
	k.closed++
	return nil
}

// thinPool returns a fake device with one thin-pool target.
func thinPool(table, status string) []fakeTarget {
	return []fakeTarget{{typ: targetType, table: table, status: status}}
}

const (
	testTable  = "253:2 253:3 128 0 1 skip_block_zeroing "
	testStatus = "1 19/1024 64/1600 - rw discard_passdown queue_if_no_space - 1024 "
)

var testPool = ThinPool{
	DataBlockSectors: 128,
	DataUsed:         64, DataTotal: 1600,
	MetaUsed: 19, MetaTotal: 1024,
	Mode: "rw",
}

func TestLayout(t *testing.T) {
	var d unix.DmIoctl
	var s unix.DmTargetSpec
	tests := []struct {
		name      string
		got, want uintptr
		kernel    uintptr // the value in include/uapi/linux/dm-ioctl.h
	}{
		{"sizeof(dm_ioctl)", unsafe.Sizeof(d), ioctlSize, 312},
		{"version", unsafe.Offsetof(d.Version), offVersion, 0},
		{"data_size", unsafe.Offsetof(d.Data_size), offDataSize, 12},
		{"data_start", unsafe.Offsetof(d.Data_start), offDataStart, 16},
		{"target_count", unsafe.Offsetof(d.Target_count), offTargetCount, 20},
		{"flags", unsafe.Offsetof(d.Flags), offFlags, 28},
		{"name", unsafe.Offsetof(d.Name), offName, 48},
		{"len(name)", uintptr(len(d.Name)), unix.DM_NAME_LEN, 128},
		{"data", unsafe.Offsetof(d.Data), minDataSize, 305},
		{"sizeof(dm_target_spec)", unsafe.Sizeof(s), specSize, 40},
		{"target_type", unsafe.Offsetof(s.Target_type), offSpecType, 24},
		{"len(target_type)", uintptr(len(s.Target_type)), unix.DM_MAX_TYPE_NAME, 16},
	}
	for _, tt := range tests {
		if tt.got != tt.want || tt.want != tt.kernel {
			t.Errorf("%s: x/sys %d, package %d, kernel %d", tt.name, tt.got, tt.want, tt.kernel)
		}
	}
}

func TestIoctlNumbers(t *testing.T) {
	// _IOWR(DM_IOCTL, nr, struct dm_ioctl): read and write bits, size, type, number.
	iowr := func(nr uint) uint { return 3<<30 | ioctlSize<<16 | unix.DM_IOCTL<<8 | nr }
	tests := []struct {
		name      string
		got, want uint
	}{
		{"DM_VERSION", unix.DM_VERSION, 0xc138fd00},
		{"DM_VERSION formula", iowr(0), 0xc138fd00},
		{"DM_TABLE_STATUS", unix.DM_TABLE_STATUS, 0xc138fd0c},
		{"DM_TABLE_STATUS formula", iowr(12), 0xc138fd0c},
		{"DM_STATUS_TABLE_FLAG", unix.DM_STATUS_TABLE_FLAG, 1 << 4},
		{"DM_BUFFER_FULL_FLAG", unix.DM_BUFFER_FULL_FLAG, 1 << 8},
		{"DM_NOFLUSH_FLAG", unix.DM_NOFLUSH_FLAG, 1 << 11},
		{"DM_VERSION_MAJOR", unix.DM_VERSION_MAJOR, versionMajor},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s = %#x, want %#x", tt.name, tt.got, tt.want)
		}
	}
}

func TestCheckVersion(t *testing.T) {
	tests := []struct {
		name    string
		sys     syscaller
		wantErr string
	}{
		{"ok", &fakeKernel{}, ""},
		{"ioctl error", &fakeKernel{err: unix.EACCES}, "devmapper: version: permission denied"},
		{"other major version", versionKernel(5), "devmapper: kernel ioctl interface version 5, want 4"},
	}
	for _, tt := range tests {
		c := &Control{sys: tt.sys}
		if err := c.checkVersion(); errText(err) != tt.wantErr {
			t.Errorf("%s: checkVersion() error = %v, want %q", tt.name, err, tt.wantErr)
		}
	}

	k := &fakeKernel{}
	if err := (&Control{sys: k}).checkVersion(); err != nil {
		t.Fatal(err)
	}
	want := fakeCall{req: unix.DM_VERSION, version: [3]uint32{4, 0, 0}, dataSize: ioctlSize, bufLen: ioctlSize}
	if len(k.calls) != 1 || k.calls[0] != want {
		t.Errorf("requests = %+v, want %+v", k.calls, want)
	}
}

// versionKernel answers each ioctl with the given major version.
type versionKernel uint32

func (v versionKernel) ioctl(_ uint, buf []byte) error {
	native.PutUint32(buf[offVersion:], uint32(v))
	return nil
}

func (versionKernel) close() error { return nil }

// statusOnly returns an edit function for fakeKernel that runs f only on
// the result of a status request (without DM_STATUS_TABLE_FLAG).
func statusOnly(f func(buf []byte)) func(buf []byte) {
	return func(buf []byte) {
		if native.Uint32(buf[offFlags:])&unix.DM_STATUS_TABLE_FLAG == 0 {
			f(buf)
		}
	}
}

func TestThinPool(t *testing.T) {
	fail := ThinPool{Mode: "fail"}
	failBlocks := ThinPool{DataBlockSectors: 128, Mode: "fail"}
	tests := []struct {
		name    string
		targets []fakeTarget
		edit    func(buf []byte) // fakeKernel.edit
		dev     string           // device name to read; default "vg-pool-tpool"
		want    ThinPool
		wantErr string
		noDev   bool
		calls   int // number of ioctls
	}{
		{name: "rw", targets: thinPool(testTable, testStatus), want: testPool, calls: 2},
		{name: "fail", targets: thinPool(testTable, "Fail"), want: failBlocks, calls: 2},
		{name: "status does not parse", targets: thinPool(testTable, "1 19/1024 x/1600 - rw "), want: failBlocks, calls: 2},
		{
			name:    "no device",
			targets: thinPool(testTable, testStatus),
			dev:     "vg-other-tpool",
			wantErr: `devmapper: no such device: "vg-other-tpool"`,
			noDev:   true,
			calls:   1,
		},

		// A device that is not a good thin pool: mode fail, no error. If
		// the table is not a thin pool, the status is not read.
		{name: "no active table", want: fail, calls: 1},
		{
			name:    "two targets",
			targets: append(thinPool(testTable, testStatus), thinPool(testTable, testStatus)...),
			want:    fail,
			calls:   1,
		},
		{
			name:    "linear target",
			targets: []fakeTarget{{typ: "linear", table: "253:2 0", status: ""}},
			want:    fail,
			calls:   1,
		},
		{name: "table does not parse", targets: thinPool("253:2 253:3 abc 0 0 ", testStatus), want: fail, calls: 2},
		{name: "zero data block size", targets: thinPool("253:2 253:3 0 0 0 ", testStatus), want: fail, calls: 2},
		{name: "no data block size", targets: thinPool("253:2 253:3", testStatus), want: fail, calls: 2},
		{
			// The table changes between the two requests.
			name:    "status of another target type",
			targets: thinPool(testTable, testStatus),
			edit:    statusOnly(func(buf []byte) { copy(buf[ioctlSize+offSpecType:], "linear\x00") }),
			want:    failBlocks,
			calls:   2,
		},
		{
			name:    "status without active table",
			targets: thinPool(testTable, testStatus),
			edit:    statusOnly(func(buf []byte) { native.PutUint32(buf[offTargetCount:], 0) }),
			want:    failBlocks,
			calls:   2,
		},
		{
			name:    "status of two targets",
			targets: thinPool(testTable, testStatus),
			edit:    statusOnly(func(buf []byte) { native.PutUint32(buf[offTargetCount:], 2) }),
			want:    failBlocks,
			calls:   2,
		},

		// A name that cannot be a device-mapper name: no such device.
		{
			name:    "empty name",
			dev:     "-",
			wantErr: `devmapper: no such device: "" is not a valid device name`,
			noDev:   true,
		},
		{
			name:    "name too long",
			dev:     strings.Repeat("a", 128),
			wantErr: `devmapper: no such device: "` + strings.Repeat("a", 128) + `" is not a valid device name`,
			noDev:   true,
		},
		{
			name:    "name with NUL",
			dev:     "vg\x00pool",
			wantErr: `devmapper: no such device: "vg\x00pool" is not a valid device name`,
			noDev:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := tt.dev
			switch name {
			case "":
				name = "vg-pool-tpool"
			case "-":
				name = ""
			}
			k := &fakeKernel{devices: map[string][]fakeTarget{"vg-pool-tpool": tt.targets}, edit: tt.edit}
			c := &Control{sys: k}
			got, err := c.ThinPool(name)
			if errText(err) != tt.wantErr {
				t.Fatalf("ThinPool(%q) error = %v, want %q", name, err, tt.wantErr)
			}
			if errors.Is(err, ErrNoDevice) != tt.noDev {
				t.Errorf("errors.Is(%v, ErrNoDevice) = %v, want %v", err, !tt.noDev, tt.noDev)
			}
			if got != tt.want {
				t.Errorf("ThinPool(%q) = %+v, want %+v", name, got, tt.want)
			}
			if len(k.calls) != tt.calls {
				t.Errorf("%d ioctls, want %d", len(k.calls), tt.calls)
			}
		})
	}
}

func TestThinPoolRequests(t *testing.T) {
	k := &fakeKernel{devices: map[string][]fakeTarget{"vg-pool-tpool": thinPool(testTable, testStatus)}}
	c := &Control{sys: k}
	for range 2 { // The second read reuses the buffer.
		if _, err := c.ThinPool("vg-pool-tpool"); err != nil {
			t.Fatal(err)
		}
	}
	want := []uint32{unix.DM_STATUS_TABLE_FLAG, unix.DM_NOFLUSH_FLAG, unix.DM_STATUS_TABLE_FLAG, unix.DM_NOFLUSH_FLAG}
	if len(k.calls) != len(want) {
		t.Fatalf("%d ioctls, want %d", len(k.calls), len(want))
	}
	for i, call := range k.calls {
		if call.req != unix.DM_TABLE_STATUS || call.flags != want[i] || call.name != "vg-pool-tpool" ||
			call.version != [3]uint32{4, 0, 0} || call.dataSize != minBuffer {
			t.Errorf("request %d = %+v, want DM_TABLE_STATUS, flags %#x, version 4.0.0, data_size %d",
				i, call, want[i], minBuffer)
		}
	}
}

func TestThinPoolBufferGrowth(t *testing.T) {
	tests := []struct {
		name        string
		statusLen   int
		statusSizes []int // data_size of the status requests
		wantErr     string
	}{
		{name: "fits", statusLen: 100, statusSizes: []int{4 << 10}},
		{name: "exact fit is full", statusLen: minBuffer - ioctlSize - specSize - 1, statusSizes: []int{4 << 10, 8 << 10}},
		{name: "one byte less", statusLen: minBuffer - ioctlSize - specSize - 2, statusSizes: []int{4 << 10}},
		{name: "grows to 16 KiB", statusLen: 10000, statusSizes: []int{4 << 10, 8 << 10, 16 << 10}},
		{name: "grows to 1 MiB", statusLen: 600 << 10, statusSizes: []int{4 << 10, 8 << 10, 16 << 10, 32 << 10, 64 << 10, 128 << 10, 256 << 10, 512 << 10, 1 << 20}},
		{
			name:        "larger than 1 MiB",
			statusLen:   1 << 20,
			statusSizes: []int{4 << 10, 8 << 10, 16 << 10, 32 << 10, 64 << 10, 128 << 10, 256 << 10, 512 << 10, 1 << 20},
			wantErr:     `devmapper: "vg-pool-tpool": table status is larger than 1048576 bytes`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A valid status with a long tail of feature words.
			status := testStatus + strings.Repeat("x", tt.statusLen-len(testStatus))
			k := &fakeKernel{devices: map[string][]fakeTarget{"vg-pool-tpool": thinPool(testTable, status)}}
			c := &Control{sys: k}
			got, err := c.ThinPool("vg-pool-tpool")
			if errText(err) != tt.wantErr {
				t.Fatalf("ThinPool() error = %v, want %q", err, tt.wantErr)
			}
			if err == nil && got != testPool {
				t.Errorf("ThinPool() = %+v, want %+v", got, testPool)
			}
			var sizes []int
			for _, call := range k.calls[1:] { // calls[0] reads the table.
				sizes = append(sizes, call.dataSize)
				if call.bufLen != call.dataSize {
					t.Errorf("data_size %d, buffer length %d", call.dataSize, call.bufLen)
				}
			}
			if !slices.Equal(sizes, tt.statusSizes) {
				t.Errorf("status request sizes = %v, want %v", sizes, tt.statusSizes)
			}
		})
	}
}

func TestThinPoolIoctlError(t *testing.T) {
	tests := []struct {
		err     error
		wantErr string
		noDev   bool
	}{
		{unix.ENXIO, `devmapper: no such device: "vg-pool-tpool"`, true},
		{unix.EPERM, `devmapper: "vg-pool-tpool": table status: operation not permitted`, false},
		{unix.EACCES, `devmapper: "vg-pool-tpool": table status: permission denied`, false},
		{unix.EINVAL, `devmapper: "vg-pool-tpool": table status: invalid argument`, false},
	}
	for _, tt := range tests {
		c := &Control{sys: &fakeKernel{err: tt.err}}
		_, err := c.ThinPool("vg-pool-tpool")
		if errText(err) != tt.wantErr {
			t.Errorf("ioctl error %v: ThinPool() error = %v, want %q", tt.err, err, tt.wantErr)
		}
		if errors.Is(err, ErrNoDevice) != tt.noDev {
			t.Errorf("ioctl error %v: errors.Is(ErrNoDevice) = %v, want %v", tt.err, !tt.noDev, tt.noDev)
		}
		if !tt.noDev && !errors.Is(err, tt.err) {
			t.Errorf("ioctl error %v: %v does not wrap it", tt.err, err)
		}
	}
}

func TestThinPoolBadResult(t *testing.T) {
	tests := []struct {
		name    string
		edit    func(buf []byte)
		wantErr string
	}{
		{
			name:    "data_size after the buffer",
			edit:    func(buf []byte) { native.PutUint32(buf[offDataSize:], uint32(len(buf)+1)) },
			wantErr: "result is not valid (data_start 312, data_size 4097)",
		},
		{
			name:    "data_start before the data",
			edit:    func(buf []byte) { native.PutUint32(buf[offDataStart:], 8) },
			wantErr: "result is not valid (data_start 8, data_size",
		},
		{
			name:    "data_start after data_size",
			edit:    func(buf []byte) { native.PutUint32(buf[offDataStart:], 0xffffffff) },
			wantErr: "result is not valid (data_start 4294967295, data_size",
		},
		{
			name:    "no target spec",
			edit:    func(buf []byte) { native.PutUint32(buf[offDataSize:], ioctlSize+specSize-1) },
			wantErr: "result is not valid (data_start 312, data_size 351)",
		},
		{
			name: "no NUL after the text",
			edit: func(buf []byte) {
				size := native.Uint32(buf[offDataSize:])
				native.PutUint32(buf[offDataSize:], size-1)
			},
			wantErr: "result has no NUL at the end of a string",
		},
		{
			name: "no NUL after the target type",
			edit: func(buf []byte) {
				copy(buf[ioctlSize+offSpecType:], "0123456789abcdef")
			},
			wantErr: "result has no NUL at the end of a string",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := &fakeKernel{
				devices: map[string][]fakeTarget{"vg-pool-tpool": thinPool(testTable, testStatus)},
				edit:    tt.edit,
			}
			c := &Control{sys: k}
			_, err := c.ThinPool("vg-pool-tpool")
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("ThinPool() error = %v, want text %q", err, tt.wantErr)
			}
		})
	}
}

func TestClose(t *testing.T) {
	k := &fakeKernel{devices: map[string][]fakeTarget{"vg-pool-tpool": thinPool(testTable, testStatus)}}
	c := &Control{sys: k}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Errorf("second Close() = %v, want nil", err)
	}
	if k.closed != 1 {
		t.Errorf("device closed %d times, want 1", k.closed)
	}
	if _, err := c.ThinPool("vg-pool-tpool"); !errors.Is(err, errClosed) {
		t.Errorf("ThinPool() after Close: error = %v, want %v", err, errClosed)
	}
	if len(k.calls) != 0 {
		t.Errorf("%d ioctls after Close, want 0", len(k.calls))
	}
}

// errText returns the text of err, or "" for nil.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
