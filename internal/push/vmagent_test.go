// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package push

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Upstream images from Docker Hub.
const (
	vmagentImage = "docker.io/victoriametrics/vmagent:v1.159.0"
	vmImage      = "docker.io/victoriametrics/victoria-metrics:v1.159.0"
)

// TestVMAgent sends two gzip members in one request through a TLS proxy (in
// place of vmauth) to vmagent. vmagent forwards the samples to
// VictoriaMetrics, and the test reads them back with their timestamps. The
// test needs Docker and the images; it does not run with -short.
func TestVMAgent(t *testing.T) {
	if testing.Short() {
		t.Skip("needs docker; skipped with -short")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	if err := exec.CommandContext(ctx, "docker", "info").Run(); err != nil {
		t.Skipf("docker does not work: %v", err)
	}
	for _, image := range []string{vmImage, vmagentImage} {
		if err := exec.CommandContext(ctx, "docker", "image", "inspect", image).Run(); err == nil {
			continue
		}
		if out, err := exec.CommandContext(ctx, "docker", "pull", image).CombinedOutput(); err != nil {
			t.Skipf("cannot pull %s: %v: %s", image, err, out)
		}
	}

	vmURL := "http://127.0.0.1:" + freePort(t)
	agentURL := "http://127.0.0.1:" + freePort(t)
	runContainer(ctx, t, vmImage,
		"-httpListenAddr="+strings.TrimPrefix(vmURL, "http://"),
		"-storageDataPath=/tmp/vm-data")
	runContainer(ctx, t, vmagentImage,
		"-httpListenAddr="+strings.TrimPrefix(agentURL, "http://"),
		"-remoteWrite.url="+vmURL+"/api/v1/write",
		"-remoteWrite.tmpDataPath=/tmp/vmagent-data")
	waitHealthy(ctx, t, vmURL)
	waitHealthy(ctx, t, agentURL)

	// The proxy checks basic auth like vmauth, fails the first request and
	// forwards the other requests to vmagent.
	target, err := url.Parse(agentURL)
	if err != nil {
		t.Fatal(err)
	}
	rp := httputil.NewSingleHostReverseProxy(target)
	var (
		mu       sync.Mutex
		requests int
		statuses []int
	)
	proxy := startTLS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, pass, ok := r.BasicAuth(); !ok || user != testUser || pass != testPassword {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		requests++
		first := requests == 1
		mu.Unlock()
		if first {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		rp.ServeHTTP(rec, r)
		mu.Lock()
		statuses = append(statuses, rec.status)
		mu.Unlock()
	}))

	clock := &fakeClock{t: time.Now().Add(-2 * time.Minute).Truncate(time.Millisecond)}
	p := newPusher(t, Options{
		URL:          proxy.URL + "/api/v1/import/prometheus",
		Username:     testUser,
		Password:     testPassword,
		RootCAs:      (&server{Server: proxy}).pool(),
		Timeout:      10 * time.Second,
		MaxBufferAge: 10 * time.Minute,
		Host:         "pve01",
		UserAgent:    testAgent,
		Now:          clock.Now,
	})
	t0 := clock.Now()
	if err := p.Push(ctx, testResult(t, 11)); err == nil {
		t.Fatal("first push did not fail")
	}
	clock.Add(time.Minute)
	t1 := clock.Now()
	if err := p.Push(ctx, testResult(t, 22)); err != nil {
		t.Fatalf("second push: %v", err)
	}
	mu.Lock()
	if len(statuses) != 1 || statuses[0]/100 != 2 {
		t.Errorf("vmagent statuses %v, want one 2xx", statuses)
	}
	mu.Unlock()

	want := map[string]series{
		"hypervisor_host_cpu_count": {
			Values:     []float64{11, 22},
			Timestamps: []int64{t0.UnixMilli(), t1.UnixMilli()},
		},
		"hypervisor_push_failures_total": {
			Values:     []float64{0, 1},
			Timestamps: []int64{t0.UnixMilli(), t1.UnixMilli()},
		},
	}
	got := waitExport(ctx, t, vmURL, want)
	for name, w := range want {
		g := got[name]
		if g.Metric["host"] != "pve01" ||
			!slices.Equal(g.Values, w.Values) || !slices.Equal(g.Timestamps, w.Timestamps) {
			t.Errorf("%s: got %+v, want %+v", name, g, w)
		}
	}
}

// series is one line of the VictoriaMetrics /api/v1/export output.
type series struct {
	Metric     map[string]string `json:"metric"`
	Values     []float64         `json:"values"`
	Timestamps []int64           `json:"timestamps"`
}

// statusRecorder keeps the status that the reverse proxy writes.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// freePort returns a TCP port on 127.0.0.1 that is free now.
func freePort(t *testing.T) string {
	t.Helper()
	l, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// runContainer starts a container in the host network and removes it at the
// end of the test.
func runContainer(ctx context.Context, t *testing.T, image string, args ...string) {
	t.Helper()
	cmd := append([]string{"run", "-d", "--rm", "--network", "host", image}, args...)
	out, err := exec.CommandContext(ctx, "docker", cmd...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker run %s: %v: %s", image, err, out)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if t.Failed() {
			logs, _ := exec.CommandContext(ctx, "docker", "logs", "--tail", "30", id).CombinedOutput()
			t.Logf("logs of %s:\n%s", image, logs)
		}
		_ = exec.CommandContext(ctx, "docker", "rm", "-f", id).Run()
	})
}

// poll calls f every 200 ms until it returns true or ctx ends.
func poll(ctx context.Context, t *testing.T, what string, f func() bool) {
	t.Helper()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for !f() {
		select {
		case <-ctx.Done():
			t.Fatalf("wait for %s: %v", what, ctx.Err())
		case <-tick.C:
		}
	}
}

// do sends a request and returns the status and the body.
func do(ctx context.Context, method, u string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, b, err
}

func waitHealthy(ctx context.Context, t *testing.T, base string) {
	t.Helper()
	poll(ctx, t, base+"/health", func() bool {
		code, _, err := do(ctx, http.MethodGet, base+"/health")
		return err == nil && code == http.StatusOK
	})
}

// waitExport reads the series of the wanted metrics from VictoriaMetrics
// until each has as many samples as wanted.
func waitExport(ctx context.Context, t *testing.T, vmURL string, want map[string]series) map[string]series {
	t.Helper()
	names := make([]string, 0, len(want))
	for name := range want {
		names = append(names, name)
	}
	q := url.Values{"match[]": {fmt.Sprintf(`{__name__=~"%s"}`, strings.Join(names, "|"))}}
	got := map[string]series{}
	poll(ctx, t, "exported samples", func() bool {
		_, _, _ = do(ctx, http.MethodPost, vmURL+"/internal/force_flush")
		code, body, err := do(ctx, http.MethodGet, vmURL+"/api/v1/export?"+q.Encode())
		if err != nil || code != http.StatusOK {
			return false
		}
		clear(got)
		for line := range strings.SplitSeq(strings.TrimSpace(string(body)), "\n") {
			var s series
			if json.Unmarshal([]byte(line), &s) == nil {
				got[s.Metric["__name__"]] = s
			}
		}
		for name, w := range want {
			if len(got[name].Values) < len(w.Values) {
				return false
			}
		}
		return true
	})
	return got
}
