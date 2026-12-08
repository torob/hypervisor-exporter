// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

// Package push sends metrics with HTTPS POST requests to a push endpoint, for
// example vmauth in front of the vmagent path /api/v1/import/prometheus.
//
// Each push makes one payload: the samples in the Prometheus text format,
// without "# HELP" and "# TYPE" lines, each with the push time in
// milliseconds. The payload is compressed at once as one gzip member. A
// payload that was not sent stays in memory, still compressed, and goes with
// the next push. The request body is the kept members and the new member,
// oldest first. Concatenated gzip members are one valid gzip stream.
package push

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/torob/hypervisor-exporter/internal/metric"
)

const (
	// maxBufferBytes limits the compressed size of all kept payloads. For
	// 100 VMs, one payload is about 37 KB, so this keeps more than 400
	// payloads.
	maxBufferBytes = 16 << 20
	// gzipLevel is the compression level of each payload.
	gzipLevel = 6
	// maxLogBody is the number of response body bytes in a failure log.
	maxLogBody = 512
	// maxDrain is the number of response body bytes that are read before the
	// body is closed, so that the connection can be used again.
	maxDrain = 64 << 10
	// idleConnTimeout is the time that an unused connection stays open.
	idleConnTimeout = 90 * time.Second
)

// Options configures a Pusher.
type Options struct {
	// URL is the push endpoint. It must use https, and must not contain a
	// user name or a password.
	URL string
	// Username and Password are the basic auth credentials.
	Username string
	Password string
	// RootCAs are the CA certificates that check the endpoint certificate.
	// The system certificates are not used. Required.
	RootCAs *x509.CertPool
	// Timeout is the time limit of one request. Required.
	Timeout time.Duration
	// MaxBufferAge is the maximum age of an unsent payload. With 0, a payload
	// that was not sent is deleted at once.
	MaxBufferAge time.Duration
	// Host is the value of the host label of the hypervisor_push_* series.
	Host string
	// UserAgent is the value of the User-Agent header.
	UserAgent string
	// Logger gets the failed pushes and the deleted payloads. A failure is a
	// warning if its error or status code differs from the last failure, else
	// it is debug. The first deletion after a success is a warning, the next
	// deletions are debug. The first success after failures is info. If nil,
	// nothing is logged.
	Logger *slog.Logger
	// Now gives the current time. If nil, time.Now is used.
	Now func() time.Time
}

// payload is one compressed push.
type payload struct {
	at   time.Time // Time of the push. It is also the sample timestamp.
	data []byte    // One complete gzip member.
}

// Pusher sends payloads to the push endpoint and keeps the payloads that it
// could not send. Push and Flush can be called from more than one goroutine;
// the calls run one at a time. Samples can be called at any time.
type Pusher struct {
	url       string
	username  string
	password  string
	host      string
	userAgent string
	timeout   time.Duration
	maxAge    time.Duration
	maxBytes  int
	log       *slog.Logger
	now       func() time.Time
	client    *http.Client

	mu       sync.Mutex // Held by Push and Flush. Guards the fields below.
	kept     []payload  // Unsent payloads, oldest first.
	keptSize int        // Sum of len(data) of kept.
	buf      bytes.Buffer
	zw       *gzip.Writer
	results  []metric.Result
	failed   int    // Failed requests since the last success.
	lastFail string // failKey of the last failure; empty after a success.
	dropLog  bool   // A deletion was logged as a warning after the last success.

	failures atomic.Uint64
	dropped  atomic.Uint64
	buffered atomic.Int64
}

// New checks the options and returns a Pusher. It does not connect.
func New(opt Options) (*Pusher, error) {
	u, err := url.Parse(opt.URL)
	if err != nil {
		// The url.Error text has the full URL. Use only the cause.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("push url is not valid: %w", err)
	}
	switch {
	case u.Scheme != "https":
		return nil, errors.New("push url must use https")
	case u.Host == "" || u.Hostname() == "":
		return nil, errors.New("push url has no host")
	case u.User != nil:
		return nil, errors.New("push url must not contain a user name or a password")
	case opt.RootCAs == nil:
		return nil, errors.New("push needs ca certificates")
	case opt.Timeout <= 0:
		return nil, fmt.Errorf("push timeout %s must be more than 0", opt.Timeout)
	case opt.MaxBufferAge < 0:
		return nil, fmt.Errorf("push max buffer age %s must not be negative", opt.MaxBufferAge)
	}

	zw, err := gzip.NewWriterLevel(io.Discard, gzipLevel)
	if err != nil {
		return nil, fmt.Errorf("push gzip writer: %w", err)
	}
	log := opt.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	now := opt.Now
	if now == nil {
		now = time.Now
	}

	// The transport keeps a dial running after the request ends. Without
	// these time limits, an endpoint that accepts TCP but never answers TLS
	// keeps one connection and two goroutines for each push.
	dialer := &net.Dialer{
		Timeout:   opt.Timeout,
		KeepAlive: 30 * time.Second, // As in http.DefaultTransport.
	}
	tr := &http.Transport{
		// Connect directly. The proxy environment variables are not used.
		Proxy:       nil,
		DialContext: dialer.DialContext,
		TLSClientConfig: &tls.Config{
			RootCAs:    opt.RootCAs,
			MinVersion: tls.VersionTLS12,
			// The transport sets ServerName to the host of the URL.
		},
		TLSHandshakeTimeout:   opt.Timeout,
		ResponseHeaderTimeout: opt.Timeout,
		MaxIdleConns:          1,
		MaxIdleConnsPerHost:   1,
		IdleConnTimeout:       idleConnTimeout,
		DisableCompression:    true,
	}
	client := &http.Client{
		Transport: tr,
		// Do not follow redirects: a 3xx status is a failure.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	return &Pusher{
		url:       opt.URL,
		username:  opt.Username,
		password:  opt.Password,
		host:      opt.Host,
		userAgent: opt.UserAgent,
		timeout:   opt.Timeout,
		maxAge:    opt.MaxBufferAge,
		maxBytes:  maxBufferBytes,
		log:       log,
		now:       now,
		client:    client,
		zw:        zw,
	}, nil
}

// Push makes one payload from the results and the hypervisor_push_* series,
// with the current time as the timestamp of each sample. Then it sends the
// kept payloads and the new payload in one request. Before that, it deletes
// the kept payloads that are older than MaxBufferAge.
//
// The results must be sorted (see metric.NewResult) and must not contain
// hypervisor_push_* series. Push does not keep a reference to them.
//
// If the request fails, Push keeps the payloads, logs the failure (see
// Options.Logger) and returns the error. The caller does not need to log it
// again.
func (p *Pusher) Push(ctx context.Context, results ...metric.Result) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	p.expire(now)
	data, err := p.encode(now, results)
	if err != nil {
		return err
	}
	p.kept = append(p.kept, payload{at: now, data: data})
	p.keptSize += len(data)

	err = p.send(ctx)
	if err != nil {
		if p.maxAge <= 0 {
			p.drop(len(p.kept), "max_buffer_age")
		} else {
			p.limit()
		}
	}
	p.buffered.Store(int64(len(p.kept)))
	return err
}

// Flush tries one time to send the kept payloads. It makes no new payload.
// Use it at shutdown. Flush first deletes the payloads that are older than
// MaxBufferAge. With no kept payload, Flush sends nothing and returns nil.
func (p *Pusher) Flush(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.expire(p.now())
	err := p.send(ctx)
	p.buffered.Store(int64(len(p.kept)))
	return err
}

// Samples returns the hypervisor_push_buffered,
// hypervisor_push_dropped_total and hypervisor_push_failures_total series
// with the host label, sorted by name.
func (p *Pusher) Samples() metric.Result {
	return metric.Result{
		metric.PushBuffered.New(float64(p.buffered.Load()), p.host),
		metric.PushDroppedTotal.New(float64(p.dropped.Load()), p.host),
		metric.PushFailuresTotal.New(float64(p.failures.Load()), p.host),
	}
}

// encode writes the results and the push series as one gzip member and
// returns a copy of the compressed bytes.
func (p *Pusher) encode(now time.Time, results []metric.Result) ([]byte, error) {
	p.results = append(p.results, results...)
	p.results = append(p.results, p.Samples())
	defer func() {
		clear(p.results)
		p.results = p.results[:0]
	}()

	p.buf.Reset()
	p.zw.Reset(&p.buf)
	err := metric.Write(p.zw, metric.WriteOptions{Timestamp: now}, p.results...)
	if cerr := p.zw.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, fmt.Errorf("push: make payload: %w", err)
	}
	return bytes.Clone(p.buf.Bytes()), nil
}

// send posts all kept payloads in one request. On success, it deletes them.
func (p *Pusher) send(ctx context.Context) error {
	if len(p.kept) == 0 {
		return nil
	}
	parts := make(net.Buffers, len(p.kept))
	for i, k := range p.kept {
		parts[i] = k.data
	}
	body := func() io.ReadCloser {
		b := slices.Clone(parts) // Reading consumes a net.Buffers.
		return io.NopCloser(&b)
	}

	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, body())
	if err != nil {
		return p.fail(fmt.Errorf("push: make request: %w", err))
	}
	req.ContentLength = int64(p.keptSize)
	req.GetBody = func() (io.ReadCloser, error) { return body(), nil }
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Content-Encoding", "gzip")
	if p.userAgent != "" {
		req.Header.Set("User-Agent", p.userAgent)
	}
	req.SetBasicAuth(p.username, p.password)

	resp, err := p.client.Do(req)
	if err != nil {
		// The url.Error text has the URL. The URL has no password (see New).
		return p.fail(fmt.Errorf("push: %w", err))
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrain))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		clear(p.kept)
		p.kept = p.kept[:0]
		p.keptSize = 0
		if p.failed > 0 {
			p.log.Info("push works again", "failed_pushes", p.failed)
		}
		p.failed, p.lastFail, p.dropLog = 0, "", false
		return nil
	}
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, maxLogBody))
	return p.fail(&statusError{Code: resp.StatusCode, Body: strings.TrimSpace(string(msg))})
}

// fail counts and logs a failed request, and returns err. The log level is
// warning if the failure differs from the last failure, else debug.
func (p *Pusher) fail(err error) error {
	p.failures.Add(1)
	p.failed++
	level := slog.LevelWarn
	if key := failKey(err); key == p.lastFail {
		level = slog.LevelDebug
	} else {
		p.lastFail = key
	}
	attrs := []any{"payloads", len(p.kept), "bytes", p.keptSize}
	var se *statusError
	if errors.As(err, &se) {
		attrs = append(attrs, "status", se.Code, "body", se.Body)
	} else {
		attrs = append(attrs, "error", err)
	}
	p.log.Log(context.Background(), level, "push failed", attrs...)
	return err
}

// failKey returns the part of err that tells one failure from another: the
// status code, or the error text without digits. The response body and
// numbers in the text, for example a local port or a time, change from one
// request to the next, also when the cause stays the same.
func failKey(err error) string {
	var se *statusError
	if errors.As(err, &se) {
		return "status " + strconv.Itoa(se.Code)
	}
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return -1
		}
		return r
	}, err.Error())
}

// expire deletes the kept payloads that are older than the maximum age.
// The kept payloads are in time order; time.Now values use the monotonic
// clock, so a change of the wall clock does not change the order.
func (p *Pusher) expire(now time.Time) {
	n := 0
	for n < len(p.kept) && now.Sub(p.kept[n].at) > p.maxAge {
		n++
	}
	p.drop(n, "max_buffer_age")
}

// limit deletes the oldest kept payloads until their size is at most
// maxBytes.
func (p *Pusher) limit() {
	n, size := 0, p.keptSize
	for n < len(p.kept) && size > p.maxBytes {
		size -= len(p.kept[n].data)
		n++
	}
	p.drop(n, "buffer_size")
}

// drop deletes the n oldest kept payloads and counts them.
func (p *Pusher) drop(n int, reason string) {
	if n == 0 {
		return
	}
	for _, k := range p.kept[:n] {
		p.keptSize -= len(k.data)
	}
	p.kept = slices.Delete(p.kept, 0, n)
	p.dropped.Add(uint64(n))
	p.buffered.Store(int64(len(p.kept)))
	level := slog.LevelWarn
	if p.dropLog {
		level = slog.LevelDebug
	}
	p.dropLog = true
	p.log.Log(context.Background(), level, "push data deleted", "payloads", n, "reason", reason)
}

// statusError is the error of a push that got a status other than 2xx.
type statusError struct {
	Code int    // HTTP status code.
	Body string // Start of the response body, at most 512 bytes.
}

// Error returns the status code and the start of the response body.
func (e *statusError) Error() string {
	text := fmt.Sprintf("push: status %d %s", e.Code, http.StatusText(e.Code))
	if e.Body != "" {
		text += ": " + e.Body
	}
	return text
}
