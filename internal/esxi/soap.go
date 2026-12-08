// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package esxi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
	"github.com/vmware/govmomi/vim25/xml"
)

// Limits of the response bodies.
const (
	// maxResponse limits the size of one response body.
	maxResponse = 32 << 20
	// maxReadBytes limits the size of all response bodies of one read.
	maxReadBytes = 64 << 20
)

// Errors for a response body that is larger than a limit.
var (
	errTooLarge     = errors.New("response is larger than 32 MiB")
	errReadTooLarge = errors.New("the responses of one read are larger than 64 MiB")
)

// transport sends SOAP requests to one host. It implements
// soap.RoundTripper for the vim25/methods functions. It keeps the session
// cookie. It is not safe for concurrent use.
type transport struct {
	client  http.Client
	tr      *http.Transport
	url     string // https://<host:port>/sdk
	base    string // https://<host:port>
	action  string // SOAPAction: urn:vim25/<version>
	cookie  *http.Cookie
	typeFn  types.Func
	perfReq int // Size of the last QueryPerf request, to size the next one.
	reader  *bufio.Reader
	limited limitedReader
	// left is the number of response bytes that the current read can
	// still get (maxReadBytes at the start of a read).
	left int64
}

// requestContextKey is the context key of the context of a request. The
// TLS dialer uses it: net/http gives the dialer a context without the
// cancellation of the request.
type requestContextKey struct{}

func newTransport(hostPort, serverName string, roots *x509.CertPool, idle time.Duration) *transport {
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		MaxVersion: tls.VersionTLS13,
		RootCAs:    roots,
		ServerName: serverName,
	}
	if roots == nil {
		// No roots: no certificate can be verified. An empty pool makes
		// sure that the system roots are not used.
		cfg.RootCAs = x509.NewCertPool()
	}
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{KeepAlive: 30 * time.Second},
		Config:    cfg,
	}
	tr := &http.Transport{
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialTLS(ctx, dialer, network, addr)
		},
		MaxIdleConns:          1,
		MaxIdleConnsPerHost:   1,
		IdleConnTimeout:       idle,
		ExpectContinueTimeout: time.Second,
	}
	t := &transport{
		tr:     tr,
		base:   "https://" + hostPort,
		url:    "https://" + hostPort + "/sdk",
		typeFn: types.TypeFunc(),
		left:   maxReadBytes,
	}
	t.client = http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return t
}

// dialTLS dials with a context that ends when the dial context or the
// request context ends. net/http gives the dialer a context without the
// cancellation of the request, so that a hung TLS handshake would not stop
// at the end of the read.
func dialTLS(ctx context.Context, d *tls.Dialer, network, addr string) (net.Conn, error) {
	if rc, ok := ctx.Value(requestContextKey{}).(context.Context); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(rc, cancel)
		defer stop()
	}
	return d.DialContext(ctx, network, addr)
}

// statusError is an HTTP response with a status that is not 200 or 500.
type statusError struct {
	code   int
	status string
}

func (e *statusError) Error() string { return "HTTP status " + e.status }

// faultError is a SOAP fault.
type faultError struct {
	fault *soap.Fault
}

func (e *faultError) Error() string {
	msg := strings.TrimSpace(e.fault.String)
	name := faultName(e.fault.Detail.Fault)
	switch {
	case name == "":
		return "SOAP fault: " + msg
	case msg == "" || msg == name:
		return "SOAP fault " + name
	}
	return "SOAP fault " + name + ": " + msg
}

// faultName returns the vim25 type name of a fault, for example
// "NotAuthenticated".
func faultName(f types.AnyType) string {
	if f == nil {
		return ""
	}
	name := fmt.Sprintf("%T", f)
	name = strings.TrimPrefix(name, "*")
	return strings.TrimPrefix(name, "types.")
}

// isAuthError reports whether err means that the session is not valid: a
// NotAuthenticated fault or HTTP status 401 or 403.
func isAuthError(err error) bool {
	var se *statusError
	if errors.As(err, &se) {
		return se.code == http.StatusUnauthorized || se.code == http.StatusForbidden
	}
	var fe *faultError
	if errors.As(err, &fe) {
		switch fe.fault.Detail.Fault.(type) {
		case types.NotAuthenticated, *types.NotAuthenticated:
			return true
		}
	}
	return false
}

// notFoundObject returns the object of a ManagedObjectNotFound fault.
func notFoundObject(err error) (types.ManagedObjectReference, bool) {
	var fe *faultError
	if errors.As(err, &fe) {
		switch f := fe.fault.Detail.Fault.(type) {
		case types.ManagedObjectNotFound:
			return f.Obj, true
		case *types.ManagedObjectNotFound:
			return f.Obj, true
		}
	}
	return types.ManagedObjectReference{}, false
}

// isInvalidLogin reports whether err is an InvalidLogin fault.
func isInvalidLogin(err error) bool {
	var fe *faultError
	if errors.As(err, &fe) {
		switch fe.fault.Detail.Fault.(type) {
		case types.InvalidLogin, *types.InvalidLogin:
			return true
		}
	}
	return false
}

// RoundTrip sends one SOAP request and decodes the response into res.
func (t *transport) RoundTrip(ctx context.Context, req, res soap.HasFault) error {
	// A new buffer for each request: net/http can still write the body of
	// a request after the response came. The QueryPerf request is the
	// large one.
	size := 2048
	_, isPerf := req.(*methods.QueryPerfBody)
	if isPerf {
		size = max(size, t.perfReq)
	}
	buf := bytes.NewBuffer(make([]byte, 0, size))
	buf.WriteString(xml.Header)
	if err := xml.NewEncoder(buf).Encode(soap.Envelope{Body: req}); err != nil {
		return fmt.Errorf("encode request: %w", err)
	}
	if isPerf {
		t.perfReq = buf.Len() + buf.Len()/8
	}
	hreq, err := t.newRequest(ctx, http.MethodPost, t.url, bytes.NewReader(buf.Bytes()))
	if err != nil {
		return err
	}
	hreq.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	hreq.Header.Set("SOAPAction", t.action)
	return t.do(hreq, func(resp *http.Response, body io.Reader) error {
		switch resp.StatusCode {
		case http.StatusOK, http.StatusInternalServerError:
			// A fault has status 500 and a SOAP body.
		default:
			return &statusError{code: resp.StatusCode, status: resp.Status}
		}
		dec := xml.NewDecoder(body)
		dec.TypeFunc = t.typeFn
		if err := dec.Decode(&soap.Envelope{Body: res}); err != nil {
			if errors.Is(err, t.limited.err) {
				return t.limited.err
			}
			return fmt.Errorf("decode response: %w", err)
		}
		if f := res.Fault(); f != nil {
			return &faultError{fault: f}
		}
		return nil
	})
}

// get sends a GET request for a path of the host.
func (t *transport) get(ctx context.Context, path string, f func(io.Reader) error) error {
	hreq, err := t.newRequest(ctx, http.MethodGet, t.base+path, http.NoBody)
	if err != nil {
		return err
	}
	return t.do(hreq, func(resp *http.Response, body io.Reader) error {
		if resp.StatusCode != http.StatusOK {
			return &statusError{code: resp.StatusCode, status: resp.Status}
		}
		return f(body)
	})
}

func (t *transport) newRequest(ctx context.Context, method, url string, body io.Reader) (*http.Request, error) {
	dctx := context.WithValue(ctx, requestContextKey{}, ctx)
	hreq, err := http.NewRequestWithContext(dctx, method, url, body)
	if err != nil {
		return nil, fmt.Errorf("make request: %w", err)
	}
	hreq.Header.Set("User-Agent", userAgent)
	if t.cookie != nil {
		hreq.AddCookie(t.cookie)
	}
	return hreq, nil
}

// do sends the request, keeps a new session cookie, calls f with the
// limited body, and then reads the rest of the body, so that the connection
// can be used again.
func (t *transport) do(hreq *http.Request, f func(*http.Response, io.Reader) error) error {
	resp, err := t.client.Do(hreq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	for _, c := range resp.Cookies() {
		if c.Name == soap.SessionCookieName {
			t.cookie = c // AddCookie uses only the name and the value.
		}
	}
	t.limited = limitedReader{r: resp.Body, n: maxResponse, err: errTooLarge}
	if t.left < maxResponse {
		t.limited.n, t.limited.err = max(t.left, 0), errReadTooLarge
	}
	start := t.limited.n
	if t.reader == nil {
		t.reader = bufio.NewReaderSize(&t.limited, 16<<10)
	} else {
		t.reader.Reset(&t.limited)
	}
	err = f(resp, t.reader)
	t.left -= start - t.limited.n
	if err == nil {
		// Read the rest (normally nothing), but not without a limit.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	}
	t.reader.Reset(nil)
	t.limited.r = nil
	return err
}

// limitedReader returns err after n bytes.
type limitedReader struct {
	r   io.Reader
	n   int64
	err error
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.n <= 0 {
		return 0, l.err
	}
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}
	n, err := l.r.Read(p)
	l.n -= int64(n)
	return n, err
}

// serviceVersions is the document /sdk/vimServiceVersions.xml.
type serviceVersions struct {
	Namespaces []struct {
		Name    string `xml:"name"`
		Version string `xml:"version"`
	} `xml:"namespace"`
}

// vim25Version reads the newest urn:vim25 version from
// /sdk/vimServiceVersions.xml.
func (t *transport) vim25Version(ctx context.Context) (string, error) {
	var version string
	err := t.get(ctx, "/sdk/vimServiceVersions.xml", func(r io.Reader) error {
		var v serviceVersions
		if err := xml.NewDecoder(r).Decode(&v); err != nil {
			return fmt.Errorf("decode: %w", err)
		}
		for _, ns := range v.Namespaces {
			if strings.TrimSpace(ns.Name) == "urn:vim25" {
				version = strings.TrimSpace(ns.Version)
			}
		}
		if version == "" {
			return errors.New("no urn:vim25 version")
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("read vimServiceVersions.xml: %w", err)
	}
	return version, nil
}
