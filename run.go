package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/denisbrodbeck/machineid"

	"github.com/nextdns/nextdns/arp"
	"github.com/nextdns/nextdns/config"
	"github.com/nextdns/nextdns/ctl"
	"github.com/nextdns/nextdns/discovery"
	"github.com/nextdns/nextdns/host"
	"github.com/nextdns/nextdns/host/service"
	"github.com/nextdns/nextdns/hosts"
	"github.com/nextdns/nextdns/internal/resolved"
	"github.com/nextdns/nextdns/ndp"
	"github.com/nextdns/nextdns/netstatus"
	"github.com/nextdns/nextdns/proxy"
	"github.com/nextdns/nextdns/resolver"
	"github.com/nextdns/nextdns/resolver/endpoint"
	"github.com/nextdns/nextdns/resolver/query"
	"github.com/nextdns/nextdns/router"
)

type proxySvc struct {
	proxy.Proxy
	log      host.Logger
	resolver *resolver.DNS
	stopFunc func()
	stopped  chan struct{}

	// OnInit is called every time the proxy is started or restarted. The ctx is
	// cancelled on stop or restart.
	OnInit []func(ctx context.Context)

	// OnStarted is called once the daemon is fully started.
	OnStarted []func(context.Context)

	// OnStopped is called once the daemon is full stopped.
	OnStopped []func()
}

func (p *proxySvc) Start() error {
	return p.StartContext(context.Background())
}

func (p *proxySvc) StartContext(ctx context.Context) (err error) {
	p.log.Infof("Starting NextDNS %s/%s on %s", version, platform, strings.Join(p.Addrs, ", "))
	backoff := 100 * time.Millisecond
	for {
		if err = p.start(); err != nil {
			if isErrNetUnreachable(err) {
				p.log.Infof("Network not yet ready, waiting")
				time.Sleep(backoff)
				backoff <<= 1
				continue
			}
			return err
		}
		break
	}
	for _, f := range p.OnStarted {
		f(ctx)
	}
	return nil
}

func isErrNetUnreachable(err error) bool {
	if strings.Contains(err.Error(), "network is unreachable") {
		return true
	}
	for ; err != nil; err = errors.Unwrap(err) {
		if sysErr, ok := err.(*os.SyscallError); ok {
			return sysErr.Err == syscall.ENETUNREACH
		}
	}
	return false
}

func (p *proxySvc) start() (err error) {
	errC := make(chan error)
	var ctx context.Context
	go func() {
		ctx, p.stopFunc = context.WithCancel(context.Background())
		defer p.stopFunc()
		p.stopped = make(chan struct{})
		defer close(p.stopped)
		for _, f := range p.OnInit {
			go f(ctx)
		}
		if err = p.ListenAndServe(ctx); err != nil && !errors.Is(err, context.Canceled) {
			select {
			case errC <- err:
			default:
			}
		}
	}()
	select {
	case err := <-errC:
		return err
	case <-time.After(5 * time.Second):
	}
	return nil
}

func (p *proxySvc) Restart() error {
	p.log.Infof("Restarting NextDNS %s/%s on %s", version, platform, strings.Join(p.Addrs, ", "))
	_ = p.stop()
	return p.start()
}

func (p *proxySvc) Stop() error {
	p.log.Infof("Stopping NextDNS %s/%s", version, platform)
	if p.stop() {
		for _, f := range p.OnStopped {
			f()
		}
	}
	p.log.Infof("NextDNS %s/%s stopped", version, platform)
	return nil
}

func (p *proxySvc) stop() bool {
	if p.stopFunc == nil {
		return false
	}
	p.stopFunc()
	p.stopFunc = nil
	<-p.stopped
	return true
}

func (p *proxySvc) Log(msg string) {
	p.log.Info(msg)
}

func run(args []string) error {
	cmd := args[0]
	args = args[1:]
	var c config.Config
	// When running interactive, ignore config file unless explicitly specified.
	useStorage := service.CurrentRunMode() == service.RunModeService
	c.Parse("nextdns "+cmd, args, useStorage)
	if err := c.Validate(); err != nil {
		return err
	}
	log, err := host.NewLogger("nextdns")
	if err != nil {
		log = host.NewConsoleLogger("nextdns")
		log.Warningf("Service logger error (switching to console): %v", err)
	}
	p := &proxySvc{
		log: log,
	}
	maybeUseResolvedCompatListen(&c, log)

	ctl := ctl.Server{
		Addr: c.Control,
		OnConnect: func(c net.Conn) {
			log.Infof("Control client connected: %v", c)
		},
		OnDisconnect: func(c net.Conn) {
			log.Infof("Control client disconnected: %v", c)
		},
		OnEvent: func(c net.Conn, e ctl.Event) {
			log.Infof("Control client sent event: %v: %s(%v)", c, e.Name, e.Data)
		},
	}
	if err := ctl.Start(); err != nil {
		log.Errorf("Cannot start control server: %v", err)
	}
	defer func() { _ = ctl.Stop() }()
	ctl.Command("trace", func(data any) any {
		buf := make([]byte, 100*1024)
		n := runtime.Stack(buf, true)
		return string(buf[:n])
	})
	ctl.Command("ndp", func(data any) any {
		t, err := ndp.Get()
		if err != nil {
			return err.Error()
		}
		var sb strings.Builder
		for _, i := range t {
			fmt.Fprintf(&sb, "%s %s\n", i.IP, i.MAC)
		}
		return sb.String()
	})
	ctl.Command("arp", func(data any) any {
		t, err := arp.Get()
		if err != nil {
			return err.Error()
		}
		var sb strings.Builder
		for _, i := range t {
			fmt.Fprintf(&sb, "%s %s\n", i.IP, i.MAC)
		}
		return sb.String()
	})

	if c.SetupRouter {
		r := router.New()
		if err := r.Configure(&c); err != nil {
			log.Errorf("Configuring %s router: %v", r, err)
		}
		p.OnStarted = append(p.OnStarted, func(ctx context.Context) {
			log.Infof("Setting up %s router", r)
			setup := r.Setup
			if r, ok := r.(interface{ SetupContext(context.Context) error }); ok {
				setup = func() error { return r.SetupContext(ctx) }
			}
			if err := setup(); err != nil {
				log.Errorf("Setting up %s router: %v", r, err)
			}
		})
		p.OnStopped = append(p.OnStopped, func() {
			log.Infof("Restore %s router settings", r)
			if err := r.Restore(); err != nil {
				log.Errorf("Restore %s router settings: %v", r, err)
			}
		})
	}

	if c.AutoActivate && runtime.GOOS == "linux" {
		p.OnInit = append(p.OnInit, func(ctx context.Context) {
			// systemd-resolved does not guarantee PropertiesChanged signals for
			// per-link DNS, so periodically repair configuration replaced by a
			// network manager after activation.
			ticker := time.NewTicker(10 * time.Second)
			defer ticker.Stop()
			var lastErr string
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					repaired, err := ensureActivated(c)
					if err != nil {
						if msg := err.Error(); msg != lastErr {
							log.Errorf("Ensure system DNS: %v", err)
							lastErr = msg
						}
						continue
					}
					lastErr = ""
					if repaired {
						log.Info("Reactivated system DNS")
					}
				}
			}
		})
	}
	if c.AutoActivate {
		p.OnStarted = append(p.OnStarted, func(ctx context.Context) {
			log.Info("Activating")
			if err := activate(c); err != nil {
				log.Errorf("Activate: %v", err)
			}
		})
		p.OnStopped = append(p.OnStopped, func() {
			log.Info("Deactivating")
			if err := deactivate(); err != nil {
				log.Errorf("Deactivate: %v", err)
			}
		})
	}

	p.resolver = &resolver.DNS{
		MaxInflightRequests: c.MaxInflightUpstreamRequests,
		DOH: resolver.DOH{
			ExtraHeaders: http.Header{
				"User-Agent": []string{fmt.Sprintf("nextdns-cli/%s (%s; %s; %s)", version, platform, runtime.GOARCH, host.InitType())},
			},
		},
		Manager: nextdnsEndpointManager(log, &c, host.DNS, date),
	}

	cacheSize, err := config.ParseBytes(c.CacheSize)
	if err != nil {
		return fmt.Errorf("%s: cannot parse cache size: %v", c.CacheSize, err)
	}
	var sharedCache resolver.Cacher
	var cacheMaxAge uint32
	if cacheSize > 0 {
		cc, err := resolver.NewByteCache(cacheSize, c.CacheMetrics)
		if err != nil {
			log.Errorf("Cache init failed: %v", err)
		} else {
			cacheMaxAge = uint32(c.CacheMaxAge / time.Second)
			sharedCache = cc
			p.resolver.DNS53.Cache = cc
			p.resolver.DNS53.CacheMaxAge = cacheMaxAge
			p.resolver.DOH.Cache = cc
			p.resolver.DOH.CacheMaxAge = cacheMaxAge
			if c.CacheMetrics {
				ctl.Command("cache-metrics", func(data any) any {
					m := cc.Metrics()
					if m == nil {
						return nil
					}
					return map[string]uint64{
						"hits":          m.Hits(),
						"misses":        m.Misses(),
						"ratio":         uint64(m.Ratio() * 1000), // per-mille for stable JSON type
						"keys_added":    m.KeysAdded(),
						"keys_updated":  m.KeysUpdated(),
						"keys_evicted":  m.KeysEvicted(),
						"cost_added":    m.CostAdded(),
						"cost_evicted":  m.CostEvicted(),
						"sets_dropped":  m.SetsDropped(),
						"sets_rejected": m.SetsRejected(),
						"gets_dropped":  m.GetsDropped(),
						"gets_kept":     m.GetsKept(),
					}
				})
			}
			ctl.Command("cache-stats", func(data any) any {
				return p.resolver.CacheStats()
			})
		}
	}
	maxTTL := uint32(c.MaxTTL / time.Second)
	p.resolver.DNS53.MaxTTL = maxTTL
	p.resolver.DOH.MaxTTL = maxTTL

	var profiles atomic.Pointer[config.Profiles]
	profiles.Store(&c.Profile) // The watcher replaces the parsed rules with resolved copies.
	if len(c.Profile) == 0 || (len(c.Profile) == 1 && c.Profile.Get(nil, nil, nil) != "") {
		// Optimize for no dynamic configuration.
		profileID := c.Profile.Get(nil, nil, nil)
		profileURL := "https://dns.nextdns.io/" + profileID
		p.resolver.DOH.GetProfileURL = func(q query.Query) (string, string) {
			return profileURL, profileID
		}
	} else {
		hasUserRules := c.Profile.HasUserRules()
		p.resolver.DOH.GetProfileURL = func(q query.Query) (string, string) {
			var user string
			if hasUserRules && q.PeerIP.IsLoopback() {
				user = host.ActiveUser()
			}
			profileID := profiles.Load().GetWithUser(q.PeerIP, q.LocalIP, q.MAC, user)
			return "https://dns.nextdns.io/" + profileID, profileID
		}
	}

	p.Proxy = proxy.Proxy{
		Addrs:               c.Listens,
		Upstream:            p.resolver,
		BogusPriv:           c.BogusPriv,
		Timeout:             c.Timeout,
		MaxInflightRequests: c.MaxInflightRequests,
	}

	discoverHosts := &discovery.Hosts{OnError: func(err error) { log.Errorf("hosts: %v", err) }}
	if c.UseHosts {
		p.Proxy.LocalResolver = discovery.Resolver{discoverHosts}
	}
	localhostMode := isLocalhostMode(&c)
	if c.ReportClientInfo {
		// Only enable discovery if configured to listen to requests outside
		// the local host or if setup router is on.
		enableDiscovery := !localhostMode
		if !enableDiscovery {
			log.Warningf("report-client-info is enabled but client discovery is disabled because NextDNS is listening on a loopback address only (%s); devices will appear in the dashboard without names. Set a non-loopback listen address (e.g. 0.0.0.0:53) to enable discovery.", strings.Join(c.Listens, ", "))
		}
		var r discovery.Resolver
		if enableDiscovery {
			discoverDHCP := &discovery.DHCP{OnError: func(err error) { log.Errorf("dhcp: %v", err) }}
			discoverDNS := &discovery.DNS{Upstream: c.DiscoveryDNS}
			var discoverMDNS discovery.Source = discovery.Dummy{}
			if c.MDNS != "disabled" {
				mdns := &discovery.MDNS{OnError: func(err error) { log.Errorf("mdns: %v", err) }}
				discoverMDNS = mdns
				p.OnInit = append(p.OnInit, func(ctx context.Context) {
					log.Info("Starting mDNS discovery")
					if err := mdns.Start(ctx, c.MDNS); err != nil {
						log.Errorf("Cannot start mDNS: %v", err)
					}
				})
			}
			discoveryResolver := discovery.Resolver{discoverMDNS, discoverDHCP}
			if c.DiscoveryDNS != "" {
				// Only include discovery DNS as discovery resolver if
				// explicitly specified as auto-discovered DNS discovery can
				// create loops.
				discoveryResolver = append(discovery.Resolver{discoverDNS}, discoveryResolver...)
			}
			p.Proxy.DiscoveryResolver = discoveryResolver
			r = discovery.Resolver{
				discoverHosts,
				&discovery.Merlin{OnError: func(err error) { log.Errorf("merlin: %v", err) }},
				&discovery.Ubios{OnError: func(err error) { log.Errorf("ubios: %v", err) }},
				&discovery.Firewalla{OnError: func(err error) { log.Errorf("firewalla: %v", err) }},
				discoverMDNS,
				discoverDHCP,
				discoverDNS,
			}
			ctl.Command("discovered", func(data any) any {
				d := map[string]map[string][]string{}
				r.Visit(func(source, name string, addrs []string) {
					if d[source] == nil {
						d[source] = map[string][]string{}
					}
					d[source][name] = addrs
				})
				return d
			})
		}
		setupClientReporting(p, r)
	}
	if p.Proxy.DiscoveryResolver == nil && c.DiscoveryDNS != "" {
		p.Proxy.DiscoveryResolver = &discovery.DNS{Upstream: c.DiscoveryDNS}
	}

	if len(c.Forwarders) > 0 {
		// Append default doh server at the end of the forwarder list as a catch all.
		fwd := make(config.Forwarders, 0, len(c.Forwarders)+1)
		fwd = append(fwd, c.Forwarders...)
		fwd = append(fwd, config.Resolver{Resolver: p.resolver})
		for i := range fwd {
			if r, ok := fwd[i].Resolver.(*resolver.DNS); ok {
				r.MaxInflightRequests = c.MaxInflightUpstreamRequests
				if sharedCache != nil {
					r.DNS53.Cache = sharedCache
					r.DNS53.CacheMaxAge = cacheMaxAge
					r.DOH.Cache = sharedCache
					r.DOH.CacheMaxAge = cacheMaxAge
				}
			}
		}
		p.Upstream = &fwd
	}

	p.QueryLog = func(q proxy.QueryInfo) {
		if !c.LogQueries && q.Error == nil {
			return
		}
		sourceIP := q.SourceIP.String()
		if sourceIP == "<nil>" || sourceIP == "" {
			sourceIP = "unknown"
		}
		clientIP := q.PeerIP.String()
		if clientIP == "<nil>" || clientIP == "" {
			clientIP = "unknown"
		}
		var errStr string
		dur := "cached"
		if q.Error != nil {
			errStr = ": " + q.Error.Error()
			if q.FromCache {
				dur = "cache fallback"
			}
		}
		if !q.FromCache {
			dur = fmt.Sprintf("%dms", q.Duration/time.Millisecond)
		}
		profile := q.Profile
		if profile == "" {
			profile = "none"
		}
		log.Infof("Query %s:%d %s/%d %s %s %s %s (qry=%d/res=%d) %s %s%s",
			sourceIP,
			q.RemotePort,
			q.Protocol,
			q.LocalPort,
			clientIP,
			q.Type,
			q.Name,
			profile,
			q.QuerySize,
			q.ResponseSize,
			dur,
			q.UpstreamTransport,
			errStr)
	}
	p.InfoLog = func(msg string) {
		log.Info(msg)
	}
	p.ErrorLog = func(err error) {
		log.Error(err)
	}
	hasInterfaceRules := c.Profile.HasInterfaceRules()
	if localhostMode || hasInterfaceRules {
		// Keep one watcher across listener startup retries and restarts.
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var requestRetest func()
		if localhostMode {
			requestRetest = startEndpointRetests(ctx, func(ctx context.Context) {
				if err := p.resolver.Manager.Test(ctx); err != nil && !errors.Is(err, context.Canceled) {
					log.Errorf("Test after network change failed: %v", err)
				}
			})
		}
		go netstatus.Watch(ctx, func(change netstatus.Change, ifaces []netstatus.Interface) {
			if hasInterfaceRules {
				updated := c.Profile.WithInterfaces(ifaces)
				profiles.Store(&updated)
			}
			if requestRetest == nil || !change.Changed() {
				return
			}
			log.Infof("Network change detected: %s", change)
			requestRetest()
		}, func(err error) { log.Errorf("Check network interfaces: %v", err) })
	}

	if err = service.Run("nextdns", p); err != nil {
		log.Errorf("Startup failed: %v", err)
		return err
	}
	return nil
}

// Keep one pending retest while the worker probes endpoints on the current network.
func startEndpointRetests(ctx context.Context, test func(context.Context)) func() {
	requests := make(chan struct{}, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-requests:
				if ctx.Err() != nil {
					return
				}
				probeCtx, cancel := context.WithTimeout(ctx, endpoint.DefaultBackgroundTestTimeout)
				test(probeCtx)
				cancel()
			}
		}
	}()
	return func() {
		select {
		case requests <- struct{}{}:
		default:
		}
	}
}

// isLocalhostMode returns true if listen is only listening for the local host.
func isLocalhostMode(c *config.Config) bool {
	if c.SetupRouter {
		// The listen arg is irrelevant when in router mode.
		return false
	}
	for _, listen := range c.Listens {
		if host, _, err := net.SplitHostPort(listen); err == nil {
			switch host {
			case "localhost", "127.0.0.1", "::1":
				continue
			}
			if ips := hosts.LookupHost(host); len(ips) > 0 {
				for _, ip := range ips {
					if !net.ParseIP(ip).IsLoopback() {
						return false
					}
				}
			} else if !net.ParseIP(host).IsLoopback() {
				return false
			}
		}
	}
	return true
}

func maybeUseResolvedCompatListen(c *config.Config, log host.Logger) {
	if runtime.GOOS != "linux" || c.SetupRouter || !resolved.Available() {
		return
	}
	// Keep explicit listen configurations untouched. Only auto-adjust the
	// default single listen value.
	if len(c.Listens) != 1 || c.Listens[0] != "localhost:53" {
		return
	}
	stub, err := resolved.Stub()
	if err != nil || !stub.Enabled {
		return
	}
	if !resolvedStubConflictsWithLocalhost(stub.Addrs) {
		return
	}
	log.Warningf("systemd-resolved detected, switching runtime listen port to 5354 to avoid port 53 conflict")
	c.Listens = []string{"localhost:5354"}
}

func resolvedStubConflictsWithLocalhost(stubAddrs []net.IP) bool {
	if len(stubAddrs) == 0 {
		return false
	}
	if ips := hosts.LookupHost("localhost"); len(ips) > 0 {
		for _, localhostAddr := range ips {
			ip := net.ParseIP(localhostAddr)
			if ip == nil {
				continue
			}
			for _, stub := range stubAddrs {
				if stub.Equal(ip) {
					return true
				}
			}
		}
	}
	return false
}

// nextdnsEndpointManager returns an endpoint.Manager configured to connect to
// NextDNS using different steering techniques.
func nextdnsEndpointManager(log host.Logger, c *config.Config, systemDNS func() []string, buildDate string) *endpoint.Manager {
	m := &endpoint.Manager{
		Providers: []endpoint.Provider{
			// Prefer unicast routing.
			&endpoint.SourceHTTPSSVCProvider{
				Hostname: "dns.nextdns.io",
				Source:   endpoint.MustNew("https://dns.nextdns.io#45.90.28.0,2a07:a8c0::,45.90.30.0,2a07:a8c1::"),
			},
			// Try routing without anycast bootstrap.
			// TOFIX: this creates circular dependency if the /etc/resolv.conf is setup to localhost.
			// &endpoint.SourceHTTPSSVCProvider{
			// 	Hostname: "dns.nextdns.io",
			// 	Source:   endpoint.MustNew("https://dns.nextdns.io"),
			// },
			// Fallback on anycast.
			endpoint.StaticProvider([]endpoint.Endpoint{
				endpoint.MustNew("https://dns1.nextdns.io#45.90.28.0,2a07:a8c0::"),
				endpoint.MustNew("https://dns2.nextdns.io#45.90.30.0,2a07:a8c1::"),
			}),
		},
		InitEndpoint: endpoint.MustNew("https://dns.nextdns.io#45.90.28.0,2a07:a8c0::,45.90.30.0,2a07:a8c1::"),
		OnError: func(e endpoint.Endpoint, err error) {
			log.Warningf("Endpoint failed: %v: %v", e, err)
		},
		OnProviderError: func(p endpoint.Provider, err error) {
			log.Warningf("Endpoint provider failed: %v: %v", p, err)
		},
		OnConnect: func(ci *endpoint.ConnectInfo) {
			log.Infof("Connected %s (con=%dms tls=%dms, %s, %s)",
				ci.ServerAddr,
				ci.ConnectTimes[ci.ServerAddr]/time.Millisecond,
				ci.TLSTime/time.Millisecond,
				ci.Protocol,
				ci.TLSVersion)
		},
		OnChange: func(e endpoint.Endpoint) {
			if e.Protocol() == endpoint.ProtocolDNS {
				log.Warningf("DoH unavailable, falling back to plaintext DNS: %s", e)
				return
			}
			log.Infof("Switching endpoint: %s", e)
		},
	}
	if c.Debug {
		m.DebugLog = func(msg string) {
			log.Debug(msg)
		}
	}
	if c.DisableUnsecureDNSFallback {
		return m
	}

	if c.DetectCaptivePortals {
		m.Fallback = func([]error) []endpoint.Endpoint {
			return plainDNSEndpoints(systemDNS())
		}
	} else {
		built, err := time.Parse(time.RFC3339, buildDate)
		start := time.Now()
		if err != nil || !start.Before(built) {
			return m
		}
		enableClockRecovery(m, systemDNS, start, built)
	}
	m.EndpointTester = func(e endpoint.Endpoint) endpoint.Tester {
		if e.Protocol() == endpoint.ProtocolDNS {
			// Avoid sending a plaintext probe. Retry DoH frequently instead.
			return func(ctx context.Context, testDomain string) error {
				return nil
			}
		}
		return nil // default tester
	}
	m.GetMinTestInterval = func(e endpoint.Endpoint) time.Duration {
		if e.Protocol() == endpoint.ProtocolDNS {
			return 5 * time.Second
		}
		return 0 // use default MinTestInterval
	}
	return m
}

// A router without a battery-backed clock may need DNS to find its NTP
// server before it can verify a DoH certificate. Never restart this window
// on a network change, even if the system clock subsequently moves back.
func enableClockRecovery(m *endpoint.Manager, systemDNS func() []string, start, built time.Time) {
	var recovered atomic.Bool
	var validFrom atomic.Pointer[time.Time]
	onConnect := m.OnConnect
	m.OnConnect = func(ci *endpoint.ConnectInfo) {
		recovered.Store(true)
		onConnect(ci)
	}
	recovering := func(now time.Time) bool {
		// Sub uses the monotonic clock across wall-clock corrections.
		certStart := validFrom.Load()
		if now.Sub(start) >= 10*time.Minute || !now.Before(built) ||
			(certStart != nil && !now.Before(*certStart)) {
			recovered.Store(true)
		}
		return !recovered.Load()
	}
	m.CanUse = func(e endpoint.Endpoint) bool {
		return e.Protocol() != endpoint.ProtocolDNS || recovering(time.Now())
	}
	m.Fallback = func(errs []error) []endpoint.Endpoint {
		if !recovering(time.Now()) {
			return nil
		}
		var earliest time.Time
		for _, err := range errs {
			var future *endpoint.NotYetValidError
			if errors.As(err, &future) && (earliest.IsZero() || future.NotBefore.Before(earliest)) {
				earliest = future.NotBefore
			}
		}
		if earliest.IsZero() {
			return nil
		}
		// Manager serializes tests. Only shorten the cutoff across retries.
		if prev := validFrom.Load(); prev == nil || earliest.Before(*prev) {
			validFrom.Store(&earliest)
		}
		// The first certificate may have become valid during later probes.
		if !recovering(time.Now()) {
			return nil
		}
		return plainDNSEndpoints(systemDNS())
	}
}

func plainDNSEndpoints(ips []string) []endpoint.Endpoint {
	endpoints := make([]endpoint.Endpoint, 0, len(ips)+1)
	for _, ip := range ips {
		endpoints = append(endpoints, &endpoint.DNSEndpoint{Addr: net.JoinHostPort(ip, "53")})
	}
	return append(endpoints, &endpoint.DNSEndpoint{Addr: "45.90.28.0:53"})
}

func setupClientReporting(p *proxySvc, r discovery.Resolver) {
	deviceName, _ := host.Name()
	deviceID, _ := machineid.ProtectedID("NextDNS")
	deviceModel := host.Model()
	if len(deviceID) > 5 {
		// No need to be globally unique.
		deviceID = deviceID[:5]
	}
	deviceID = strings.ToUpper(deviceID)

	p.resolver.DOH.ClientInfo = func(q query.Query, profileID string) (ci resolver.ClientInfo) {
		if !q.PeerIP.IsLoopback() {
			// When acting as router, try to guess as much info as possible from
			// LAN client.
			ci.IP = q.PeerIP.String()
			ci.Name = normalizeName(r.LookupAddr(q.PeerIP.String()))
			if q.MAC != nil {
				ci.ID = shortID(profileID, q.MAC)
				hex := q.MAC.String()
				if len(hex) >= 8 {
					// Only send the manufacturer part of the MAC.
					ci.Model = "mac:" + hex[:8]
				}
				if names := r.LookupMAC(hex); len(names) > 0 {
					ci.Name = normalizeName(names)
				} else if ci.Name == "" {
					// If the current source IP is not resolvable (e.g. IPv6
					// link-local), try another IP known for the same MAC.
					if ip := clientIPFromMAC(q.MAC, q.PeerIP); ip != nil {
						ci.Name = normalizeName(r.LookupAddr(ip.String()))
					}
				}
			}
			if ci.ID == "" {
				ci.ID = shortID(profileID, q.PeerIP)
			}
			return
		}

		ci.ID = deviceID
		ci.Name = deviceName
		ci.Model = deviceModel
		return
	}
}

func normalizeName(names []string) string {
	if len(names) == 0 {
		return ""
	}
	name := names[0]
	if idx := strings.IndexByte(name, '.'); idx != -1 {
		name = name[:idx] // remove .local. suffix
	}
	return name
}

func clientIPFromMAC(mac net.HardwareAddr, currentIP net.IP) net.IP {
	if ip := arp.SearchIP(mac); ip != nil {
		if currentIP == nil || !ip.Equal(currentIP) {
			return ip
		}
	}
	ip := ndp.SearchIP(mac)
	if ip == nil {
		return nil
	}
	if currentIP != nil && ip.Equal(currentIP) {
		return nil
	}
	return ip
}

// shortID derives a non reversible 5 char long non globally unique ID from the
// the config + a device ID so device could not be tracked across configs.
func shortID(confID string, deviceID []byte) string {
	// Concat
	l := max(len(confID)+len(deviceID),
		// len(base32((1<<64)-1)) = 13
		13)
	buf := make([]byte, 0, l)
	buf = append(buf, confID...)
	buf = append(buf, deviceID...)
	// Hash
	sum := xxhash.Sum64(buf)
	// Base 32
	buf = strconv.AppendUint(buf[:0], sum, 32)
	// Trim 5
	if len(buf) < 5 {
		// Extremely unlikely, but keep it safe and deterministic.
		pad := make([]byte, 5)
		for i := 0; i < 5-len(buf); i++ {
			pad[i] = '0'
		}
		copy(pad[5-len(buf):], buf)
		buf = pad
	} else {
		buf = buf[:5]
	}
	// Uppercase
	for i := range buf {
		if buf[i] >= 'a' {
			buf[i] ^= 1 << 5
		}
	}
	return string(buf)
}
