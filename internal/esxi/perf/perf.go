// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

// Package perf converts ESXi realtime performance samples to counters and
// gauges. A State keeps the counter totals of one host between reads.
//
// ESXi gives one realtime sample every 20 s. Most samples are an average or a
// sum for those 20 s. State adds each new sample to a counter, so that rate()
// works on the result. State also keeps the start times that it calculates
// from uptime samples (Start), so that they do not change at each read.
package perf

import (
	"math"
	"time"
)

// Interval is the ESXi realtime sample interval.
const Interval = 20 * time.Second

// interval is Interval in seconds, as a factor.
const interval = 20

// StartTolerance is the largest change of a Start result that State
// ignores. The sample time and the uptime value of one sample can differ by
// some seconds from the real time of the sample, thus each read can give a
// slightly different start time. A reboot changes the start time by more
// than the uptime before the reboot.
const StartTolerance = 60 * time.Second

// The limits of the maxSample cap. The cap is 30 samples (10 minutes), or
// more for a long read interval, so that a normal read never loses samples.
// ESXi keeps 180 samples (1 h). After a long outage the counters do not add
// the samples that are older than the cap. This keeps each read small, also
// when reads fail for a long time.
const (
	minCap = 30
	maxCap = 180
)

// MaxSample returns the maxSample value of a query: min(cap, ceil(since /
// 20 s) + 2), with cap = ceil(readInterval / 20 s) + 2, at least 30 and at
// most 180. since is the time on the local clock since the last QueryPerf
// call that worked, or the read interval for an entity without state. The
// sample times come from the ESXi clock, so they are not used here. The +2
// covers the time until ESXi has the newest sample. A since of 0 or less
// gives 2.
func MaxSample(since, readInterval time.Duration) int32 {
	limit := min(max(samples(readInterval), minCap), maxCap)
	return int32(min(samples(since), limit))
}

// samples returns ceil(d / 20 s) + 2, without overflow.
func samples(d time.Duration) int64 {
	if d >= maxCap*Interval {
		return maxCap + 2
	}
	return int64((max(d, 0)+Interval-1)/Interval) + 2
}

// Conv is the conversion of one counter series.
type Conv uint8

// The conversions. The counter conversions add each new sample to a total;
// the gauge conversions use the newest sample that is not -1.
const (
	// MHz is an average MHz value: value / host MHz * 20 seconds.
	MHz Conv = iota + 1
	// MilliSum is a sum in milliseconds: value / 1000 seconds.
	MilliSum
	// Count is a sum of a count: value.
	Count
	// KBps is an average rate in KBps: value * 1024 * 20 bytes.
	KBps
	// Rate is an average count per second: value * 20.
	Rate
	// ReadLatency is a read latency in ms: value * read ops / 1000 seconds.
	ReadLatency
	// WriteLatency is a write latency in ms: value * write ops / 1000 seconds.
	WriteLatency
	// StageLatency is a latency in ms of all operations: value * (read ops +
	// write ops) / 1000 seconds.
	StageLatency
	// GaugeKB is a gauge in KB: value * 1024 bytes.
	GaugeKB
	// Gauge is a gauge with no conversion.
	Gauge
	// Start is a time in seconds since a start, for example an uptime. The
	// result is a Unix time: the time of the newest sample that is not -1,
	// minus its value. If the result differs from the earlier result of the
	// same key by StartTolerance or less, State keeps the earlier result.
	Start
)

// IsGauge reports whether c is a gauge conversion. Start is not a gauge
// conversion: it keeps state.
func (c Conv) IsGauge() bool { return c == GaugeKB || c == Gauge }

// Series is one counter series of one entity.
type Series struct {
	Counter  int32 // Counter key.
	Instance string
	Conv     Conv
	// ReadOps and WriteOps are the counter keys of the read and write
	// operations per second (numberReadAveraged, numberWriteAveraged) of the
	// same group. Only the latency conversions use them. "ops in the sample"
	// is the value of the series with this key and the same instance, at the
	// same sample time, * 20. A missing value or -1 counts as 0.
	ReadOps, WriteOps int32
	// Values holds one value for each sample time. -1 means no data.
	Values []int64
}

// Key identifies the state of one counter series.
type Key struct {
	Entity   string
	Counter  int32
	Instance string
}

type total struct {
	last  int64 // Unix time of the newest sample that was handled.
	value float64
	gen   uint32
}

type entity struct {
	newest int64 // Unix time of the newest sample of the entity.
	gen    uint32
}

// State keeps the counter totals of one host. The zero value is ready to
// use. A State is not safe for concurrent use.
//
// Use it in this order for each QueryPerf response: Begin, Update for each
// entity, End.
type State struct {
	totals   map[Key]*total
	entities map[string]*entity
	gen      uint32
}

// Begin starts a new response.
func (s *State) Begin() {
	if s.totals == nil {
		s.totals = make(map[Key]*total)
		s.entities = make(map[string]*entity)
	}
	s.gen++
}

// End deletes the state of each series and entity that was not in the
// response since Begin.
func (s *State) End() {
	for k, t := range s.totals {
		if t.gen != s.gen {
			delete(s.totals, k)
		}
	}
	for k, e := range s.entities {
		if e.gen != s.gen {
			delete(s.entities, k)
		}
	}
}

// Newest returns the Unix time of the newest sample of the entity in the
// earlier responses. ok is false if the State has no sample of the entity.
func (s *State) Newest(entityID string) (unix int64, ok bool) {
	e, ok := s.entities[entityID]
	if !ok {
		return 0, false
	}
	return e.newest, true
}

// Len returns the number of counter and Start series in the state.
func (s *State) Len() int { return len(s.totals) }

// Update adds the samples of one entity. times holds the sample times in
// Unix seconds, in the order of the values of each series; the order of the
// times can be any order. mhz is the CPU frequency of the host (for MHz).
//
// Update returns out with one value for each series. The value is NaN if
// the series has no value: a gauge or a Start series without a sample that
// is not -1, or a counter without samples. A counter has a value also when
// its total is 0.
//
// On the first response that has a counter series, Update adds only the
// newest sample. Later, it adds each sample that is newer than the newest
// sample that it handled before. A value of -1 is not added, but its time
// counts as handled.
func (s *State) Update(entityID string, times []int64, series []Series, mhz float64, out []float64) []float64 {
	if s.totals == nil {
		s.Begin()
	}
	out = out[:0]
	if len(times) > 0 {
		newest := times[0]
		for _, t := range times[1:] {
			newest = max(newest, t)
		}
		e := s.entities[entityID]
		if e == nil {
			e = &entity{newest: newest}
			s.entities[entityID] = e
		}
		e.newest = max(e.newest, newest)
		e.gen = s.gen
	}
	for i := range series {
		out = append(out, s.update(entityID, times, series, i, mhz))
	}
	return out
}

func (s *State) update(entityID string, times []int64, series []Series, i int, mhz float64) float64 {
	sr := &series[i]
	n := min(len(times), len(sr.Values))
	if sr.Conv.IsGauge() {
		return gauge(times[:n], sr)
	}
	k := Key{Entity: entityID, Counter: sr.Counter, Instance: sr.Instance}
	if sr.Conv == Start {
		return s.start(k, times[:n], sr)
	}
	t := s.totals[k]
	if t == nil {
		if n == 0 {
			return math.NaN()
		}
		// First response: add only the newest sample.
		j := 0
		for x := 1; x < n; x++ {
			if times[x] > times[j] {
				j = x
			}
		}
		t = &total{last: times[j]}
		if sr.Values[j] != -1 {
			t.value = convert(series, i, j, mhz)
		}
		s.totals[k] = t
	} else {
		last := t.last
		for j := range n {
			if times[j] <= last {
				continue
			}
			t.last = max(t.last, times[j])
			if sr.Values[j] != -1 {
				t.value += convert(series, i, j, mhz)
			}
		}
	}
	t.gen = s.gen
	return t.value
}

// newest returns the index of the newest sample that is not -1, or -1.
func newest(times []int64, sr *Series) int {
	j := -1
	for x, t := range times {
		if sr.Values[x] == -1 {
			continue
		}
		if j < 0 || t > times[j] {
			j = x
		}
	}
	return j
}

// gauge returns the newest value that is not -1, or NaN.
func gauge(times []int64, sr *Series) float64 {
	j := newest(times, sr)
	if j < 0 {
		return math.NaN()
	}
	v := float64(sr.Values[j])
	if sr.Conv == GaugeKB {
		v *= 1024
	}
	return v
}

// start returns the start time of a Start series: the time of the newest
// sample that is not -1, minus its value. It returns the earlier start time
// of the key if the new one differs from it by StartTolerance or less. A
// series without a sample that is not -1 gives NaN, but keeps the state of
// the key.
func (s *State) start(k Key, times []int64, sr *Series) float64 {
	t := s.totals[k]
	if t != nil {
		t.gen = s.gen
	}
	j := newest(times, sr)
	if j < 0 {
		return math.NaN()
	}
	v := float64(times[j] - sr.Values[j])
	switch {
	case t == nil:
		s.totals[k] = &total{value: v, gen: s.gen}
	case math.Abs(v-t.value) <= StartTolerance.Seconds():
		v = t.value
	default:
		t.value = v
	}
	return v
}

// convert returns the amount that sample j of series[i] adds to the total.
func convert(series []Series, i, j int, mhz float64) float64 {
	sr := &series[i]
	v := float64(sr.Values[j])
	switch sr.Conv {
	case MHz:
		if mhz <= 0 {
			return 0
		}
		return v / mhz * interval
	case MilliSum:
		return v / 1000
	case Count:
		return v
	case KBps:
		return v * 1024 * interval
	case Rate:
		return v * interval
	case ReadLatency:
		return v * ops(series, sr.ReadOps, sr.Instance, j) / 1000
	case WriteLatency:
		return v * ops(series, sr.WriteOps, sr.Instance, j) / 1000
	case StageLatency:
		return v * (ops(series, sr.ReadOps, sr.Instance, j) + ops(series, sr.WriteOps, sr.Instance, j)) / 1000
	}
	return 0
}

// ops returns the operations in sample j of the series with the counter key
// and the instance: the ops per second * 20. A missing value or -1 gives 0.
func ops(series []Series, counter int32, instance string, j int) float64 {
	for x := range series {
		sr := &series[x]
		if sr.Counter != counter || sr.Instance != instance {
			continue
		}
		if j >= len(sr.Values) || sr.Values[j] == -1 {
			return 0
		}
		return float64(sr.Values[j]) * interval
	}
	return 0
}
