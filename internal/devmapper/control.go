// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package devmapper

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// controlPath is the device-mapper control device.
const controlPath = "/dev/mapper/control"

// Layout of struct dm_ioctl and struct dm_target_spec in
// include/uapi/linux/dm-ioctl.h. The fields are in host byte order. The
// tests compare these values with unix.DmIoctl and unix.DmTargetSpec.
const (
	ioctlSize      = 312 // sizeof(struct dm_ioctl)
	offVersion     = 0   // __u32 version[3]
	offDataSize    = 12  // __u32 data_size
	offDataStart   = 16  // __u32 data_start
	offTargetCount = 20  // __u32 target_count
	offFlags       = 28  // __u32 flags
	offName        = 48  // char name[DM_NAME_LEN]
	specSize       = 40  // sizeof(struct dm_target_spec)
	offSpecType    = 24  // char target_type[DM_MAX_TYPE_NAME]
)

// versionMajor is the major version of the ioctl interface. The request
// sends version 4.0.0: the kernel accepts each 4.x version that is not newer
// than its own, and this package uses no newer feature.
const versionMajor = 4

// Sizes of the ioctl buffer. A thin-pool line has less than 200 bytes, so
// the first size is almost always enough. The buffer is doubled when the
// kernel sets DM_BUFFER_FULL_FLAG, up to maxBuffer.
const (
	minBuffer = 4 << 10
	maxBuffer = 1 << 20
)

// native is the byte order of the ioctl structures.
var native = binary.NativeEndian

var errClosed = errors.New("devmapper: control is closed")

// syscaller is the access to the control device. Tests use a fake.
type syscaller interface {
	// ioctl sends the request req with the argument buf.
	ioctl(req uint, buf []byte) error
	close() error
}

// device is the file descriptor of the real control device.
type device int

func (d device) ioctl(req uint, buf []byte) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(d), uintptr(req),
		uintptr(unsafe.Pointer(unsafe.SliceData(buf))))
	if errno != 0 {
		return errno
	}
	return nil
}

func (d device) close() error {
	return unix.Close(int(d))
}

// Control is an open device-mapper control device (/dev/mapper/control).
// It reads thin pools with the DM_TABLE_STATUS ioctl and takes no LVM
// locks. A Control is not safe for concurrent use: use it from one goroutine
// at a time.
type Control struct {
	sys syscaller // nil after Close
	buf []byte    // the ioctl buffer, kept for the next call
}

var _ Source = (*Control)(nil)

// Open opens /dev/mapper/control and checks the version of the
// device-mapper ioctl interface (DM_VERSION). It needs CAP_SYS_ADMIN.
func Open() (*Control, error) {
	fd, err := unix.Open(controlPath, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("devmapper: open %s: %w", controlPath, err)
	}
	c := &Control{sys: device(fd)}
	if err := c.checkVersion(); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// Close closes the control device. A second Close does nothing.
func (c *Control) Close() error {
	if c.sys == nil {
		return nil
	}
	err := c.sys.close()
	c.sys, c.buf = nil, nil
	if err != nil {
		return fmt.Errorf("devmapper: close %s: %w", controlPath, err)
	}
	return nil
}

// ThinPool returns the state of the thin-pool device with the given
// device-mapper name, for example "pve-data-tpool". It reads the same data
// as "dmsetup table <name>" and "dmsetup status <name>" with two
// DM_TABLE_STATUS ioctls, and parses it as parseLines does.
//
// A device that exists but is not a good thin pool gives Mode "fail" and no
// error, so that only this pool fails: no active table, more than one
// target, a target type that is not "thin-pool", a table that does not
// parse, or a status that does not parse.
//
// The error wraps ErrNoDevice if the device does not exist (ENXIO) or if
// name cannot be a device-mapper name. Another error means that the
// device-mapper access failed, for all devices: an ioctl error (for example
// EPERM, EACCES or EINVAL), a result that is not valid, or a status larger
// than the buffer limit.
//
// The status request has DM_NOFLUSH_FLAG, as lvs does, so that a read does
// not make the pool commit its metadata.
func (c *Control) ThinPool(name string) (ThinPool, error) {
	if c.sys == nil {
		return ThinPool{}, errClosed
	}
	if name == "" || len(name) >= unix.DM_NAME_LEN || strings.IndexByte(name, 0) >= 0 {
		return ThinPool{}, fmt.Errorf("%w: %q is not a valid device name", ErrNoDevice, name)
	}
	tType, table, err := c.tableStatus(name, unix.DM_STATUS_TABLE_FLAG)
	if err != nil {
		return ThinPool{}, err
	}
	if tType != targetType {
		// Not a thin pool: the status is not necessary.
		return ThinPool{Mode: modeFail}, nil
	}
	sType, status, err := c.tableStatus(name, unix.DM_NOFLUSH_FLAG)
	if err != nil {
		return ThinPool{}, err
	}
	return parse(tType, table, sType, status), nil
}

// checkVersion sends DM_VERSION.
func (c *Control) checkVersion() error {
	buf := c.buffer(ioctlSize)
	putHeader(buf, "", 0)
	if err := c.sys.ioctl(unix.DM_VERSION, buf); err != nil {
		return fmt.Errorf("devmapper: version: %w", err)
	}
	if v := native.Uint32(buf[offVersion:]); v != versionMajor {
		return fmt.Errorf("devmapper: kernel ioctl interface version %d, want %d", v, versionMajor)
	}
	return nil
}

// tableStatus sends DM_TABLE_STATUS for the device name with the given
// flags. It returns the target type and the table or status text of the one
// target of the device, as decode does.
func (c *Control) tableStatus(name string, flags uint32) (typ, text string, err error) {
	for size := minBuffer; size <= maxBuffer; size *= 2 {
		buf := c.buffer(size)
		putHeader(buf, name, flags)
		if err := c.sys.ioctl(unix.DM_TABLE_STATUS, buf); err != nil {
			if errors.Is(err, unix.ENXIO) {
				return "", "", fmt.Errorf("%w: %q", ErrNoDevice, name)
			}
			return "", "", fmt.Errorf("devmapper: %q: table status: %w", name, err)
		}
		if native.Uint32(buf[offFlags:])&unix.DM_BUFFER_FULL_FLAG != 0 {
			continue
		}
		typ, text, err := decode(buf)
		if err != nil {
			return "", "", fmt.Errorf("devmapper: %q: table status: %w", name, err)
		}
		return typ, text, nil
	}
	return "", "", fmt.Errorf("devmapper: %q: table status is larger than %d bytes", name, maxBuffer)
}

// buffer returns a zeroed ioctl buffer of the given size. It reuses the
// buffer of the last call when it is large enough.
func (c *Control) buffer(size int) []byte {
	if cap(c.buf) < size {
		c.buf = make([]byte, size)
	}
	buf := c.buf[:size]
	clear(buf)
	return buf
}

// putHeader writes the struct dm_ioctl of a request at the start of a
// zeroed buffer. The data area is the rest of the buffer.
func putHeader(buf []byte, name string, flags uint32) {
	native.PutUint32(buf[offVersion:], versionMajor)
	native.PutUint32(buf[offDataSize:], uint32(len(buf)))
	native.PutUint32(buf[offDataStart:], ioctlSize)
	native.PutUint32(buf[offFlags:], flags)
	copy(buf[offName:offName+unix.DM_NAME_LEN-1], name)
}

// decode returns the target type and the text of the one target in the
// result of DM_TABLE_STATUS. The kernel writes a struct dm_target_spec at
// data_start, then the text with a final NUL; data_size is the end of the
// valid data. typ and text are "" if the device has no active table or more
// than one target: then it is not a thin pool. The error tells that the
// result is not valid.
func decode(buf []byte) (typ, text string, err error) {
	if native.Uint32(buf[offTargetCount:]) != 1 {
		return "", "", nil
	}
	size := native.Uint32(buf[offDataSize:])
	start := native.Uint32(buf[offDataStart:])
	if size > uint32(len(buf)) || start < ioctlSize || start > size || size-start < specSize {
		return "", "", fmt.Errorf("result is not valid (data_start %d, data_size %d)", start, size)
	}
	spec := buf[start:size]
	typ, okType := cString(spec[offSpecType : offSpecType+unix.DM_MAX_TYPE_NAME])
	text, okText := cString(spec[specSize:])
	if !okType || !okText {
		return "", "", errors.New("result has no NUL at the end of a string")
	}
	return typ, text, nil
}

// cString returns the text in b before the first NUL. ok is false if b has
// no NUL.
func cString(b []byte) (s string, ok bool) {
	i := bytes.IndexByte(b, 0)
	if i < 0 {
		return "", false
	}
	return string(b[:i]), true
}
