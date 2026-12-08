// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package ipmi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// DevicePath is the IPMI device of the Linux driver ipmi_devintf.
const DevicePath = "/dev/ipmi0"

// Values from include/uapi/linux/ipmi.h.
const (
	ipmiSystemInterfaceAddrType = 0x0c
	ipmiBMCChannel              = 0x0f
	ipmiResponseRecvType        = 1
	ipmiMaxMsgLength            = 272
	ipmiIOCMagic                = 'i'
)

// The ioctl numbers: _IOR('i', 13, struct ipmi_req) and
// _IOWR('i', 11, struct ipmi_recv). On 64-bit Linux they are 0x8028690d and
// 0xc030690b.
const (
	iocWrite = 1
	iocRead  = 2

	ipmictlSendCommand     = iocRead<<30 | unsafe.Sizeof(ipmiReq{})<<16 | ipmiIOCMagic<<8 | 13
	ipmictlReceiveMsgTrunc = (iocRead|iocWrite)<<30 | unsafe.Sizeof(ipmiRecv{})<<16 | ipmiIOCMagic<<8 | 11
)

const (
	// commandTimeout is the time limit for one command when the context
	// has no earlier deadline.
	commandTimeout = 5 * time.Second
	// pollStep is the longest single poll, so that a canceled context
	// without a deadline stops the wait soon.
	pollStep = 250 * time.Millisecond
)

// errTimeout means that the BMC did not answer in commandTimeout.
var errTimeout = errors.New("no response from the bmc in time")

// The Go copies of the kernel structs. Go int is C long on Linux, and Go
// aligns the fields as C does.

// ipmiSystemInterfaceAddr is struct ipmi_system_interface_addr (8 bytes).
type ipmiSystemInterfaceAddr struct {
	addrType int32
	channel  int16
	lun      uint8
	_        uint8
}

// ipmiAddr is struct ipmi_addr (40 bytes). The kernel writes the address of
// a received message into it.
type ipmiAddr struct {
	addrType int32
	channel  int16
	data     [32]byte
}

// ipmiMsg is struct ipmi_msg.
type ipmiMsg struct {
	netfn   uint8
	cmd     uint8
	dataLen uint16
	data    *byte
}

// ipmiReq is struct ipmi_req, the argument of IPMICTL_SEND_COMMAND.
type ipmiReq struct {
	addr    unsafe.Pointer
	addrLen uint32
	msgid   int
	msg     ipmiMsg
}

// ipmiRecv is struct ipmi_recv, the argument of IPMICTL_RECEIVE_MSG_TRUNC.
type ipmiRecv struct {
	recvType int32
	addr     unsafe.Pointer
	addrLen  uint32
	msgid    int
	msg      ipmiMsg
}

// sysCalls are the system calls of a device. Tests replace them.
type sysCalls struct {
	ioctl func(fd int, req uintptr, arg unsafe.Pointer) error
	// poll waits until fd is readable or the timeout ends. It returns
	// true if fd is readable.
	poll  func(fd int, timeout time.Duration) (bool, error)
	close func(fd int) error
}

var linuxCalls = sysCalls{ioctl: ioctl, poll: poll, close: unix.Close}

func ioctl(fd int, req uintptr, arg unsafe.Pointer) error {
	_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(arg))
	if e != 0 {
		return e
	}
	return nil
}

func poll(fd int, timeout time.Duration) (bool, error) {
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	ms := int((timeout + time.Millisecond - 1) / time.Millisecond)
	n, err := unix.Poll(fds, ms)
	switch {
	case err != nil:
		return false, err
	case n == 0:
		return false, nil
	case fds[0].Revents&unix.POLLIN != 0:
		return true, nil
	}
	return false, fmt.Errorf("device error (revents %#x)", fds[0].Revents)
}

// device is the Transport for /dev/ipmi0. It sends each command to the BMC
// through the system interface.
type device struct {
	sys sysCalls
	now func() time.Time

	mu    sync.Mutex
	fd    int // -1 after Close.
	msgID int

	// The ioctl arguments and buffers. They are fields of the device, so
	// that a command allocates no buffer, and the pointers in req and recv
	// point into the same pinned object.
	sendAddr ipmiSystemInterfaceAddr
	sendData [ipmiMaxMsgLength]byte
	req      ipmiReq
	recvAddr ipmiAddr
	recvData [ipmiMaxMsgLength]byte
	recv     ipmiRecv
}

// OpenDevice opens the IPMI device at path, normally DevicePath. The device
// stays open until Close.
func OpenDevice(path string) (Transport, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return newDevice(fd, linuxCalls, time.Now), nil
}

func newDevice(fd int, sys sysCalls, now func() time.Time) *device {
	return &device{fd: fd, sys: sys, now: now}
}

// Do sends req to the BMC and waits for the response with the same message
// ID. It waits until the deadline of ctx, but at most commandTimeout.
func (d *device) Do(ctx context.Context, req Request) (byte, []byte, error) {
	if len(req.Data) > len(d.sendData) {
		return 0, nil, fmt.Errorf("request data has %d bytes, the maximum is %d", len(req.Data), len(d.sendData))
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fd < 0 {
		return 0, nil, errors.New("device is closed")
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	deadline, ctxDeadline := d.now().Add(commandTimeout), false
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline, ctxDeadline = dl, true
	}

	// The kernel reads and writes the buffers in d during the ioctls.
	var pin runtime.Pinner
	pin.Pin(d)
	defer pin.Unpin()

	d.msgID++
	id := d.msgID
	if err := d.send(id, req); err != nil {
		return 0, nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return 0, nil, err
		}
		left := deadline.Sub(d.now())
		if left <= 0 {
			if ctxDeadline {
				return 0, nil, context.DeadlineExceeded
			}
			return 0, nil, errTimeout
		}
		ready, err := d.sys.poll(d.fd, min(left, pollStep))
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return 0, nil, fmt.Errorf("poll: %w", err)
		}
		if !ready {
			continue
		}
		cc, data, ok, err := d.receive(id)
		if err != nil || ok {
			return cc, data, err
		}
	}
}

// send starts the command with the message ID id.
func (d *device) send(id int, req Request) error {
	d.sendAddr = ipmiSystemInterfaceAddr{
		addrType: ipmiSystemInterfaceAddrType,
		channel:  ipmiBMCChannel,
		lun:      req.LUN & 3,
	}
	n := copy(d.sendData[:], req.Data)
	d.req = ipmiReq{
		addr:    unsafe.Pointer(&d.sendAddr),
		addrLen: uint32(unsafe.Sizeof(d.sendAddr)),
		msgid:   id,
		msg:     ipmiMsg{netfn: req.NetFn, cmd: req.Cmd, dataLen: uint16(n), data: &d.sendData[0]},
	}
	err := d.sys.ioctl(d.fd, ipmictlSendCommand, unsafe.Pointer(&d.req))
	runtime.KeepAlive(d)
	if err != nil {
		return fmt.Errorf("send: %w", err)
	}
	return nil
}

// receive takes one message from the device. ok is false if there was no
// message, or if the message is not the response with the message ID id (a
// late response to an earlier command): the message is dropped.
func (d *device) receive(id int) (cc byte, data []byte, ok bool, err error) {
	d.recv = ipmiRecv{
		addr:    unsafe.Pointer(&d.recvAddr),
		addrLen: uint32(unsafe.Sizeof(d.recvAddr)),
		msg:     ipmiMsg{dataLen: uint16(len(d.recvData)), data: &d.recvData[0]},
	}
	err = d.sys.ioctl(d.fd, ipmictlReceiveMsgTrunc, unsafe.Pointer(&d.recv))
	runtime.KeepAlive(d)
	// With the _TRUNC ioctl, EMSGSIZE means that the kernel took the
	// message and cut its data.
	truncated := errors.Is(err, unix.EMSGSIZE)
	switch {
	case err == nil || truncated:
	case errors.Is(err, unix.EAGAIN), errors.Is(err, unix.EINTR):
		return 0, nil, false, nil
	default:
		return 0, nil, false, fmt.Errorf("receive: %w", err)
	}
	if d.recv.msgid != id || d.recv.recvType != ipmiResponseRecvType {
		return 0, nil, false, nil
	}
	n := int(d.recv.msg.dataLen)
	switch {
	case truncated:
		return 0, nil, false, errors.New("receive: response is too long")
	case n == 0 || n > len(d.recvData):
		return 0, nil, false, fmt.Errorf("receive: response has %d bytes", n)
	}
	return d.recvData[0], bytes.Clone(d.recvData[1:n]), true, nil
}

// Close closes the device.
func (d *device) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fd < 0 {
		return nil
	}
	err := d.sys.close(d.fd)
	d.fd = -1
	return err
}
