// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package ipmi

import (
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The C layout of the structs on 64-bit Linux (include/uapi/linux/ipmi.h).
// The fake kernel reads and writes the ioctl arguments at these offsets, so
// that the tests check the Go structs against the C layout.
const (
	reqAddr, reqAddrLen, reqMsgid, reqMsg            = 0, 8, 16, 24
	recvType, recvAddr, recvAddrLen, recvMsgid, rMsg = 0, 8, 16, 24, 32
	msgNetfn, msgCmd, msgDataLen, msgData            = 0, 1, 2, 8
)

func skipIfNot64(t *testing.T) {
	t.Helper()
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("the C layout in this test is for 64-bit Linux")
	}
}

func TestIoctlLayout(t *testing.T) {
	skipIfNot64(t)
	var (
		req  ipmiReq
		recv ipmiRecv
		msg  ipmiMsg
	)
	checks := []struct {
		name      string
		got, want uintptr
	}{
		{"IPMICTL_SEND_COMMAND", ipmictlSendCommand, 0x8028690d},
		{"IPMICTL_RECEIVE_MSG_TRUNC", ipmictlReceiveMsgTrunc, 0xc030690b},
		{"sizeof(struct ipmi_req)", unsafe.Sizeof(req), 40},
		{"sizeof(struct ipmi_recv)", unsafe.Sizeof(recv), 48},
		{"sizeof(struct ipmi_msg)", unsafe.Sizeof(msg), 16},
		{"sizeof(struct ipmi_addr)", unsafe.Sizeof(ipmiAddr{}), 40},
		{"sizeof(struct ipmi_system_interface_addr)", unsafe.Sizeof(ipmiSystemInterfaceAddr{}), 8},
		{"ipmi_req.addr", unsafe.Offsetof(req.addr), reqAddr},
		{"ipmi_req.addr_len", unsafe.Offsetof(req.addrLen), reqAddrLen},
		{"ipmi_req.msgid", unsafe.Offsetof(req.msgid), reqMsgid},
		{"ipmi_req.msg", unsafe.Offsetof(req.msg), reqMsg},
		{"ipmi_recv.recv_type", unsafe.Offsetof(recv.recvType), recvType},
		{"ipmi_recv.addr", unsafe.Offsetof(recv.addr), recvAddr},
		{"ipmi_recv.addr_len", unsafe.Offsetof(recv.addrLen), recvAddrLen},
		{"ipmi_recv.msgid", unsafe.Offsetof(recv.msgid), recvMsgid},
		{"ipmi_recv.msg", unsafe.Offsetof(recv.msg), rMsg},
		{"ipmi_msg.netfn", unsafe.Offsetof(msg.netfn), msgNetfn},
		{"ipmi_msg.cmd", unsafe.Offsetof(msg.cmd), msgCmd},
		{"ipmi_msg.data_len", unsafe.Offsetof(msg.dataLen), msgDataLen},
		{"ipmi_msg.data", unsafe.Offsetof(msg.data), msgData},
		{"ipmi_system_interface_addr.channel", unsafe.Offsetof(ipmiSystemInterfaceAddr{}.channel), 4},
		{"ipmi_system_interface_addr.lun", unsafe.Offsetof(ipmiSystemInterfaceAddr{}.lun), 6},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %#x, want %#x", c.name, c.got, c.want)
		}
	}
}

// sentCmd is a command as the fake kernel read it from struct ipmi_req.
type sentCmd struct {
	addrType int32
	channel  int16
	lun      byte
	addrLen  uint32
	msgid    int64
	netfn    byte
	cmd      byte
	data     []byte
}

// kernelMsg is a message in the receive queue of the fake kernel.
type kernelMsg struct {
	recvType int32
	msgid    int64 // 0: the ID of the last sent command.
	netfn    byte
	cmd      byte
	data     []byte
}

// fakeKernel is the ioctl and poll layer of a fake /dev/ipmi0.
type fakeKernel struct {
	now     time.Time
	queue   []kernelMsg
	sent    []sentCmd
	polls   []time.Duration
	onSend  func(k *fakeKernel, c sentCmd) // Can queue responses.
	onPoll  func(k *fakeKernel)            // Runs before each poll.
	pollErr []error                        // Returned by the next polls.
	// spurious is the number of next polls that say "ready" with an
	// empty queue.
	spurious int
	sendErr  error
	closes   int
}

func newFakeKernel() *fakeKernel {
	return &fakeKernel{now: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (k *fakeKernel) device() *device {
	return newDevice(3, sysCalls{ioctl: k.ioctl, poll: k.poll, close: k.close}, func() time.Time { return k.now })
}

func (k *fakeKernel) ioctl(fd int, req uintptr, arg unsafe.Pointer) error {
	if fd != 3 {
		return unix.EBADF
	}
	ne := binary.NativeEndian
	at := func(off uintptr, n int) []byte { return unsafe.Slice((*byte)(unsafe.Add(arg, off)), n) }
	ptr := func(off uintptr) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Add(arg, off)) }
	switch req {
	case 0x8028690d:
		if k.sendErr != nil {
			return k.sendErr
		}
		addrLen := ne.Uint32(at(reqAddrLen, 4))
		addr := unsafe.Slice((*byte)(ptr(reqAddr)), addrLen)
		m := uintptr(reqMsg)
		c := sentCmd{
			addrType: int32(ne.Uint32(addr[0:4])),
			channel:  int16(ne.Uint16(addr[4:6])),
			lun:      addr[6],
			addrLen:  addrLen,
			msgid:    int64(ne.Uint64(at(reqMsgid, 8))),
			netfn:    at(m+msgNetfn, 1)[0],
			cmd:      at(m+msgCmd, 1)[0],
		}
		n := int(ne.Uint16(at(m+msgDataLen, 2)))
		c.data = slices.Clone(unsafe.Slice((*byte)(ptr(m+msgData)), n))
		k.sent = append(k.sent, c)
		if k.onSend != nil {
			k.onSend(k, c)
		}
		return nil
	case 0xc030690b:
		if len(k.queue) == 0 {
			return unix.EAGAIN
		}
		// As the kernel: the address buffer must hold struct ipmi_addr.
		if ne.Uint32(at(recvAddrLen, 4)) < 40 {
			return unix.EINVAL
		}
		msg := k.queue[0]
		k.queue = k.queue[1:]
		addr := unsafe.Slice((*byte)(ptr(recvAddr)), 8)
		ne.PutUint32(addr[0:4], ipmiSystemInterfaceAddrType)
		ne.PutUint16(addr[4:6], ipmiBMCChannel)
		addr[6] = 0
		ne.PutUint32(at(recvAddrLen, 4), 8)
		ne.PutUint32(at(recvType, 4), uint32(msg.recvType))
		ne.PutUint64(at(recvMsgid, 8), uint64(msg.msgid))
		m := uintptr(rMsg)
		at(m+msgNetfn, 1)[0] = msg.netfn
		at(m+msgCmd, 1)[0] = msg.cmd
		capacity := int(ne.Uint16(at(m+msgDataLen, 2)))
		data := msg.data
		var err error
		if len(data) > capacity {
			data, err = data[:capacity], unix.EMSGSIZE
		}
		copy(unsafe.Slice((*byte)(ptr(m+msgData)), capacity), data)
		ne.PutUint16(at(m+msgDataLen, 2), uint16(len(data)))
		return err
	}
	return unix.ENOTTY
}

func (k *fakeKernel) poll(fd int, timeout time.Duration) (bool, error) {
	if fd != 3 {
		return false, unix.EBADF
	}
	if k.onPoll != nil {
		k.onPoll(k)
	}
	k.polls = append(k.polls, timeout)
	if len(k.pollErr) > 0 {
		err := k.pollErr[0]
		k.pollErr = k.pollErr[1:]
		return false, err
	}
	if len(k.queue) > 0 {
		return true, nil
	}
	if k.spurious > 0 {
		k.spurious--
		return true, nil
	}
	k.now = k.now.Add(timeout)
	return false, nil
}

func (k *fakeKernel) close(int) error {
	k.closes++
	return nil
}

// respond queues the response to c.
func respond(k *fakeKernel, c sentCmd, data ...byte) {
	k.queue = append(k.queue, kernelMsg{recvType: ipmiResponseRecvType, msgid: c.msgid, netfn: c.netfn | 1, cmd: c.cmd, data: data})
}

func TestDeviceDo(t *testing.T) {
	skipIfNot64(t)
	k := newFakeKernel()
	k.onSend = func(k *fakeKernel, c sentCmd) {
		// A late response to an earlier command and an event come first.
		k.queue = append(k.queue,
			kernelMsg{recvType: ipmiResponseRecvType, msgid: c.msgid - 1, netfn: 0x05, cmd: 0x2d, data: []byte{0, 1, 2}},
			kernelMsg{recvType: 2, msgid: c.msgid, data: []byte{0, 9}},
		)
		respond(k, c, 0x00, 0x2d, 0xc0, 0x08)
	}
	d := k.device()
	ctx := context.Background()
	for i := 1; i <= 2; i++ {
		cc, data, err := d.Do(ctx, Request{NetFn: netFnSensor, LUN: 2, Cmd: cmdGetSensorReading, Data: []byte{0x1a}})
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		if cc != 0 || !slices.Equal(data, []byte{0x2d, 0xc0, 0x08}) {
			t.Errorf("Do = %#x % x, want 0 2d c0 08", cc, data)
		}
		want := sentCmd{addrType: 0x0c, channel: 0x0f, lun: 2, addrLen: 8, msgid: int64(i), netfn: 0x04, cmd: 0x2d, data: []byte{0x1a}}
		got := k.sent[len(k.sent)-1]
		if got.addrType != want.addrType || got.channel != want.channel || got.lun != want.lun || got.addrLen != want.addrLen ||
			got.msgid != want.msgid || got.netfn != want.netfn || got.cmd != want.cmd || !slices.Equal(got.data, want.data) {
			t.Errorf("sent %+v, want %+v", got, want)
		}
	}
	if len(k.queue) != 0 {
		t.Errorf("%d messages left in the queue", len(k.queue))
	}

	// A request without data.
	k.onSend = func(k *fakeKernel, c sentCmd) { respond(k, c, 0xc1) }
	cc, data, err := d.Do(ctx, Request{NetFn: netFnStorage, Cmd: cmdGetSELInfo})
	if err != nil || cc != 0xc1 || len(data) != 0 {
		t.Errorf("Do = %#x % x %v, want 0xc1 and no data", cc, data, err)
	}
	if got := k.sent[len(k.sent)-1]; got.lun != 0 || len(got.data) != 0 {
		t.Errorf("sent %+v, want LUN 0 and no data", got)
	}
}

func TestDeviceTimeout(t *testing.T) {
	skipIfNot64(t)
	tests := []struct {
		name     string
		deadline time.Duration // 0: no deadline.
		want     time.Duration
		wantErr  error
	}{
		{"no deadline", 0, commandTimeout, errTimeout},
		{"deadline before 5s", 1300 * time.Millisecond, 1300 * time.Millisecond, context.DeadlineExceeded},
		{"deadline after 5s", time.Minute, commandTimeout, errTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := newFakeKernel()
			start := k.now
			d := k.device()
			ctx := context.Background()
			if tt.deadline > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, start.Add(tt.deadline))
				defer cancel()
			}
			_, _, err := d.Do(ctx, Request{NetFn: netFnStorage, Cmd: cmdGetSELInfo})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Do error = %v, want %v", err, tt.wantErr)
			}
			if waited := k.now.Sub(start); waited != tt.want {
				t.Errorf("waited %v, want %v", waited, tt.want)
			}
			for _, p := range k.polls {
				if p <= 0 || p > pollStep {
					t.Errorf("poll timeout %v, want 0 < t <= %v", p, pollStep)
				}
			}
		})
	}
}

func TestDeviceLateResponse(t *testing.T) {
	skipIfNot64(t)
	k := newFakeKernel()
	d := k.device()
	ctx := context.Background()
	if _, _, err := d.Do(ctx, Request{NetFn: netFnStorage, Cmd: cmdGetSELInfo}); !errors.Is(err, errTimeout) {
		t.Fatalf("first Do error = %v, want a timeout", err)
	}
	first := k.sent[0]
	k.onSend = func(k *fakeKernel, c sentCmd) {
		respond(k, first, 0x00, 0x51, 0x07, 0x00) // The late response comes first.
		respond(k, c, 0x00, 0x51, 0x02, 0x00)
	}
	cc, data, err := d.Do(ctx, Request{NetFn: netFnStorage, Cmd: cmdGetSELInfo})
	if err != nil || cc != 0 || !slices.Equal(data, []byte{0x51, 0x02, 0x00}) {
		t.Errorf("Do = %#x % x %v, want the response to the second command", cc, data, err)
	}
}

func TestDeviceErrors(t *testing.T) {
	skipIfNot64(t)
	ctx := context.Background()
	req := Request{NetFn: netFnStorage, Cmd: cmdGetSELInfo}

	t.Run("poll EINTR and spurious wakeup", func(t *testing.T) {
		k := newFakeKernel()
		k.pollErr = []error{unix.EINTR}
		k.spurious = 1 // The receive after the second poll gets EAGAIN.
		k.onPoll = func(k *fakeKernel) {
			if len(k.polls) == 2 {
				respond(k, k.sent[0], 0x00, 0x01)
			}
		}
		cc, data, err := k.device().Do(ctx, req)
		if err != nil || cc != 0 || !slices.Equal(data, []byte{0x01}) {
			t.Errorf("Do = %#x % x %v", cc, data, err)
		}
	})
	t.Run("poll error", func(t *testing.T) {
		k := newFakeKernel()
		k.pollErr = []error{unix.EBADF}
		if _, _, err := k.device().Do(ctx, req); !errors.Is(err, unix.EBADF) {
			t.Errorf("Do error = %v, want EBADF", err)
		}
	})
	t.Run("send error", func(t *testing.T) {
		k := newFakeKernel()
		k.sendErr = unix.ENXIO
		if _, _, err := k.device().Do(ctx, req); !errors.Is(err, unix.ENXIO) || !strings.Contains(err.Error(), "send") {
			t.Errorf("Do error = %v, want send: ENXIO", err)
		}
	})
	t.Run("truncated response", func(t *testing.T) {
		k := newFakeKernel()
		k.onSend = func(k *fakeKernel, c sentCmd) {
			long := make([]byte, ipmiMaxMsgLength+1)
			k.queue = append(k.queue, kernelMsg{recvType: ipmiResponseRecvType, msgid: c.msgid + 100, data: long})
			respond(k, c, long...)
		}
		if _, _, err := k.device().Do(ctx, req); err == nil || !strings.Contains(err.Error(), "too long") {
			t.Errorf("Do error = %v, want too long", err)
		}
	})
	t.Run("empty response", func(t *testing.T) {
		k := newFakeKernel()
		k.onSend = func(k *fakeKernel, c sentCmd) { respond(k, c) }
		if _, _, err := k.device().Do(ctx, req); err == nil {
			t.Error("Do: no error for a response without a completion code")
		}
	})
	t.Run("data too long", func(t *testing.T) {
		k := newFakeKernel()
		long := Request{NetFn: netFnStorage, Cmd: cmdGetSDR, Data: make([]byte, ipmiMaxMsgLength+1)}
		if _, _, err := k.device().Do(ctx, long); err == nil {
			t.Error("Do: no error for too much data")
		}
		if len(k.sent) != 0 {
			t.Error("the request was sent")
		}
	})
	t.Run("canceled context", func(t *testing.T) {
		k := newFakeKernel()
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		k.onPoll = func(k *fakeKernel) {
			if len(k.polls) == 2 {
				cancel()
			}
		}
		if _, _, err := k.device().Do(cctx, req); !errors.Is(err, context.Canceled) {
			t.Errorf("Do error = %v, want context.Canceled", err)
		}
		if len(k.polls) != 3 {
			t.Errorf("%d polls, want 3", len(k.polls))
		}
		if _, _, err := k.device().Do(cctx, req); !errors.Is(err, context.Canceled) {
			t.Errorf("Do error = %v, want context.Canceled", err)
		}
	})
	t.Run("closed", func(t *testing.T) {
		k := newFakeKernel()
		d := k.device()
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
		if k.closes != 1 {
			t.Errorf("close called %d times, want 1", k.closes)
		}
		if _, _, err := d.Do(ctx, req); err == nil {
			t.Error("Do on a closed device: no error")
		}
	})
}

func TestOpenDeviceMissing(t *testing.T) {
	_, err := OpenDevice(t.TempDir() + "/ipmi0")
	if !errors.Is(err, unix.ENOENT) || !strings.Contains(err.Error(), "ipmi0") {
		t.Errorf("OpenDevice error = %v, want ENOENT with the path", err)
	}
}
