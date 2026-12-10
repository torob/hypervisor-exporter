// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

// Package esxi reads ESXi hosts directly through the vSphere API.
//
// A Client reads one host. It keeps one session, logs in again when the
// session ends, and waits after a failed login. Each read makes one
// RetrievePropertiesEx (plus ContinueRetrievePropertiesEx while a token comes
// back) and one QueryPerf call (more only after a ManagedObjectNotFound
// fault).
package esxi

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/torob/hypervisor-exporter/internal/esxi/perf"
	"github.com/torob/hypervisor-exporter/internal/metric"
	"github.com/torob/hypervisor-exporter/internal/sensor"
)

const userAgent = "hypervisor-exporter"

// Default values of the Options.
const (
	defaultInterval     = 60 * time.Second
	defaultLoginBackoff = 15 * time.Minute
)

// Limits of one read.
const (
	// maxPages is the largest number of RetrievePropertiesEx pages.
	maxPages = 1000
	// maxNotFound is the largest number of QueryPerf retries after a
	// ManagedObjectNotFound fault.
	maxNotFound = 3
)

// Options configures a Client.
type Options struct {
	// Host is the entry of esxi.hosts: host, host:port, an IPv6 address,
	// [IPv6] or [IPv6]:port. The default port is 443. It is also the value
	// of the host label.
	Host     string
	Username string
	Password string
	// RootCAs are the only CAs that the client trusts. The TLS server name
	// is the host without the port.
	RootCAs *x509.CertPool
	// Interval is esxi.interval (default 60s). The first query of an
	// entity asks for the samples of one interval (plus 2).
	Interval time.Duration
	// LoginBackoff is esxi.login_backoff (default 15m): the wait after a
	// login that failed with InvalidLogin.
	LoginBackoff time.Duration
	// Roles gives the role label of the sensors. It can be nil.
	Roles *sensor.Roles
	// Logger gets the log messages, with a host attribute. Nil: no logs.
	Logger *slog.Logger
	// Now returns the current time. Nil: time.Now.
	Now func() time.Time
}

// Client reads one ESXi host. It implements the loop.Reader interface.
// Read and Close can be called from different goroutines; they do not run
// at the same time.
type Client struct {
	opt    Options
	log    *slog.Logger
	t      *transport
	sem    chan struct{} // Held by Read and Close.
	closed bool

	backoffUntil atomic.Int64 // Unix ns; 0: no backoff.
	loginErr     error        // The error of the failed login.

	sess  session
	props *types.RetrievePropertiesEx // The property request (one for each session).
	state perf.State
	// autoStartLogged is true after the log message that the host has no
	// autostart settings. The client logs it one time.
	autoStartLogged bool
	// lastQuery is the local time of the last QueryPerf call that worked.
	// The maxSample of the next query uses only the local clock, because
	// the ESXi clock can be ahead or behind.
	lastQuery time.Time

	// Buffers that the reads use again.
	scratch scratch
	// Size of the last result, to size the next one.
	lastSamples, lastLabels int
}

// session holds the state of one login session.
type session struct {
	content  *types.ServiceContent
	loggedIn bool
	view     *types.ManagedObjectReference
	// autoStart is the autostart manager of the host (nil: the host has
	// none). It is set with props.
	autoStart *types.ManagedObjectReference
	host      *counterSet // nil: the counters are not read yet.
	vm        *counterSet
}

// New returns a client for one host. It does not connect to the host.
func New(opt Options) (*Client, error) {
	host, port, err := splitHost(opt.Host)
	if err != nil {
		return nil, err
	}
	if opt.Interval <= 0 {
		opt.Interval = defaultInterval
	}
	if opt.LoginBackoff <= 0 {
		opt.LoginBackoff = defaultLoginBackoff
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	log := opt.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	c := &Client{
		opt: opt,
		log: log.With(slog.String("host", opt.Host)),
		// Keep the connection open between two reads.
		t:   newTransport(net.JoinHostPort(host, port), host, opt.RootCAs, opt.Interval+30*time.Second),
		sem: make(chan struct{}, 1),
	}
	return c, nil
}

// splitHost splits an entry of esxi.hosts into the host and the port. The
// host has no brackets. The default port is 443.
func splitHost(entry string) (host, port string, err error) {
	if entry == "" {
		return "", "", errors.New("empty host entry")
	}
	if net.ParseIP(entry) != nil {
		return entry, "443", nil // IPv4 or IPv6 address without a port.
	}
	if strings.HasPrefix(entry, "[") && strings.HasSuffix(entry, "]") {
		ip := entry[1 : len(entry)-1]
		if net.ParseIP(ip) == nil {
			return "", "", fmt.Errorf("host entry %q: %q is not an IP address", entry, ip)
		}
		return ip, "443", nil
	}
	if !strings.Contains(entry, ":") {
		return entry, "443", nil
	}
	host, port, err = net.SplitHostPort(entry)
	if err != nil {
		return "", "", fmt.Errorf("host entry %q: %w", entry, err)
	}
	if host == "" || port == "" {
		return "", "", fmt.Errorf("host entry %q: host or port is empty", entry)
	}
	return host, port, nil
}

// InBackoff reports whether the client waits after a failed login. While it
// waits, Read fails at once.
func (c *Client) InBackoff() bool {
	until := c.backoffUntil.Load()
	return until != 0 && c.opt.Now().UnixNano() < until
}

// Read reads the host. It logs in if it has no session. If the session
// ended (NotAuthenticated, HTTP 401 or 403), it logs in again one time and
// reads again one time.
func (c *Client) Read(ctx context.Context) ([]metric.Sample, error) {
	select {
	case c.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-c.sem }()
	if c.closed {
		return nil, errors.New("client is closed")
	}
	if c.InBackoff() {
		until := time.Unix(0, c.backoffUntil.Load()).UTC().Format(time.RFC3339)
		return nil, fmt.Errorf("no login until %s after a failed login: %w", until, c.loginErr)
	}
	if c.backoffUntil.Load() != 0 {
		c.backoffUntil.Store(0)
		c.loginErr = nil
		c.log.Info("the wait after a failed login ended, logging in again")
	}
	c.t.left = maxReadBytes

	fresh := false
	if !c.sess.loggedIn {
		if err := c.login(ctx); err != nil {
			return nil, err
		}
		fresh = true
	}
	samples, err := c.read(ctx)
	if isAuthError(err) && !fresh {
		c.log.Info("session ended, logging in again", slog.Any("error", err))
		if err := c.login(ctx); err != nil {
			return nil, err
		}
		samples, err = c.read(ctx)
	}
	if isAuthError(err) {
		c.endSession() // The next read starts with a new login.
	}
	return samples, err
}

// endSession forgets the session.
func (c *Client) endSession() {
	c.sess = session{}
	c.t.cookie = nil
}

// Close logs out. It returns when ctx ends.
func (c *Client) Close(ctx context.Context) error {
	select {
	case c.sem <- struct{}{}:
	case <-ctx.Done():
		c.t.tr.CloseIdleConnections()
		return ctx.Err()
	}
	defer func() { <-c.sem }()
	c.closed = true
	c.t.left = maxReadBytes
	var err error
	if c.sess.loggedIn {
		_, err = methods.Logout(ctx, c.t, &types.Logout{This: *c.sess.content.SessionManager})
		if err != nil {
			err = fmt.Errorf("logout: %w", err)
		}
	}
	c.endSession()
	c.t.tr.CloseIdleConnections()
	return err
}

// login starts a new session: it reads the API version and the service
// content, checks that the host is an ESXi host, and logs in.
func (c *Client) login(ctx context.Context) error {
	c.endSession()
	version, err := c.t.vim25Version(ctx)
	if err != nil {
		return err
	}
	c.t.action = "urn:vim25/" + version

	res, err := methods.RetrieveServiceContent(ctx, c.t, &types.RetrieveServiceContent{
		This: types.ManagedObjectReference{Type: "ServiceInstance", Value: "ServiceInstance"},
	})
	if err != nil {
		return fmt.Errorf("retrieve service content: %w", err)
	}
	sc := &res.Returnval
	// Check the API type before the login, so that the exporter never
	// sends the password to a vCenter Server.
	switch api := sc.About.ApiType; api {
	case "HostAgent":
	case "VirtualCenter":
		return fmt.Errorf("the host is a vCenter Server (apiType %s), not an ESXi host", api)
	default:
		return fmt.Errorf("the host is not an ESXi host (apiType %q)", api)
	}
	if sc.SessionManager == nil || sc.ViewManager == nil || sc.PerfManager == nil {
		return errors.New("service content has no session, view or performance manager")
	}

	_, err = methods.Login(ctx, c.t, &types.Login{
		This:     *sc.SessionManager,
		UserName: c.opt.Username,
		Password: c.opt.Password,
	})
	if err != nil {
		if isInvalidLogin(err) {
			until := c.opt.Now().Add(c.opt.LoginBackoff)
			c.loginErr = errors.New("login: wrong user name or password (InvalidLogin)")
			c.backoffUntil.Store(until.UnixNano())
			// The loop logs the read error. Log the wait only at debug
			// level.
			c.log.Debug("login failed, waiting before the next login",
				slog.String("reason", "InvalidLogin"), slog.Time("until", until))
			return c.loginErr
		}
		return fmt.Errorf("login: %w", err)
	}
	c.backoffUntil.Store(0)
	c.loginErr = nil
	c.sess.content = sc
	c.sess.loggedIn = true
	c.log.Debug("logged in", slog.String("version", version))
	return nil
}

// prepare makes the container view, finds the autostart manager and reads
// the counter keys, once for each session.
func (c *Client) prepare(ctx context.Context) error {
	sc := c.sess.content
	if c.sess.view == nil {
		res, err := methods.CreateContainerView(ctx, c.t, &types.CreateContainerView{
			This:      *sc.ViewManager,
			Container: sc.RootFolder,
			Type:      []string{"HostSystem", "VirtualMachine", "Datastore"},
			Recursive: true,
		})
		if err != nil {
			return fmt.Errorf("create container view: %w", err)
		}
		view := res.Returnval
		c.sess.view = &view
		c.props = nil // A new view needs a new property request.
	}
	if c.props == nil {
		ref, err := c.autoStartManager(ctx)
		if err != nil {
			return err
		}
		c.sess.autoStart = ref
		c.props = propertyRequest(sc.PropertyCollector, *c.sess.view, ref)
	}
	if c.sess.host == nil {
		infos, err := c.perfCounters(ctx)
		if err != nil {
			return err
		}
		keys := counterKeys(infos)
		host, missingHost := resolve(hostCounters, keys)
		vm, missingVM := resolve(vmCounters, keys)
		if len(missingHost)+len(missingVM) > 0 {
			c.log.Info("the host does not have some performance counters",
				slog.Any("host_counters", missingHost), slog.Any("vm_counters", missingVM))
		}
		c.sess.host, c.sess.vm = &host, &vm
	}
	return nil
}

// autoStartManager returns the autostart manager of the host
// (configManager.autoStartManager), or nil if the host has none or if the
// account cannot read the property. Nil is not an error: the reads then
// have no autostart series.
func (c *Client) autoStartManager(ctx context.Context) (*types.ManagedObjectReference, error) {
	const path = "configManager.autoStartManager"
	res, err := methods.RetrievePropertiesEx(ctx, c.t, &types.RetrievePropertiesEx{
		This: c.sess.content.PropertyCollector,
		SpecSet: []types.PropertyFilterSpec{{
			ObjectSet: []types.ObjectSpec{viewObjectSpec(*c.sess.view)},
			PropSet:   []types.PropertySpec{{Type: "HostSystem", PathSet: []string{path}}},
		}},
	})
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if res.Returnval != nil {
		// Only the first HostSystem, as in inventory.add.
		for _, oc := range res.Returnval.Objects {
			if oc.Obj.Type != "HostSystem" {
				continue
			}
			for _, p := range oc.PropSet {
				if ref, ok := p.Val.(types.ManagedObjectReference); ok && p.Name == path {
					return &ref, nil
				}
			}
			break
		}
	}
	c.logNoAutoStart("the host has no autostart manager")
	return nil, nil
}

// logNoAutoStart logs at info level that the reads have no autostart
// series, one time for each client.
func (c *Client) logNoAutoStart(reason string) {
	if c.autoStartLogged {
		return
	}
	c.autoStartLogged = true
	c.log.Info("no autostart metrics: " + reason)
}

// perfCounters reads the perfCounter property of the performance manager.
func (c *Client) perfCounters(ctx context.Context) ([]types.PerfCounterInfo, error) {
	sc := c.sess.content
	res, err := methods.RetrievePropertiesEx(ctx, c.t, &types.RetrievePropertiesEx{
		This: sc.PropertyCollector,
		SpecSet: []types.PropertyFilterSpec{{
			ObjectSet: []types.ObjectSpec{{Obj: *sc.PerfManager}},
			PropSet:   []types.PropertySpec{{Type: "PerformanceManager", PathSet: []string{"perfCounter"}}},
		}},
	})
	if err != nil {
		return nil, fmt.Errorf("read perfCounter: %w", err)
	}
	if res.Returnval != nil {
		for _, oc := range res.Returnval.Objects {
			for _, p := range oc.PropSet {
				if a, ok := p.Val.(types.ArrayOfPerfCounterInfo); ok && p.Name == "perfCounter" {
					return a.PerfCounterInfo, nil
				}
			}
		}
	}
	return nil, errors.New("read perfCounter: no value")
}

// Properties of each object type.
var (
	hostProperties = []string{
		"summary.hardware", "summary.config.product", "hardware.systemInfo",
		"runtime.inMaintenanceMode", "overallStatus",
		"runtime.healthSystemRuntime", "config.network.pnic",
		"config.storageDevice.scsiLun",
	}
	vmProperties = []string{
		"name", "config.instanceUuid", "config.guestId", "config.hardware.numCPU",
		"config.hardware.memoryMB", "config.hardware.device", "runtime.powerState",
		"runtime.bootTime", "snapshot", "guest.toolsRunningStatus", "config.template",
	}
	datastoreProperties = []string{"summary"}
	autoStartProperties = []string{"config"}
)

// viewObjectSpec returns the object spec of the objects in the container
// view.
func viewObjectSpec(view types.ManagedObjectReference) types.ObjectSpec {
	return types.ObjectSpec{
		Obj:  view,
		Skip: types.NewBool(true),
		SelectSet: []types.BaseSelectionSpec{
			&types.TraversalSpec{Type: "ContainerView", Path: "view"},
		},
	}
}

// propertyRequest returns the RetrievePropertiesEx request of the
// container view and of the autostart manager. autoStart can be nil.
//
// The autostart manager has its own filter spec with
// reportMissingObjectsInResults: if the manager does not exist (the govmomi
// simulator has the reference but not the object), the result does not have
// it. Without this, the whole call fails with ManagedObjectNotFound.
func propertyRequest(collector, view types.ManagedObjectReference, autoStart *types.ManagedObjectReference) *types.RetrievePropertiesEx {
	req := &types.RetrievePropertiesEx{
		This: collector,
		SpecSet: []types.PropertyFilterSpec{{
			ObjectSet: []types.ObjectSpec{viewObjectSpec(view)},
			PropSet: []types.PropertySpec{
				{Type: "HostSystem", PathSet: hostProperties},
				{Type: "VirtualMachine", PathSet: vmProperties},
				{Type: "Datastore", PathSet: datastoreProperties},
			},
		}},
	}
	if autoStart != nil {
		req.SpecSet = append(req.SpecSet, types.PropertyFilterSpec{
			ObjectSet:                     []types.ObjectSpec{{Obj: *autoStart}},
			PropSet:                       []types.PropertySpec{{Type: "HostAutoStartManager", PathSet: autoStartProperties}},
			ReportMissingObjectsInResults: types.NewBool(true),
		})
	}
	return req
}

// read makes one read in the current session.
func (c *Client) read(ctx context.Context) ([]metric.Sample, error) {
	if err := c.prepare(ctx); err != nil {
		return nil, err
	}
	// Keep no reference to the decoded responses after the read, also
	// after an error.
	defer c.scratch.newInventory()
	inv, err := c.inventory(ctx)
	if err != nil {
		return nil, err
	}
	if c.sess.autoStart != nil && inv.autoStart == nil {
		// For example NoPermission in the missing set.
		c.logNoAutoStart("cannot read the config of the autostart manager " + c.sess.autoStart.Value)
	}
	res, err := c.queryPerf(ctx, inv)
	if err != nil {
		return nil, err
	}
	return c.samples(inv, res), nil
}

// inventory reads the properties of the host, the VMs and the datastores.
func (c *Client) inventory(ctx context.Context) (*inventory, error) {
	res, err := methods.RetrievePropertiesEx(ctx, c.t, c.props)
	if err != nil {
		return nil, fmt.Errorf("retrieve properties: %w", err)
	}
	inv := c.scratch.newInventory()
	var tokens map[string]bool // The tokens of the read, made at the first token.
	for pages := 1; res.Returnval != nil; pages++ {
		inv.add(res.Returnval.Objects)
		token := res.Returnval.Token
		if token == "" {
			break
		}
		if pages >= maxPages {
			return nil, fmt.Errorf("retrieve properties: more than %d pages", maxPages)
		}
		if tokens == nil {
			tokens = make(map[string]bool)
		}
		if tokens[token] {
			return nil, errors.New("retrieve properties: a page token came again")
		}
		tokens[token] = true
		next, err := methods.ContinueRetrievePropertiesEx(ctx, c.t, &types.ContinueRetrievePropertiesEx{
			This:  c.props.This,
			Token: token,
		})
		if err != nil {
			return nil, fmt.Errorf("continue retrieve properties: %w", err)
		}
		res = &types.RetrievePropertiesExResponse{Returnval: &next.Returnval}
	}
	if inv.host == nil {
		return nil, errors.New("retrieve properties: the inventory has no HostSystem")
	}
	inv.sort()
	return inv, nil
}

// queryPerf makes one QueryPerf call for the host and each powered-on VM.
// If the call fails with ManagedObjectNotFound for an entity of the query
// (a VM was removed after the property read), it calls QueryPerf again
// without that entity, at most maxNotFound times.
func (c *Client) queryPerf(ctx context.Context, inv *inventory) ([]types.BasePerfEntityMetricBase, error) {
	now := c.opt.Now()
	specs := c.scratch.specs[:0]
	add := func(ref types.ManagedObjectReference, ids []types.PerfMetricId) {
		if len(ids) == 0 {
			// An empty list would return all counters.
			return
		}
		// An entity with state was in the last query that worked.
		since := c.opt.Interval
		if _, ok := c.state.Newest(ref.Value); ok {
			since = now.Sub(c.lastQuery)
		}
		specs = append(specs, types.PerfQuerySpec{
			Entity:     ref,
			MaxSample:  perf.MaxSample(since, c.opt.Interval),
			MetricId:   ids,
			IntervalId: 20,
			Format:     string(types.PerfFormatNormal),
		})
	}
	add(inv.host.ref, c.sess.host.ids)
	for i := range inv.vms {
		if vm := &inv.vms[i]; vm.running() {
			add(vm.ref, c.sess.vm.ids)
		}
	}
	defer func() {
		clear(specs) // Do not keep the references until the next read.
		c.scratch.specs = specs
	}()
	for retry := 0; len(specs) > 0; retry++ {
		res, err := methods.QueryPerf(ctx, c.t, &types.QueryPerf{
			This:      *c.sess.content.PerfManager,
			QuerySpec: specs,
		})
		if err == nil {
			c.lastQuery = now
			return res.Returnval, nil
		}
		i := -1
		if ref, ok := notFoundObject(err); ok && retry < maxNotFound {
			i = slices.IndexFunc(specs, func(s types.PerfQuerySpec) bool {
				return s.Entity.Type == ref.Type && s.Entity.Value == ref.Value
			})
		}
		if i < 0 {
			return nil, fmt.Errorf("query perf: %w", err)
		}
		c.log.Debug("an entity of the performance query is not found, querying without it",
			slog.String("entity", specs[i].Entity.Value))
		specs = slices.Delete(specs, i, i+1)
	}
	return nil, nil
}
