// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/torob/hypervisor-exporter/internal/metric"
)

// The tests run in a synctest bubble: time is a fake clock that moves only
// when all goroutines of the test wait. The clock starts at
// 2000-01-01 00:00:00 UTC (Unix time 946684800).

const host = "pve01"

// readFunc is one read of fakeReader. n is the number of the read, from 1.
type readFunc func(ctx context.Context, n int) ([]metric.Sample, error)

// fakeReader is a Reader that calls fn and records the start time of each
// read.
type fakeReader struct {
	fn readFunc

	mu      sync.Mutex
	starts  []time.Duration // Since the start of the test.
	t0      time.Time
	active  int
	maxBusy int
}

func newFakeReader(fn readFunc) *fakeReader {
	return &fakeReader{fn: fn, t0: time.Now()}
}

func (r *fakeReader) Read(ctx context.Context) ([]metric.Sample, error) {
	r.mu.Lock()
	r.starts = append(r.starts, time.Since(r.t0))
	n := len(r.starts)
	r.active++
	r.maxBusy = max(r.maxBusy, r.active)
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.active--
		r.mu.Unlock()
	}()
	return r.fn(ctx, n)
}

func (r *fakeReader) startTimes() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.starts)
}

// samples returns the samples of a good read, not sorted.
func samples(cpus float64) []metric.Sample {
	return []metric.Sample{
		metric.HostCPUCount.New(cpus, host),
		metric.HostCPUCores.New(4, host),
	}
}

const goodText = `hypervisor_host_cpu_cores{host="pve01"} 4
hypervisor_host_cpu_count{host="pve01"} 8
`

// takes returns a read that takes d and then returns s and err.
func takes(d time.Duration, s []metric.Sample, err error) readFunc {
	return func(ctx context.Context, _ int) ([]metric.Sample, error) {
		select {
		case <-time.After(d):
			return s, err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// logBuffer collects the log text without the time.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// count returns the number of log lines that contain all parts.
func (b *logBuffer) count(parts ...string) int {
	n := 0
	for line := range strings.Lines(b.String()) {
		ok := true
		for _, p := range parts {
			ok = ok && strings.Contains(line, p)
		}
		if ok {
			n++
		}
	}
	return n
}

func newLogger(b *logBuffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(b, &slog.HandlerOptions{
		Level: slog.LevelDebug,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	}))
}

// text returns the result in the text format.
func text(t *testing.T, r metric.Result) string {
	t.Helper()
	var b strings.Builder
	if err := metric.Write(&b, metric.WriteOptions{}, r); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func checkText(t *testing.T, l *Loop, want string) {
	t.Helper()
	if got := text(t, l.Result()); got != want {
		t.Errorf("result:\n%s\nwant:\n%s", got, want)
	}
}

// collector returns the text of the hypervisor_collector_* series. lastGood
// is the end of the last good read in seconds after the start of the test,
// or a negative value for none.
func collector(success int, duration string, lastGood int) string {
	s := `hypervisor_collector_duration_seconds{host="pve01",collector="host"} ` + duration + "\n"
	if lastGood >= 0 {
		s += `hypervisor_collector_last_success_timestamp_seconds{host="pve01",collector="host"} ` +
			metricValue(float64(946684800+lastGood)) + "\n"
	}
	if success == 1 {
		return s + `hypervisor_collector_success{host="pve01",collector="host"} 1` + "\n"
	}
	return s + `hypervisor_collector_success{host="pve01",collector="host"} 0` + "\n"
}

func metricValue(v float64) string {
	var b strings.Builder
	_ = metric.Write(&b, metric.WriteOptions{}, metric.Result{metric.HostCPUCount.New(v)})
	return strings.TrimSuffix(strings.TrimPrefix(b.String(), "hypervisor_host_cpu_count "), "\n")
}

// start runs l.Run in a new goroutine. stop cancels it and waits for the end
// of Run.
func start(l *Loop) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		l.Run(ctx)
		close(done)
	}()
	return func() {
		cancel()
		<-done
	}
}

// advance moves the fake clock by d and waits until all goroutines wait.
func advance(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// onReadLog records the calls of Options.OnRead: the time since the start
// of the test and the hypervisor_collector_success value in Result at the
// call.
type onReadLog struct {
	mu      sync.Mutex
	t0      time.Time
	l       *Loop
	calls   []time.Duration
	success []float64
}

// newOnReadLog returns an onReadLog. Set its Loop with setLoop before the
// first read.
func newOnReadLog() *onReadLog {
	return &onReadLog{t0: time.Now()}
}

func (o *onReadLog) setLoop(l *Loop) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.l = l
}

func (o *onReadLog) onRead() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = append(o.calls, time.Since(o.t0))
	v := -1.0
	for _, s := range o.l.Result() {
		if s.Desc == metric.CollectorSuccess {
			v = s.Value
		}
	}
	o.success = append(o.success, v)
}

func (o *onReadLog) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.calls)
}

func (o *onReadLog) check(t *testing.T, calls []time.Duration, success []float64) {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	if !slices.Equal(o.calls, calls) || !slices.Equal(o.success, success) {
		t.Errorf("OnRead calls at %v with success %v, want at %v with success %v", o.calls, o.success, calls, success)
	}
}

func TestOnRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFakeReader(func(ctx context.Context, n int) ([]metric.Sample, error) {
			switch n {
			case 1:
				return takes(2*time.Second, samples(8), nil)(ctx, n)
			case 2:
				return takes(time.Second, nil, errors.New("read error"))(ctx, n)
			}
			// Read 3 times out at 150 s; Run stops read 4.
			<-ctx.Done()
			return nil, ctx.Err()
		})
		backoff := metric.ESXiLoginBackoff.New(0, host)
		o := newOnReadLog()
		l := New(r, Options{
			Host: host, Collector: "host",
			Interval: time.Minute, Timeout: 30 * time.Second,
			Extra:  func() []metric.Sample { return []metric.Sample{backoff} },
			OnRead: o.onRead,
		})
		o.setLoop(l)
		const extra = `hypervisor_esxi_login_backoff{host="pve01"} 0` + "\n"
		checkText(t, l, extra)

		stop := start(l)
		advance(time.Second) // The read started at 0 s and is busy.
		checkText(t, l, extra)
		o.check(t, nil, nil)
		advance(time.Second) // The read ended at 2 s.
		checkText(t, l, collector(1, "2", 2)+extra+goodText)
		o.check(t, []time.Duration{2 * time.Second}, []float64{1})
		advance(190 * time.Second) // Read 2 fails, read 3 times out, read 4 is busy.
		stop()
		o.check(t, []time.Duration{2 * time.Second, 61 * time.Second, 150 * time.Second}, []float64{1, 0, 0})
		want := []time.Duration{0, 60 * time.Second, 120 * time.Second, 180 * time.Second}
		if got := r.startTimes(); !slices.Equal(got, want) {
			t.Errorf("read starts %v, want %v", got, want)
		}
	})
}

func TestRunInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFakeReader(takes(time.Second, samples(8), nil))
		l := New(r, Options{Host: host, Collector: "host", Interval: time.Minute})
		stop := start(l)
		advance(3*time.Minute + 30*time.Second)
		stop()
		want := []time.Duration{0, 60 * time.Second, 120 * time.Second, 180 * time.Second}
		if got := r.startTimes(); !slices.Equal(got, want) {
			t.Errorf("read starts %v, want %v", got, want)
		}
		checkText(t, l, collector(1, "1", 181)+goodText)
	})
}

func TestRunNoInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFakeReader(takes(time.Second, samples(8), nil))
		l := New(r, Options{Host: host, Collector: "host"})
		stop := start(l)
		advance(time.Hour)
		stop()
		if got := r.startTimes(); len(got) != 1 {
			t.Errorf("read starts %v, want one read", got)
		}
	})
}

func TestRunTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs logBuffer
		var deadline time.Time
		r := newFakeReader(func(ctx context.Context, _ int) ([]metric.Sample, error) {
			deadline, _ = ctx.Deadline()
			<-ctx.Done()
			return nil, ctx.Err()
		})
		t0 := time.Now()
		l := New(r, Options{Host: host, Collector: "host", Interval: time.Minute, Timeout: 5 * time.Second, Logger: newLogger(&logs)})
		stop := start(l)
		defer stop()
		advance(6 * time.Second)
		if want := t0.Add(5 * time.Second); !deadline.Equal(want) {
			t.Errorf("read deadline %v, want %v", deadline, want)
		}
		checkText(t, l, collector(0, "5", -1))
		if logs.count("level=WARN", `msg="read failed"`, `error="timeout after 5s: context deadline exceeded"`) != 1 {
			t.Errorf("no warning for the timeout in the log:\n%s", logs.String())
		}
	})
}

func TestRunSkipIfBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs logBuffer
		r := newFakeReader(func(ctx context.Context, n int) ([]metric.Sample, error) {
			if n == 1 {
				return takes(90*time.Second, samples(8), nil)(ctx, n)
			}
			return samples(8), nil
		})
		l := New(r, Options{Host: host, Collector: "host", Interval: time.Minute, Logger: newLogger(&logs)})
		stop := start(l)
		advance(150 * time.Second)
		stop()
		// The tick at 60 s is skipped: the first read ends at 90 s.
		want := []time.Duration{0, 120 * time.Second}
		if got := r.startTimes(); !slices.Equal(got, want) {
			t.Errorf("read starts %v, want %v", got, want)
		}
		if n := logs.count("level=DEBUG", "read skipped"); n != 1 {
			t.Errorf("got %d skip messages, want 1:\n%s", n, logs.String())
		}
		if r.maxBusy != 1 {
			t.Errorf("%d reads at the same time, want 1", r.maxBusy)
		}
	})
}

func TestStaleSamples(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs logBuffer
		errDown := errors.New("connection refused")
		r := newFakeReader(func(ctx context.Context, n int) ([]metric.Sample, error) {
			switch n {
			case 1:
				return takes(time.Second, samples(8), nil)(ctx, n)
			case 5:
				return takes(time.Second, samples(16), nil)(ctx, n)
			}
			return takes(time.Second, nil, errDown)(ctx, n)
		})
		l := New(r, Options{Host: host, Collector: "host", Interval: time.Minute, Logger: newLogger(&logs)})
		stop := start(l)
		defer stop()

		advance(2 * time.Second) // Read 1 is good and ends at 1 s.
		checkText(t, l, collector(1, "1", 1)+goodText)
		advance(time.Minute) // Read 2 fails at 61 s: keep the samples.
		checkText(t, l, collector(0, "1", 1)+goodText)
		advance(time.Minute) // Read 3 fails at 121 s: keep the samples.
		checkText(t, l, collector(0, "1", 1)+goodText)
		advance(time.Minute) // Read 4 fails at 181 s: 3 intervals after 1 s.
		checkText(t, l, collector(0, "1", 1))
		if n := logs.count("level=INFO", "samples of the last good read deleted"); n != 1 {
			t.Errorf("got %d delete messages, want 1:\n%s", n, logs.String())
		}
		advance(time.Minute) // Read 5 is good at 241 s.
		checkText(t, l, collector(1, "1", 241)+
			"hypervisor_host_cpu_cores{host=\"pve01\"} 4\nhypervisor_host_cpu_count{host=\"pve01\"} 16\n")
		if n := logs.count("level=INFO", "read works again"); n != 1 {
			t.Errorf("got %d recovery messages, want 1:\n%s", n, logs.String())
		}
		if n := logs.count("samples of the last good read deleted"); n != 1 {
			t.Errorf("got %d delete messages, want 1:\n%s", n, logs.String())
		}
	})
}

// TestStaleSamplesBusyRead checks that old samples are deleted also while a
// read that does not end keeps the loop busy.
func TestStaleSamplesBusyRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFakeReader(func(ctx context.Context, n int) ([]metric.Sample, error) {
			switch n {
			case 1:
				return takes(time.Second, samples(8), nil)(ctx, n)
			case 2:
				return takes(time.Second, nil, errors.New("read error"))(ctx, n)
			}
			<-ctx.Done() // No timeout: wait for the end of Run.
			return nil, ctx.Err()
		})
		var logs logBuffer
		l := New(r, Options{Host: host, Collector: "host", Interval: time.Minute, Logger: newLogger(&logs)})
		stop := start(l)
		advance(2 * time.Minute) // Read 2 failed at 61 s, read 3 started at 120 s.
		checkText(t, l, collector(0, "1", 1)+goodText)
		advance(time.Minute) // 180 s: skip; 179 s after the good read.
		checkText(t, l, collector(0, "1", 1)+goodText)
		advance(time.Second - time.Millisecond)
		checkText(t, l, collector(0, "1", 1)+goodText)
		advance(time.Millisecond) // 181 s: 3 intervals after the good read.
		checkText(t, l, collector(0, "1", 1))
		advance(time.Minute) // 240 s: skip.
		stop()
		if n := logs.count("level=INFO", "samples of the last good read deleted"); n != 1 {
			t.Errorf("got %d delete messages, want 1:\n%s", n, logs.String())
		}
		// The read that Run stopped is not recorded.
		checkText(t, l, collector(0, "1", 1))
		if got := len(r.startTimes()); got != 3 {
			t.Errorf("got %d reads, want 3", got)
		}
	})
}

// TestStaleSamplesFastFail checks that old samples are deleted exactly 3
// intervals after the end of the good read, also if the failed reads end
// before that time.
func TestStaleSamplesFastFail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs logBuffer
		r := newFakeReader(func(ctx context.Context, n int) ([]metric.Sample, error) {
			if n == 1 {
				return takes(time.Second, samples(8), nil)(ctx, n)
			}
			return nil, errors.New("connection refused") // Fails at once.
		})
		l := New(r, Options{Host: host, Collector: "host", Interval: time.Minute, Logger: newLogger(&logs)})
		stop := start(l)
		defer stop()
		advance(181*time.Second - time.Millisecond) // Reads at 60, 120 and 180 s failed.
		checkText(t, l, collector(0, "0", 1)+goodText)
		advance(time.Millisecond) // 181 s: 3 intervals after the end of the good read.
		checkText(t, l, collector(0, "0", 1))
		if n := logs.count("level=INFO", "samples of the last good read deleted"); n != 1 {
			t.Errorf("got %d delete messages, want 1:\n%s", n, logs.String())
		}
		advance(time.Hour)
		if n := logs.count("samples of the last good read deleted"); n != 1 {
			t.Errorf("got %d delete messages, want 1:\n%s", n, logs.String())
		}
	})
}

func TestFirstReadFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFakeReader(takes(3*time.Second, samples(8), errors.New("login failed")))
		o := newOnReadLog()
		l := New(r, Options{Host: host, Collector: "host", Interval: time.Minute, OnRead: o.onRead})
		o.setLoop(l)
		stop := start(l)
		defer stop()
		advance(4 * time.Second)
		o.check(t, []time.Duration{3 * time.Second}, []float64{0})
		// No samples of the failed read, and no last success timestamp.
		checkText(t, l, collector(0, "3", -1))
	})
}

func TestLimiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lim := NewLimiter(1)
		var active, maxActive atomic.Int32
		read := func(d time.Duration) *fakeReader {
			return newFakeReader(func(ctx context.Context, n int) ([]metric.Sample, error) {
				a := active.Add(1)
				defer active.Add(-1)
				for {
					m := maxActive.Load()
					if a <= m || maxActive.CompareAndSwap(m, a) {
						break
					}
				}
				return takes(d, nil, nil)(ctx, n)
			})
		}
		opt := Options{Host: host, Collector: "host", Interval: time.Minute, Limiter: lim}
		l1 := New(read(10*time.Second), opt)
		l2 := New(read(time.Second), opt)
		stop1, stop2 := start(l1), start(l2)
		advance(12 * time.Second)
		if got := maxActive.Load(); got != 1 {
			t.Errorf("%d reads at the same time, want 1", got)
		}
		// The wait for the limiter is not part of the duration.
		want1, want2 := `duration_seconds{host="pve01",collector="host"} 10`, `duration_seconds{host="pve01",collector="host"} 1`
		if got := text(t, l1.Result()); !strings.Contains(got, want1) {
			t.Errorf("loop 1:\n%s\nwant %s", got, want1)
		}
		if got := text(t, l2.Result()); !strings.Contains(got, want2) {
			t.Errorf("loop 2:\n%s\nwant %s", got, want2)
		}
		stop1()
		stop2()
	})
}

func TestLimiterCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lim := NewLimiter(1)
		busy := newFakeReader(func(ctx context.Context, _ int) ([]metric.Sample, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		waiting := newFakeReader(takes(time.Second, nil, nil))
		opt := Options{Host: host, Collector: "host", Interval: time.Minute, Limiter: lim}
		l1, l2 := New(busy, opt), New(waiting, opt)
		stop1 := start(l1)
		synctest.Wait()
		stop2 := start(l2)
		advance(10 * time.Second)
		stop2() // Stops the wait for the limiter.
		if got := waiting.startTimes(); len(got) != 0 {
			t.Errorf("the waiting reader read at %v", got)
		}
		stop1()
		// A Limiter of 0 counts as 1, a nil Limiter has no limit.
		if got := cap(NewLimiter(0).sem); got != 1 {
			t.Errorf("NewLimiter(0) lets %d reads run", got)
		}
		var none *Limiter
		if err := none.acquire(context.Background()); err != nil {
			t.Errorf("nil Limiter: %v", err)
		}
		none.release()
	})
}

func TestExtra(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var backoff atomic.Int32
		var calls atomic.Int32
		r := newFakeReader(func(_ context.Context, n int) ([]metric.Sample, error) {
			if n == 1 {
				backoff.Store(1) // The reader starts a login backoff.
				return nil, errors.New("login failed")
			}
			backoff.Store(0)
			return samples(8), nil
		})
		l := New(r, Options{
			Host: host, Collector: "host", Interval: time.Minute,
			Extra: func() []metric.Sample {
				calls.Add(1)
				return []metric.Sample{metric.ESXiLoginBackoff.New(float64(backoff.Load()), host)}
			},
		})
		checkText(t, l, `hypervisor_esxi_login_backoff{host="pve01"} 0`+"\n")
		stop := start(l)
		defer stop()
		synctest.Wait()
		checkText(t, l, collector(0, "0", -1)+`hypervisor_esxi_login_backoff{host="pve01"} 1`+"\n")
		advance(time.Minute)
		checkText(t, l, collector(1, "0", 60)+`hypervisor_esxi_login_backoff{host="pve01"} 0`+"\n"+goodText)
		// Result does not call Extra and does not copy.
		before := calls.Load()
		r1, r2 := l.Result(), l.Result()
		if calls.Load() != before {
			t.Error("Result calls Extra")
		}
		if &r1[0] != &r2[0] {
			t.Error("Result copies the samples")
		}
		if before != 3 {
			t.Errorf("Extra was called %d times, want 3 (New and 2 reads)", before)
		}
	})
}

func TestRunCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var readErr error
		r := newFakeReader(func(ctx context.Context, _ int) ([]metric.Sample, error) {
			<-ctx.Done()
			readErr = ctx.Err()
			return nil, readErr
		})
		o := newOnReadLog()
		l := New(r, Options{Host: host, Collector: "host", Interval: time.Minute, Timeout: 30 * time.Second, OnRead: o.onRead})
		o.setLoop(l)
		stop := start(l)
		advance(5 * time.Second)
		stop() // Returns only after the read returned.
		if !errors.Is(readErr, context.Canceled) {
			t.Errorf("read error %v, want %v", readErr, context.Canceled)
		}
		if n := o.count(); n != 0 {
			t.Errorf("OnRead was called %d times, but the read was stopped", n)
		}
		checkText(t, l, "")
		advance(5 * time.Minute)
		if got := len(r.startTimes()); got != 1 {
			t.Errorf("got %d reads after Run returned, want 1", got)
		}
	})
}

func TestReadOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		errRead := errors.New("read error")
		r := newFakeReader(func(_ context.Context, n int) ([]metric.Sample, error) {
			time.Sleep(time.Second)
			if n == 2 {
				return nil, errRead
			}
			return samples(8), nil
		})
		o := newOnReadLog()
		l := New(r, Options{Host: host, Collector: "host", Interval: time.Minute, OnRead: o.onRead})
		o.setLoop(l)
		ctx := context.Background()
		if err := l.ReadOnce(ctx); err != nil {
			t.Fatalf("read 1: %v", err)
		}
		o.check(t, []time.Duration{time.Second}, []float64{1})
		checkText(t, l, collector(1, "1", 1)+goodText)
		if err := l.ReadOnce(ctx); !errors.Is(err, errRead) {
			t.Fatalf("read 2: got %v, want %v", err, errRead)
		}
		checkText(t, l, collector(0, "1", 1)+goodText)

		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if err := l.ReadOnce(canceled); !errors.Is(err, context.Canceled) {
			t.Errorf("canceled: got %v, want %v", err, context.Canceled)
		}
		if got := len(r.startTimes()); got != 2 {
			t.Errorf("got %d reads, want 2", got)
		}
		o.check(t, []time.Duration{time.Second, 2 * time.Second}, []float64{1, 0})
	})
}

func TestFailureLog(t *testing.T) {
	var logs logBuffer
	texts := []string{"a", "a", "b", "b", "", "b"}
	r := newFakeReader(func(_ context.Context, n int) ([]metric.Sample, error) {
		if s := texts[n-1]; s != "" {
			return nil, errors.New(s)
		}
		return nil, nil
	})
	l := New(r, Options{Host: host, Collector: "host", Interval: time.Minute, Logger: newLogger(&logs)})
	for range texts {
		_ = l.ReadOnce(context.Background())
	}
	var got []string
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, "read failed") || strings.Contains(line, "works again") {
			level, _, _ := strings.Cut(line, " msg=")
			_, errText, _ := strings.Cut(line, " error=")
			errText, _, _ = strings.Cut(errText, " ")
			got = append(got, level+" "+errText)
		}
	}
	want := []string{"level=WARN a", "level=DEBUG a", "level=WARN b", "level=DEBUG b", "level=INFO ", "level=WARN b"}
	if !slices.Equal(got, want) {
		t.Errorf("got log\n%q\nwant\n%q\nlog:\n%s", got, want, logs.String())
	}
	if n := logs.count("host=pve01", "collector=host"); n < len(texts) {
		t.Errorf("log lines without host and collector:\n%s", logs.String())
	}
}

func TestInvalidSamples(t *testing.T) {
	var logs logBuffer
	r := newFakeReader(func(context.Context, int) ([]metric.Sample, error) {
		return []metric.Sample{
			metric.HostCPUCount.New(8, host),
			metric.HostCPUCount.New(8),            // No host label.
			{Value: 1},                            // No description.
			metric.HostCPUCores.New(4, host, "x"), // One label too many.
		}, nil
	})
	l := New(r, Options{Host: host, Collector: "host", Interval: time.Minute, Logger: newLogger(&logs),
		Extra: func() []metric.Sample { return []metric.Sample{{Value: 2}} }})
	if err := l.ReadOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := text(t, l.Result())
	if !strings.Contains(got, `hypervisor_host_cpu_count{host="pve01"} 8`) || strings.Contains(got, "cores") {
		t.Errorf("result:\n%s", got)
	}
	if n := logs.count("level=ERROR", `msg="invalid samples removed"`, "count=3"); n != 1 {
		t.Errorf("got %d messages for invalid samples, want 1:\n%s", n, logs.String())
	}
	if n := logs.count("level=ERROR", `msg="invalid extra samples removed"`, "count=1"); n != 2 {
		t.Errorf("got %d messages for invalid extra samples, want 2 (New and read):\n%s", n, logs.String())
	}
}

func TestReaderPanic(t *testing.T) {
	var logs logBuffer
	r := newFakeReader(func(context.Context, int) ([]metric.Sample, error) {
		panic("boom")
	})
	l := New(r, Options{Host: host, Collector: "host", Interval: time.Minute, Logger: newLogger(&logs)})
	err := l.ReadOnce(context.Background())
	if err == nil || err.Error() != "reader panic: boom" {
		t.Errorf("got error %v, want reader panic: boom", err)
	}
	if !strings.Contains(text(t, l.Result()), `hypervisor_collector_success{host="pve01",collector="host"} 0`) {
		t.Errorf("result:\n%s", text(t, l.Result()))
	}
	if logs.count("level=ERROR", `msg="reader panic"`, "panic=boom", "stack=") != 1 {
		t.Errorf("no panic message in the log:\n%s", logs.String())
	}
}

func TestMerge(t *testing.T) {
	d := func(name string) *metric.Desc { return &metric.Desc{Name: name, Labels: []string{}} }
	a, b, c := d("a"), d("b"), d("c")
	x := metric.Result{a.New(1), b.New(2), b.New(3), c.New(4)}
	y := metric.Result{a.New(5), b.New(6), d("d").New(7)}
	var got []float64
	for _, s := range merge(x, y) {
		got = append(got, s.Value)
	}
	if want := []float64{1, 5, 2, 3, 6, 4, 7}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := merge(nil, y); &got[0] != &y[0] {
		t.Error("merge copies when the first result is empty")
	}
	if got := merge(x, nil); &got[0] != &x[0] {
		t.Error("merge copies when the second result is empty")
	}
}

// stuckRead returns a read that does not follow its context: it returns s
// only when release is closed, as a read that is blocked in a system call on
// a hung FUSE mount.
func stuckRead(release <-chan struct{}, s []metric.Sample) readFunc {
	return func(context.Context, int) ([]metric.Sample, error) {
		<-release
		return s, nil
	}
}

// TestStuckReader checks a reader that does not follow its context: the
// loop records a timeout, gives back its place in the Limiter, skips the
// reads while the reader runs, and discards the late result.
func TestStuckReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs logBuffer
		release := make(chan struct{})
		stuck := stuckRead(release, samples(8))
		r := newFakeReader(func(ctx context.Context, n int) ([]metric.Sample, error) {
			if n == 1 {
				return stuck(ctx, n)
			}
			return samples(16), nil
		})
		lim := NewLimiter(1)
		o := newOnReadLog()
		l := New(r, Options{
			Host: host, Collector: "host", Interval: time.Minute, Timeout: 5 * time.Second,
			Limiter: lim, Logger: newLogger(&logs), OnRead: o.onRead,
		})
		o.setLoop(l)
		// A loop of another host with the same Limiter. It reads one time.
		other := newFakeReader(takes(time.Second, nil, nil))
		l2 := New(other, Options{Host: host, Collector: "host", Limiter: lim})

		stop := start(l)
		synctest.Wait() // Read 1 has the place in the Limiter.
		stop2 := start(l2)
		advance(5*time.Second + stopWait - time.Millisecond)
		checkText(t, l, "")
		if got := other.startTimes(); len(got) != 0 {
			t.Errorf("the other host read at %v while the place was taken", got)
		}
		advance(time.Millisecond) // At 6 s the loop stops to wait.
		// The duration is the time until the timeout.
		checkText(t, l, collector(0, "5", -1))
		if n := logs.count("level=WARN", `msg="read failed"`, `error="timeout after 5s: reader did not return"`); n != 1 {
			t.Errorf("got %d timeout messages, want 1:\n%s", n, logs.String())
		}
		// OnRead is called when the loop stops to wait.
		o.check(t, []time.Duration{6 * time.Second}, []float64{0})
		// The loop gave back its place: the other host reads.
		if got, want := other.startTimes(), []time.Duration{6 * time.Second}; !slices.Equal(got, want) {
			t.Errorf("the other host read at %v, want %v", got, want)
		}

		// ReadOnce fails at once while the reader runs.
		t1 := time.Now()
		if err := l.ReadOnce(context.Background()); !errors.Is(err, errBusy) {
			t.Errorf("ReadOnce: got %v, want %v", err, errBusy)
		}
		if d := time.Since(t1); d != 0 {
			t.Errorf("ReadOnce waited %v", d)
		}

		advance(124 * time.Second) // 130 s: the reads at 60 and 120 s are skipped.
		if n := logs.count("level=DEBUG", "read skipped"); n != 2 {
			t.Errorf("got %d skip messages, want 2:\n%s", n, logs.String())
		}
		close(release) // The reader returns at 130 s with samples.
		synctest.Wait()
		checkText(t, l, collector(0, "5", -1))
		if n := logs.count("level=INFO", "result discarded", "after=2m10s"); n != 1 {
			t.Errorf("got %d discard messages, want 1:\n%s", n, logs.String())
		}
		o.check(t, []time.Duration{6 * time.Second}, []float64{0})

		advance(50 * time.Second) // 180 s: read 2.
		if got, want := r.startTimes(), []time.Duration{0, 180 * time.Second}; !slices.Equal(got, want) {
			t.Errorf("read starts %v, want %v", got, want)
		}
		checkText(t, l, collector(1, "0", 180)+
			"hypervisor_host_cpu_cores{host=\"pve01\"} 4\nhypervisor_host_cpu_count{host=\"pve01\"} 16\n")
		o.check(t, []time.Duration{6 * time.Second, 180 * time.Second}, []float64{0, 1})
		stop()
		stop2()
	})
}

// TestStuckReaderRunCancel checks that Run returns soon after the end of its
// context while the reader does not return, and that nothing is recorded.
func TestStuckReaderRunCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs logBuffer
		release := make(chan struct{})
		r := newFakeReader(stuckRead(release, samples(8)))
		lim := NewLimiter(1)
		o := newOnReadLog()
		l := New(r, Options{
			Host: host, Collector: "host", Interval: time.Minute,
			Limiter: lim, Logger: newLogger(&logs), OnRead: o.onRead,
		})
		o.setLoop(l)
		stop := start(l)
		advance(10 * time.Second)
		t1 := time.Now()
		stop()
		if d := time.Since(t1); d != stopWait {
			t.Errorf("Run returned %v after the end of its context, want %v", d, stopWait)
		}
		if n := logs.count("level=DEBUG", `msg="read stopped"`, `error="context canceled: reader did not return"`); n != 1 {
			t.Errorf("got %d stop messages, want 1:\n%s", n, logs.String())
		}
		checkText(t, l, "")
		if n := o.count(); n != 0 {
			t.Errorf("OnRead was called %d times, but the read was stopped", n)
		}
		// The place in the Limiter is free.
		if err := lim.acquire(context.Background()); err != nil {
			t.Fatal(err)
		}
		lim.release()

		close(release)
		synctest.Wait()
		checkText(t, l, "") // The late result is discarded.
		if n := logs.count("level=INFO", "result discarded"); n != 1 {
			t.Errorf("got %d discard messages, want 1:\n%s", n, logs.String())
		}
	})
}

// TestStuckReaderReadOnce checks ReadOnce with a reader that does not follow
// its context.
func TestStuckReaderReadOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		stuck := stuckRead(release, samples(16))
		r := newFakeReader(func(ctx context.Context, n int) ([]metric.Sample, error) {
			if n <= 2 {
				return stuck(ctx, n)
			}
			return samples(8), nil
		})
		o := newOnReadLog()
		l := New(r, Options{Host: host, Collector: "host", Interval: time.Minute, Timeout: 5 * time.Second, OnRead: o.onRead})
		o.setLoop(l)
		ctx := context.Background()

		// The time limit ends: ReadOnce records a timeout.
		err := l.ReadOnce(ctx)
		if err == nil || err.Error() != "timeout after 5s: reader did not return" {
			t.Errorf("read 1: got %v, want a timeout", err)
		}
		if d := time.Since(o.t0); d != 5*time.Second+stopWait {
			t.Errorf("ReadOnce returned after %v, want %v", d, 5*time.Second+stopWait)
		}
		checkText(t, l, collector(0, "5", -1))
		if err := l.ReadOnce(ctx); !errors.Is(err, errBusy) || err.Error() != "an earlier read still runs" {
			t.Errorf("read 2: got %v, want %v", err, errBusy)
		}
		o.check(t, []time.Duration{6 * time.Second}, []float64{0})

		// The reader returns: the next ReadOnce reads.
		release <- struct{}{}
		synctest.Wait()
		checkText(t, l, collector(0, "5", -1))

		// The context of ReadOnce ends: ReadOnce records nothing.
		ctx2, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := l.ReadOnce(ctx2); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("read 3: got %v, want %v", err, context.DeadlineExceeded)
		}
		checkText(t, l, collector(0, "5", -1))
		close(release)
		synctest.Wait()
		if err := l.ReadOnce(ctx); err != nil {
			t.Errorf("read 4: %v", err)
		}
		checkText(t, l, collector(1, "0", 9)+goodText)
		o.check(t, []time.Duration{6 * time.Second, 9 * time.Second}, []float64{0, 1})
		if got := len(r.startTimes()); got != 3 {
			t.Errorf("got %d reads, want 3", got)
		}
	})
}
