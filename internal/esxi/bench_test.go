// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package esxi

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/torob/hypervisor-exporter/internal/esxi/esxitest"
	"github.com/torob/hypervisor-exporter/internal/metric"
)

// The benchmark measures the client, not the simulator: a recorder in
// front of the simulator keeps the responses of one session, and a replay
// server sends them to 64 clients. The replay server moves the sample times
// of the QueryPerf response to the current time, so that each read adds new
// samples.

// soapKey returns the name of the recorded response for a request.
func soapKey(r *http.Request, body []byte) string {
	if r.Method == http.MethodGet {
		return "versions"
	}
	for _, k := range []string{"RetrieveServiceContent", "Login", "Logout", "CreateContainerView", "QueryPerf", "ContinueRetrievePropertiesEx", "RetrievePropertiesEx"} {
		if bytes.Contains(body, []byte("<"+k+" ")) || bytes.Contains(body, []byte("<"+k+">")) {
			if k == "RetrievePropertiesEx" && bytes.Contains(body, []byte("perfCounter")) {
				return "perfCounter"
			}
			if k == "RetrievePropertiesEx" && bytes.Contains(body, []byte("configManager.autoStartManager")) {
				return "autoStartManager"
			}
			return k
		}
	}
	return "unknown"
}

type recorder struct {
	mu        sync.Mutex
	responses map[string][]byte
}

// newRecorder starts a TLS proxy to srv that records the last response of
// each kind.
func newRecorder(tb testing.TB, srv *esxitest.Server) (*recorder, *httptest.Server) {
	rec := &recorder{responses: make(map[string][]byte)}
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig:    &tls.Config{RootCAs: srv.RootCAs, MinVersion: tls.VersionTLS12},
		DisableCompression: true,
	}}
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u := url.URL{Scheme: "https", Host: srv.Host, Path: r.URL.Path}
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, u.String(), bytes.NewReader(body))
		req.Header = r.Header.Clone()
		resp, err := client.Do(req) //nolint:gosec // The test proxy sends only to the simulator.
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		rec.mu.Lock()
		rec.responses[soapKey(r, body)] = out
		rec.mu.Unlock()
		for _, c := range resp.Header.Values("Set-Cookie") {
			w.Header().Add("Set-Cookie", c)
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(out)
	}))
	ts.Config.ErrorLog = log.New(io.Discard, "", 0)
	ts.StartTLS()
	tb.Cleanup(func() {
		ts.Close()
		client.CloseIdleConnections()
	})
	return rec, ts
}

// replay serves recorded responses. The sample times of QueryPerf move
// with the clock.
type replay struct {
	responses map[string][]byte
	perfParts [][]byte    // QueryPerf body split at the sample times.
	perfTimes []time.Time // Sample time after perfParts[i].
	newest    time.Time   // Newest recorded sample time.
	now       func() time.Time
}

func newReplay(tb testing.TB, rec *recorder, now func() time.Time) (*replay, *httptest.Server) {
	rp := &replay{responses: rec.responses, now: now}
	body := rec.responses["QueryPerf"]
	open, closing := []byte("<timestamp>"), []byte("</timestamp>")
	for {
		i := bytes.Index(body, open)
		if i < 0 {
			break
		}
		j := bytes.Index(body[i:], closing)
		if j < 0 {
			tb.Fatal("replay: bad QueryPerf response")
		}
		ts, err := time.Parse(time.RFC3339Nano, string(body[i+len(open):i+j]))
		if err != nil {
			tb.Fatalf("replay: %v", err)
		}
		rp.perfParts = append(rp.perfParts, body[:i+len(open)])
		rp.perfTimes = append(rp.perfTimes, ts)
		if ts.After(rp.newest) {
			rp.newest = ts
		}
		body = body[i+j:]
	}
	rp.perfParts = append(rp.perfParts, body)

	ts := httptest.NewUnstartedServer(rp)
	ts.Config.ErrorLog = log.New(io.Discard, "", 0)
	ts.StartTLS()
	tb.Cleanup(ts.Close)
	return rp, ts
}

// replayBuf holds the buffers of the replay server, so that it adds few
// allocations to the result of the benchmark.
type replayBuf struct {
	req  bytes.Buffer
	resp []byte
}

var replayPool = sync.Pool{New: func() any { return new(replayBuf) }}

func (rp *replay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b := replayPool.Get().(*replayBuf)
	defer replayPool.Put(b)
	b.req.Reset()
	_, _ = b.req.ReadFrom(r.Body)
	key := soapKey(r, b.req.Bytes())
	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	if key != "QueryPerf" {
		_, _ = w.Write(rp.responses[key])
		return
	}
	shift := rp.now().UTC().Truncate(20 * time.Second).Sub(rp.newest)
	buf := b.resp[:0]
	for i, t := range rp.perfTimes {
		buf = append(buf, rp.perfParts[i]...)
		buf = t.Add(shift).AppendFormat(buf, time.RFC3339Nano)
	}
	buf = append(buf, rp.perfParts[len(rp.perfParts)-1]...)
	b.resp = buf
	_, _ = w.Write(buf)
}

func cpuTime() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// BenchmarkReadCycle reads 64 hosts with 20 VMs each, one time each, as one
// cycle of esxi run. cpu-ns/op is the CPU time of the process (client,
// replay server, GC) for one cycle.
func BenchmarkReadCycle(b *testing.B) {
	const hosts, vms = 64, 20
	clock := newClock()
	srv := esxitest.New(b, esxitest.Options{VMs: vms, Now: clock.Now})
	rec, proxy := newRecorder(b, srv)
	roots := x509.NewCertPool()
	roots.AddCert(proxy.Certificate())
	host := func(ts *httptest.Server) string {
		u, _ := url.Parse(ts.URL)
		return u.Host
	}
	opt := Options{
		Host: host(proxy), Username: srv.Username, Password: srv.Password,
		RootCAs: roots, Interval: 60 * time.Second, Now: clock.Now,
	}
	c, err := New(opt)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	for range 2 {
		if _, err := c.Read(ctx); err != nil {
			b.Fatal(err)
		}
		clock.Add(60 * time.Second)
	}
	_ = c.Close(ctx)

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	rp, replayServer := newReplay(b, rec, clock.Now)
	roots = x509.NewCertPool()
	roots.AddCert(replayServer.Certificate())
	opt.Host, opt.RootCAs = host(replayServer), roots
	clients := make([]*Client, hosts)
	for i := range clients {
		if clients[i], err = New(opt); err != nil {
			b.Fatal(err)
		}
		if _, err := clients[i].Read(ctx); err != nil {
			b.Fatal(err)
		}
	}
	// The last result of each host, as the loop keeps it.
	results := make([][]metric.Sample, hosts)
	b.ReportAllocs()
	start := cpuTime()
	for b.Loop() {
		clock.Add(60 * time.Second)
		for i, c := range clients {
			if results[i], err = c.Read(ctx); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.ReportMetric(float64(cpuTime()-start)/float64(b.N), "cpu-ns/op")
	b.StopTimer()
	samples := 0
	for _, r := range results {
		samples += len(r)
	}
	b.ReportMetric(float64(samples), "samples/op")
	// Live heap of the clients and their last results (with the replay
	// data, which is small).
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	b.ReportMetric(float64(int64(after.HeapAlloc)-int64(before.HeapAlloc))/(1<<20), "live-MiB")
	runtime.KeepAlive(results)
	runtime.KeepAlive(clients)
	// Response sizes of one host read.
	b.ReportMetric(float64(len(rp.responses["RetrievePropertiesEx"])), "props-bytes/host")
	b.ReportMetric(float64(len(rec.responses["QueryPerf"])), "perf-bytes/host")
}
