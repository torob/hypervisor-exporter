// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package perf

import (
	"math"
	"testing"
	"time"
)

func TestMaxSample(t *testing.T) {
	const minute = time.Minute
	tests := []struct {
		since, interval time.Duration
		want            int32
	}{
		{-time.Hour, minute, 2},
		{-time.Second, minute, 2},
		{0, minute, 2},
		{time.Second, minute, 3},
		{20 * time.Second, minute, 3},
		{21 * time.Second, minute, 4},
		{60 * time.Second, minute, 5},
		{61 * time.Second, minute, 6},
		{9 * minute, minute, 29},
		{9*minute + time.Second, minute, 30},
		{10 * minute, minute, 30},
		// After a long outage: at most 30 samples (10 minutes).
		{time.Hour, minute, 30},
		{24 * time.Hour, minute, 30},
		{time.Duration(math.MaxInt64), minute, 30},
		// A long read interval: the cap grows, so a normal read loses no
		// samples. 15 minutes = 45 samples, + 2.
		{15 * minute, 15 * minute, 47},
		{time.Hour, 15 * minute, 47},
		// The cap is at most 180 samples (1 hour, what ESXi keeps).
		{2 * time.Hour, 2 * time.Hour, 180},
		{time.Duration(math.MaxInt64), time.Duration(math.MaxInt64), 180},
		// A short or no read interval keeps the minimum cap.
		{time.Hour, 0, 30},
		{time.Hour, -time.Hour, 30},
	}
	for _, tc := range tests {
		if got := MaxSample(tc.since, tc.interval); got != tc.want {
			t.Errorf("MaxSample(%v, %v) = %d, want %d", tc.since, tc.interval, got, tc.want)
		}
	}
}

// Counter keys of the tests.
const (
	kRead   = 1 // numberReadAveraged
	kWrite  = 2 // numberWriteAveraged
	kRLat   = 3 // totalReadLatency
	kWLat   = 4 // totalWriteLatency
	kStage  = 5 // deviceLatency
	kOther  = 9
	tBase   = 1_700_000_000 // a multiple of 20
	devName = "naa.1"
)

// lat returns a latency series of the device devName.
func lat(conv Conv, key int32, values ...int64) Series {
	return Series{Counter: key, Instance: devName, Conv: conv, ReadOps: kRead, WriteOps: kWrite, Values: values}
}

func ser(conv Conv, key int32, inst string, values ...int64) Series {
	return Series{Counter: key, Instance: inst, Conv: conv, Values: values}
}

func ts(ticks ...int64) []int64 {
	out := make([]int64, len(ticks))
	for i, k := range ticks {
		out[i] = tBase + 20*k
	}
	return out
}

func TestConversions(t *testing.T) {
	// Each case: an earlier response with one sample at tick 0 (it makes
	// the state; the first response adds only its newest sample), then a
	// response with samples at ticks 1 and 2 that are both added.
	tests := []struct {
		name   string
		mhz    float64
		first  []Series // At tick 0.
		second []Series // At ticks 1 and 2.
		want   []float64
	}{
		{
			name:   "mhz",
			mhz:    2000,
			first:  []Series{ser(MHz, kOther, "", 1000)},
			second: []Series{ser(MHz, kOther, "", 500, 4000)},
			// 1000/2000*20 + 500/2000*20 + 4000/2000*20
			want: []float64{10 + 5 + 40},
		},
		{
			name:   "mhz without frequency adds nothing",
			first:  []Series{ser(MHz, kOther, "", 1000)},
			second: []Series{ser(MHz, kOther, "", 500, 4000)},
			want:   []float64{0},
		},
		{
			name:   "ms sum",
			first:  []Series{ser(MilliSum, kOther, "", 250)},
			second: []Series{ser(MilliSum, kOther, "", 1500, 0)},
			want:   []float64{0.25 + 1.5},
		},
		{
			name:   "count",
			first:  []Series{ser(Count, kOther, "vmnic0", 7)},
			second: []Series{ser(Count, kOther, "vmnic0", 3, 5)},
			want:   []float64{15},
		},
		{
			name:   "kbps",
			first:  []Series{ser(KBps, kOther, "", 1)},
			second: []Series{ser(KBps, kOther, "", 2, 3)},
			want:   []float64{(1 + 2 + 3) * 1024 * 20},
		},
		{
			name:   "rate",
			first:  []Series{ser(Rate, kRead, devName, 4)},
			second: []Series{ser(Rate, kRead, devName, 5, 6)},
			want:   []float64{(4 + 5 + 6) * 20},
		},
		{
			name: "read latency uses the read ops of the same sample",
			first: []Series{
				ser(Rate, kRead, devName, 10),
				lat(ReadLatency, kRLat, 2),
			},
			second: []Series{
				ser(Rate, kRead, devName, 1, 3),
				lat(ReadLatency, kRLat, 5, 7),
			},
			want: []float64{
				(10 + 1 + 3) * 20,
				// ms * ops/s * 20 s / 1000
				(2*10*20 + 5*1*20 + 7*3*20) / 1000.0,
			},
		},
		{
			name: "write latency uses the write ops, not the read ops",
			first: []Series{
				ser(Rate, kRead, devName, 100),
				ser(Rate, kWrite, devName, 10),
				lat(WriteLatency, kWLat, 2),
			},
			second: []Series{
				ser(Rate, kRead, devName, 100, 100),
				ser(Rate, kWrite, devName, 1, 3),
				lat(WriteLatency, kWLat, 5, 7),
			},
			want: []float64{
				300 * 20,
				14 * 20,
				(2*10*20 + 5*1*20 + 7*3*20) / 1000.0,
			},
		},
		{
			name: "latency of another instance is not used",
			first: []Series{
				ser(Rate, kRead, "naa.2", 10),
				lat(ReadLatency, kRLat, 2),
			},
			second: []Series{
				ser(Rate, kRead, "naa.2", 1, 3),
				lat(ReadLatency, kRLat, 5, 7),
			},
			want: []float64{14 * 20, 0},
		},
		{
			name:   "latency with missing ops counts 0",
			first:  []Series{lat(ReadLatency, kRLat, 2)},
			second: []Series{lat(ReadLatency, kRLat, 5, 7)},
			want:   []float64{0},
		},
		{
			name: "latency with ops of -1 counts 0 for that sample",
			first: []Series{
				ser(Rate, kRead, devName, -1),
				lat(ReadLatency, kRLat, 2),
			},
			second: []Series{
				ser(Rate, kRead, devName, -1, 3),
				lat(ReadLatency, kRLat, 5, 7),
			},
			want: []float64{3 * 20, 7 * 3 * 20 / 1000.0},
		},
		{
			name: "stage latency uses read and write ops",
			first: []Series{
				ser(Rate, kRead, devName, 1),
				ser(Rate, kWrite, devName, 2),
				lat(StageLatency, kStage, 10),
			},
			second: []Series{
				ser(Rate, kRead, devName, 3, 0),
				ser(Rate, kWrite, devName, 4, 5),
				lat(StageLatency, kStage, 2, 1),
			},
			want: []float64{
				4 * 20,
				11 * 20,
				(10*(1+2)*20 + 2*(3+4)*20 + 1*(0+5)*20) / 1000.0,
			},
		},
		{
			name: "stage latency with only write ops",
			first: []Series{
				ser(Rate, kWrite, devName, 2),
				lat(StageLatency, kStage, 10),
			},
			second: []Series{
				ser(Rate, kWrite, devName, 4, 5),
				lat(StageLatency, kStage, 2, 1),
			},
			want: []float64{11 * 20, (10*2*20 + 2*4*20 + 1*5*20) / 1000.0},
		},
		{
			name:   "gauge kb uses the newest sample",
			first:  []Series{ser(GaugeKB, kOther, "", 1)},
			second: []Series{ser(GaugeKB, kOther, "", 2, 3)},
			want:   []float64{3 * 1024},
		},
		{
			name:   "gauge uses the newest sample that is not -1",
			first:  []Series{ser(Gauge, kOther, "", 1)},
			second: []Series{ser(Gauge, kOther, "", 2, -1)},
			want:   []float64{2},
		},
		{
			name:   "gauge with only -1 has no value",
			first:  []Series{ser(Gauge, kOther, "", 1)},
			second: []Series{ser(Gauge, kOther, "", -1, -1)},
			want:   []float64{math.NaN()},
		},
		{
			name:   "counter: -1 is not added",
			first:  []Series{ser(Count, kOther, "", 7)},
			second: []Series{ser(Count, kOther, "", -1, 5)},
			want:   []float64{12},
		},
		{
			name:   "counter: total 0 has a value",
			first:  []Series{ser(Count, kOther, "", 0)},
			second: []Series{ser(Count, kOther, "", 0, 0)},
			want:   []float64{0},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var s State
			s.Begin()
			s.Update("host-1", ts(0), tc.first, tc.mhz, nil)
			s.End()
			s.Begin()
			got := s.Update("host-1", ts(1, 2), tc.second, tc.mhz, nil)
			s.End()
			checkValues(t, got, tc.want)
		})
	}
}

func checkValues(t *testing.T, got, want []float64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d values %v, want %d values %v", len(got), got, len(want), want)
	}
	for i := range want {
		if math.IsNaN(want[i]) && math.IsNaN(got[i]) {
			continue
		}
		if math.Abs(got[i]-want[i]) > 1e-9*math.Max(1, math.Abs(want[i])) {
			t.Errorf("value %d = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestFirstRead(t *testing.T) {
	tests := []struct {
		name   string
		times  []int64
		values []int64
		want   float64
		newest int64
	}{
		{"oldest first", ts(0, 1, 2), []int64{1, 2, 3}, 3, tBase + 40},
		{"newest first", ts(2, 1, 0), []int64{3, 2, 1}, 3, tBase + 40},
		{"mixed order", ts(1, 2, 0), []int64{2, 3, 1}, 3, tBase + 40},
		{"newest is -1", ts(0, 1, 2), []int64{1, 2, -1}, 0, tBase + 40},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var s State
			s.Begin()
			got := s.Update("vm-1", tc.times, []Series{ser(Count, kOther, "", tc.values...)}, 0, nil)
			s.End()
			checkValues(t, got, []float64{tc.want})
			if n, ok := s.Newest("vm-1"); !ok || n != tc.newest {
				t.Errorf("Newest = %d, %v, want %d", n, ok, tc.newest)
			}
		})
	}
}

func TestSampleOrderAndOverlap(t *testing.T) {
	var s State
	read := func(times []int64, values ...int64) float64 {
		t.Helper()
		s.Begin()
		out := s.Update("vm-1", times, []Series{ser(Count, kOther, "4000", values...)}, 0, nil)
		s.End()
		return out[0]
	}
	if got := read(ts(0, 1), 100, 1); got != 1 {
		t.Fatalf("first read = %v, want 1", got)
	}
	// Newest first, with an overlap at tick 1: only ticks 2 and 3 count.
	if got := read(ts(3, 2, 1), 30, 20, 100); got != 51 {
		t.Fatalf("second read = %v, want 51", got)
	}
	// Mixed order with -1 at the newest time: the time is handled.
	if got := read(ts(4, 5, 3), 4, -1, 100); got != 55 {
		t.Fatalf("third read = %v, want 55", got)
	}
	// A late value for tick 5 is not added again.
	if got := read(ts(5, 6), 1000, 6); got != 61 {
		t.Fatalf("fourth read = %v, want 61", got)
	}
	// No new sample: the total stays.
	if got := read(ts(5, 6), 1000, 1000); got != 61 {
		t.Fatalf("fifth read = %v, want 61", got)
	}
	if n, _ := s.Newest("vm-1"); n != tBase+6*20 {
		t.Fatalf("Newest = %d, want %d", n, tBase+6*20)
	}
}

func TestKeyDeletion(t *testing.T) {
	var s State
	s.Begin()
	s.Update("host-1", ts(0), []Series{
		ser(Count, kOther, "vmnic0", 1),
		ser(Count, kOther, "vmnic1", 1),
	}, 0, nil)
	s.Update("vm-1", ts(0), []Series{ser(Count, kOther, "", 1)}, 0, nil)
	s.End()
	if s.Len() != 3 {
		t.Fatalf("Len = %d, want 3", s.Len())
	}

	// vmnic1 and vm-1 are not in the next response.
	s.Begin()
	got := s.Update("host-1", ts(1), []Series{ser(Count, kOther, "vmnic0", 2)}, 0, nil)
	s.End()
	checkValues(t, got, []float64{3})
	if s.Len() != 1 {
		t.Fatalf("Len = %d, want 1", s.Len())
	}
	if _, ok := s.Newest("vm-1"); ok {
		t.Fatal("vm-1 still has state")
	}

	// vmnic1 comes back: it starts again with only the newest sample.
	s.Begin()
	got = s.Update("host-1", ts(2, 3), []Series{
		ser(Count, kOther, "vmnic0", 5, 5),
		ser(Count, kOther, "vmnic1", 50, 7),
	}, 0, nil)
	s.End()
	checkValues(t, got, []float64{13, 7})
}

func TestStateKeyHasEntityCounterInstance(t *testing.T) {
	var s State
	s.Begin()
	s.Update("vm-1", ts(0), []Series{ser(Count, 1, "", 1), ser(Count, 2, "", 10), ser(Count, 1, "x", 100)}, 0, nil)
	s.Update("vm-2", ts(0), []Series{ser(Count, 1, "", 1000)}, 0, nil)
	s.End()
	s.Begin()
	a := s.Update("vm-1", ts(1), []Series{ser(Count, 1, "", 1), ser(Count, 2, "", 1), ser(Count, 1, "x", 1)}, 0, nil)
	b := s.Update("vm-2", ts(1), []Series{ser(Count, 1, "", 1)}, 0, nil)
	s.End()
	checkValues(t, a, []float64{2, 11, 101})
	checkValues(t, b, []float64{1001})
}

func TestEmptyAndShortSeries(t *testing.T) {
	var s State
	s.Begin()
	got := s.Update("vm-1", nil, []Series{ser(Count, kOther, ""), ser(Gauge, kOther, "")}, 0, nil)
	s.End()
	checkValues(t, got, []float64{math.NaN(), math.NaN()})
	if s.Len() != 0 {
		t.Fatalf("Len = %d, want 0", s.Len())
	}

	// More times than values: the extra times are ignored.
	s.Begin()
	got = s.Update("vm-1", ts(0, 1, 2), []Series{ser(Count, kOther, "", 1, 2)}, 0, nil)
	s.End()
	checkValues(t, got, []float64{2})
}

func TestStart(t *testing.T) {
	var s State
	read := func(times []int64, values ...int64) float64 {
		t.Helper()
		s.Begin()
		got := s.Update("host-1", times, []Series{ser(Start, kOther, "", values...)}, 0, nil)
		s.End()
		return got[0]
	}
	boot := float64(tBase - 1000)
	tol := int64(StartTolerance.Seconds())

	// The newest sample that is not -1, also when the times are not in
	// order: tick 1, uptime 1020.
	if got := read(ts(1, 0, 2), 1020, 1000, -1); got != boot {
		t.Fatalf("first read = %v, want %v", got, boot)
	}
	// The uptime is some seconds off: the start time stays.
	if got := read(ts(3), 1060-3); got != boot {
		t.Fatalf("3 s off = %v, want %v", got, boot)
	}
	// Only -1: no value, but the state stays.
	if got := read(ts(4), -1); !math.IsNaN(got) {
		t.Fatalf("only -1 = %v, want NaN", got)
	}
	if s.Len() != 1 {
		t.Fatalf("Len = %d, want 1", s.Len())
	}
	// Exactly StartTolerance off: the start time stays.
	if got := read(ts(5), 1100+tol); got != boot {
		t.Fatalf("StartTolerance off = %v, want %v", got, boot)
	}
	// More than StartTolerance off (a clock step): the new start time.
	if got := read(ts(6), 1120+tol+1); got != boot-float64(tol+1) {
		t.Fatalf("clock step = %v, want %v", got, boot-float64(tol+1))
	}
	// A reboot: the uptime starts again.
	if got := read(ts(7), 30); got != float64(tBase+7*20-30) {
		t.Fatalf("reboot = %v, want %v", got, float64(tBase+7*20-30))
	}

	// The series is not in the response: its state is deleted, and the
	// next value is the new start time without the earlier one.
	s.Begin()
	s.End()
	if s.Len() != 0 {
		t.Fatalf("Len = %d, want 0", s.Len())
	}
	if got := read(ts(8), 52); got != float64(tBase+8*20-52) {
		t.Fatalf("after deletion = %v, want %v", got, float64(tBase+8*20-52))
	}
}

func TestStartIsNotGauge(t *testing.T) {
	if Start.IsGauge() {
		t.Fatal("Start.IsGauge() = true")
	}
}

func TestUpdateWithoutBegin(t *testing.T) {
	var s State
	got := s.Update("vm-1", ts(0), []Series{ser(Count, kOther, "", 4)}, 0, nil)
	checkValues(t, got, []float64{4})
}

func BenchmarkUpdate(b *testing.B) {
	// One host response: 40 VMs with 30 series each.
	series := make([]Series, 30)
	for i := range series {
		series[i] = Series{Counter: int32(i + 1), Instance: "", Conv: Count, Values: []int64{1, 2, 3, 4}}
	}
	ids := make([]string, 40)
	for i := range ids {
		ids[i] = "vm-" + string(rune('a'+i%26)) + string(rune('a'+i/26))
	}
	var s State
	var out []float64
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		times := ts(int64(i), int64(i+1), int64(i+2), int64(i+3))
		s.Begin()
		for _, id := range ids {
			out = s.Update(id, times, series, 2000, out)
		}
		s.End()
	}
}
