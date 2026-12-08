// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/torob/hypervisor-exporter/internal/metric"
)

// keepIntervals is the number of intervals that the samples of the last good
// read stay after its end, if the reads after it fail.
const keepIntervals = 3

// stopWait is how long a read waits for the reader after the read context
// ended (the Timeout, or the context of Run or ReadOnce). A reader that
// follows its context returns in this time, and the loop records the error
// of the reader. A reader that does not return in this time (for example a
// read that is blocked in a system call on a hung FUSE mount) is left
// behind: the loop stops to wait for it, and discards its result when it
// returns.
const stopWait = time.Second

// errBusy is the error of a read that cannot start because the reader of an
// earlier read did not return yet.
var errBusy = errors.New("an earlier read still runs")

// Limiter limits the number of reads that run at the same time. Loops that
// use the same Limiter share the limit (esxi.concurrency). A nil *Limiter
// gives no limit.
//
// A read gives back its place when the loop stops to wait for it. A reader
// that the loop left behind (see Options.Timeout) does not keep a place, so
// one hung host does not block the reads of the other hosts. Its loop
// starts no new read until that reader returns, so each loop has at most one
// reader that runs.
type Limiter struct {
	sem chan struct{}
}

// NewLimiter returns a Limiter that lets n reads run at the same time. A
// value below 1 counts as 1.
func NewLimiter(n int) *Limiter {
	return &Limiter{sem: make(chan struct{}, max(n, 1))}
}

func (l *Limiter) acquire(ctx context.Context) error {
	if l == nil || ctx.Err() != nil {
		return ctx.Err()
	}
	select {
	case l.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *Limiter) release() {
	if l != nil {
		<-l.sem
	}
}

// Options configures a Loop.
type Options struct {
	// Host and Collector are the label values of the
	// hypervisor_collector_* series.
	Host      string
	Collector string
	// Interval is the time between the starts of two reads. It also sets
	// how long the samples of the last good read stay if the reads after it
	// fail: until 3 intervals after its end. If it is not positive, Run
	// reads only one time.
	Interval time.Duration
	// Timeout is the time limit of one read. Zero: no limit. If the reader
	// does not return within 1 s after the limit (it does not follow its
	// context), the loop records a failed read with the error "timeout
	// after <Timeout>: reader did not return" and the duration Timeout, and
	// leaves the reader behind. The loop is busy until that reader returns:
	// Run skips the reads that are due, and ReadOnce fails. The result of
	// that reader is discarded.
	Timeout time.Duration
	// Limiter, if not nil, limits the reads that run at the same time. The
	// wait for the Limiter is not part of the read duration or the timeout.
	Limiter *Limiter
	// Extra, if not nil, returns samples that each result gets, also
	// before the first read and after a failed read (for example
	// hypervisor_esxi_login_backoff). It is called each time the result
	// changes: in New, at the end of each read, and when old samples are
	// deleted. It must not call the Loop.
	Extra func() []metric.Sample
	// OnRead, if not nil, is called after each read result is recorded in
	// Result: a good read, a failed read or a timeout. It is not called for
	// a read that the context of Run or ReadOnce stopped. It is called from
	// the goroutine of the read (the read goroutine of Run, or the caller
	// of ReadOnce). It must not block and must not call Run or ReadOnce;
	// it can call Result.
	OnRead func()
	// Logger gets the log of the loop. Nil: no log.
	Logger *slog.Logger
}

// Loop runs one Reader at a fixed interval and keeps its last result.
//
// After each read, the loop sorts the samples one time (metric.NewResult)
// and adds the hypervisor_collector_* series and the Extra samples. If a read
// fails, the result keeps the samples of the last good read until 3
// intervals after the end of that read.
type Loop struct {
	r   Reader
	opt Options
	log *slog.Logger

	result atomic.Pointer[metric.Result]

	// busy is true from the start of a read until its reader returns, also
	// after the loop stopped to wait for that reader. Only one read runs at
	// a time.
	busy atomic.Bool

	mu       sync.Mutex    // Guards the fields below.
	good     metric.Result // Samples of the last good read; nil after they expire.
	goodEnd  time.Time     // End of the last good read; zero before it.
	expiry   *time.Timer   // Deletes good at goodEnd + 3 intervals; nil before the first good read.
	done     bool          // A read was recorded.
	success  bool          // The last recorded read worked.
	duration time.Duration // Duration of the last recorded read.
	lastErr  string        // Error text of the last read if it failed.
}

// New returns a Loop that reads r. Call Run or ReadOnce to read.
func New(r Reader, opt Options) *Loop {
	log := opt.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	l := &Loop{
		r:   r,
		opt: opt,
		log: log.With("host", opt.Host, "collector", opt.Collector),
	}
	l.mu.Lock()
	l.publish()
	l.mu.Unlock()
	return l
}

// Run reads at once, then every Interval, until ctx ends. If a read is
// still busy when the next one is due, Run skips that read; a read is busy
// until its reader returns (see Options.Timeout). When ctx ends, Run stops
// the active read and returns when the reader returns, or 1 s after the end
// of ctx if the reader does not return (the reader is left behind). Do not
// call Run two times at the same time.
func (l *Loop) Run(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	done := make(chan struct{}, 1)
	start := func() {
		go func() {
			_ = l.read(ctx) // read logs the error.
			done <- struct{}{}
		}()
	}
	var tick <-chan time.Time // Nil: no more reads.
	if l.opt.Interval > 0 {
		t := time.NewTicker(l.opt.Interval)
		defer t.Stop()
		tick = t.C
	}
	start()
	running := true // A read of Run did not return yet.
	for {
		select {
		case <-ctx.Done():
			if running {
				<-done
			}
			return
		case <-done:
			running = false
		case <-tick:
			if !running && !l.busy.Load() {
				running = true
				start()
				continue
			}
			l.log.Debug("read skipped: the last read is still busy")
			l.expireNow()
		}
	}
}

// ReadOnce reads one time now and records the result, as Run does. It
// returns the error of the read. If ctx ends before the read starts, or the
// read fails because ctx ended, ReadOnce records nothing and returns the
// error of ctx. If the reader of an earlier read did not return yet (see
// Options.Timeout), ReadOnce records nothing and fails at once.
func (l *Loop) ReadOnce(ctx context.Context) error {
	return l.read(ctx)
}

// Result returns the last result, sorted by metric name. It is safe for
// concurrent use and does not copy: do not change the returned samples.
// Before the first read, it has only the Extra samples.
func (l *Loop) Result() metric.Result {
	return *l.result.Load()
}

// read runs one read and records its result. It returns the error of the
// read, errBusy if the reader of an earlier read did not return yet, or the
// error of ctx if ctx ended.
func (l *Loop) read(ctx context.Context) error {
	if !l.busy.CompareAndSwap(false, true) {
		return errBusy
	}
	if err := l.opt.Limiter.acquire(ctx); err != nil {
		l.busy.Store(false)
		return err
	}
	start := time.Now()
	samples, end, err := l.call(ctx) // Clears l.busy when the reader returns.
	// Give back the place also if the reader was left behind: see Limiter.
	l.opt.Limiter.release()
	if err != nil && ctx.Err() != nil {
		// The loop stops: this read says nothing about the host.
		l.log.Debug("read stopped", "error", err)
		return ctx.Err()
	}
	l.record(samples, err, end.Sub(start), end)
	if l.opt.OnRead != nil {
		l.opt.OnRead()
	}
	return err
}

// readResult is the result of one call of the reader.
type readResult struct {
	samples []metric.Sample
	err     error
}

// call calls the reader in a new goroutine with the time limit, and returns
// its samples and error and the end of the read. If the read context ends
// and the reader does not return within stopWait, call leaves the reader
// behind and returns at once: the error is a timeout error, or wraps the
// error of ctx if ctx ended, and the end is the end of the read context.
//
// call clears l.busy when the reader returned. For a reader that was left
// behind, the goroutine of the reader clears it when the reader returns.
func (l *Loop) call(ctx context.Context) (samples []metric.Sample, end time.Time, err error) {
	rctx, cancel := ctx, context.CancelFunc(func() {})
	if l.opt.Timeout > 0 {
		rctx, cancel = context.WithTimeout(ctx, l.opt.Timeout)
	}
	defer cancel()
	// results has no buffer: the handoff tells who clears l.busy.
	results := make(chan readResult)
	left := make(chan struct{}) // Closed when call stops to wait.
	go func() {
		start := time.Now()
		var res readResult
		res.samples, res.err = l.safeRead(rctx)
		select {
		case results <- res:
		case <-left:
			l.log.Info("reader returned after the loop stopped to wait, result discarded",
				"after", time.Since(start), "error", res.err)
			l.busy.Store(false)
		}
	}()
	var res readResult
	select {
	case res = <-results:
	case <-rctx.Done():
		end = time.Now()
		t := time.NewTimer(stopWait)
		defer t.Stop()
		select {
		case res = <-results:
		case <-t.C:
			close(left)
			if ctx.Err() != nil {
				return nil, end, fmt.Errorf("%w: reader did not return", ctx.Err())
			}
			return nil, end, fmt.Errorf("timeout after %s: reader did not return", l.opt.Timeout)
		}
	}
	l.busy.Store(false)
	if res.err != nil && errors.Is(rctx.Err(), context.DeadlineExceeded) {
		res.err = fmt.Errorf("timeout after %s: %w", l.opt.Timeout, res.err)
	}
	return res.samples, time.Now(), res.err
}

// safeRead calls the reader, and changes a panic of the reader to an error.
func (l *Loop) safeRead(ctx context.Context) (samples []metric.Sample, err error) {
	defer func() {
		if p := recover(); p != nil {
			l.log.Error("reader panic", "panic", p, "stack", string(debug.Stack()))
			samples, err = nil, fmt.Errorf("reader panic: %v", p)
		}
	}()
	return l.r.Read(ctx)
}

func (l *Loop) record(samples []metric.Sample, err error, d time.Duration, end time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.done, l.success, l.duration = true, err == nil, d
	if err == nil {
		res, errs := metric.NewResult(samples)
		if len(errs) > 0 {
			l.log.Error("invalid samples removed", "count", len(errs), "error", errs[0])
		}
		if l.lastErr != "" {
			l.log.Info("read works again")
		}
		l.good, l.goodEnd, l.lastErr = res, end, ""
		l.armExpiry()
		l.log.Debug("read done", "duration", d, "samples", len(res))
	} else {
		msg := err.Error()
		level := slog.LevelWarn
		if msg == l.lastErr {
			level = slog.LevelDebug
		}
		l.log.Log(context.Background(), level, "read failed", "error", msg, "duration", d)
		l.lastErr = msg
		l.expire(end)
	}
	l.publish()
}

// armExpiry sets the timer that deletes the samples of the last good read
// 3 intervals after its end. l.mu must be held.
func (l *Loop) armExpiry() {
	if l.opt.Interval <= 0 || len(l.good) == 0 {
		return
	}
	d := time.Until(l.goodEnd.Add(keepIntervals * l.opt.Interval))
	if l.expiry == nil {
		l.expiry = time.AfterFunc(d, l.expireNow)
		return
	}
	l.expiry.Reset(d)
}

// expireNow deletes the samples of the last good read if they are too old,
// and publishes the new result.
func (l *Loop) expireNow() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.expire(time.Now()) {
		l.publish()
	}
}

// expire deletes the samples of the last good read if they are too old at
// time now. It returns true if it deleted them. l.mu must be held.
func (l *Loop) expire(now time.Time) bool {
	if len(l.good) == 0 || now.Sub(l.goodEnd) < keepIntervals*l.opt.Interval {
		return false
	}
	l.good = nil
	l.log.Info("samples of the last good read deleted", "last_success", l.goodEnd)
	return true
}

// publish makes the result from the state. l.mu must be held.
func (l *Loop) publish() {
	var extra []metric.Sample
	if l.opt.Extra != nil {
		extra = l.opt.Extra()
	}
	tail := make([]metric.Sample, 0, 3+len(extra))
	if l.done {
		host, coll := l.opt.Host, l.opt.Collector
		success := 0.0
		if l.success {
			success = 1
		}
		tail = append(tail,
			metric.CollectorSuccess.New(success, host, coll),
			metric.CollectorDurationSeconds.New(l.duration.Seconds(), host, coll))
		if !l.goodEnd.IsZero() {
			ts := float64(l.goodEnd.UnixMilli()) / 1000
			tail = append(tail, metric.CollectorLastSuccessTimestampSeconds.New(ts, host, coll))
		}
	}
	tail = append(tail, extra...)
	res, errs := metric.NewResult(tail)
	if len(errs) > 0 {
		l.log.Error("invalid extra samples removed", "count", len(errs), "error", errs[0])
	}
	out := merge(l.good, res)
	l.result.Store(&out)
}

// merge merges two sorted results into a new one. For the same name, the
// samples of a come first. It does not copy if a or b is empty.
func merge(a, b metric.Result) metric.Result {
	switch {
	case len(a) == 0:
		return b
	case len(b) == 0:
		return a
	}
	out := make(metric.Result, 0, len(a)+len(b))
	for len(a) > 0 && len(b) > 0 {
		if b[0].Desc.Name < a[0].Desc.Name {
			out = append(out, b[0])
			b = b[1:]
		} else {
			out = append(out, a[0])
			a = a[1:]
		}
	}
	out = append(out, a...)
	return append(out, b...)
}
