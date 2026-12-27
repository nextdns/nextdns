package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/nextdns/nextdns/hosts"
	"github.com/nextdns/nextdns/resolver"
	"github.com/nextdns/nextdns/resolver/query"
	"golang.org/x/net/dns/dnsmessage"
)

// QueryInfo provides information about a DNS query handled by Proxy.
type QueryInfo struct {
	SourceIP          net.IP
	RemotePort        int
	LocalPort         int
	Protocol          string
	Profile           string
	PeerIP            net.IP
	Type              string
	Name              string
	QuerySize         int
	ResponseSize      int
	Duration          time.Duration
	FromCache         bool
	UpstreamTransport string
	Error             error
}

type HostResolver interface {
	LookupAddr(addr string) []string
	LookupHost(addr string) []string
}

// Proxy is a DNS53 to DNS over anything proxy.
type Proxy struct {
	// Addrs specifies the TCP/UDP address to listen to, :53 if empty.
	Addrs []string

	// LocalResolver is called before the upstream to resolve local hostnames or
	// IPs.
	LocalResolver HostResolver

	// Upstream specifies the resolver used for incoming queries.
	Upstream resolver.Resolver

	// DiscoveryResolver is called after the upstream if no result was found.
	DiscoveryResolver HostResolver

	// BogusPriv specifies that reverse lookup on private subnets are answerd
	// with NXDOMAIN.
	BogusPriv bool

	// Timeout limits resolution once a request is admitted. Time waiting
	// in a TCP connection's queue does not count toward this limit.
	Timeout time.Duration

	// Maximum number of inflight requests. At the limit, further UDP requests
	// receive SERVFAIL and TCP requests close the requesting connection.
	MaxInflightRequests uint

	// QueryLog specifies an optional log function for received queries. TCP
	// drops log entries when too many callbacks are still running.
	QueryLog func(QueryInfo)

	// InfoLog specifies an option log function called when some actions are
	// performed.
	InfoLog func(string)

	// ErrorLog specifies an optional log function for errors. If not set,
	// errors are not reported. TCP bounds concurrent callbacks as for QueryLog.
	ErrorLog func(error)
}

const defaultMaxInflightRequests = 256

var errTooManyInflightRequests = errors.New("too many inflight proxy requests")

// ListenAndServe serves DNS queries on UDP and TCP. Cancellation closes
// the listeners and established TCP connections before returning.
func (p Proxy) ListenAndServe(ctx context.Context) error {
	var addrs []string

	for _, addr := range p.Addrs {
		if addr == "" {
			addr = ":53"
		}

		// Try to lookup the given addr in the /etc/hosts file (for localhost for
		// instance).
		found := false
		if host, port, err := net.SplitHostPort(addr); err == nil {
			if ips := hosts.LookupHost(host); len(ips) > 0 {
				for _, ip := range ips {
					found = true
					addrs = append(addrs, net.JoinHostPort(ip, port))
				}
			}
		}
		if !found {
			addrs = append(addrs, addr)
		}
	}

	lc := &net.ListenConfig{}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var listeners sync.WaitGroup
	// A bind may finish after cancellation. AfterFunc closes such sockets
	// immediately, and shutdown waits for both the close and the serve loop.
	closeOnCancel := func(closeSocket func() error) {
		listeners.Add(1)
		context.AfterFunc(ctx, func() {
			defer listeners.Done()
			_ = closeSocket()
		})
	}
	tcpConnections := make(chan struct{}, maxTCPConnections)
	inflightRequests := make(chan struct{}, p.maxInflightRequests())

	for _, addr := range addrs {
		listeners.Go(func() {
			p.logInfof("Listening on UDP/%s", addr)
			udp, err := lc.ListenPacket(ctx, "udp", addr)
			if err == nil {
				closeOnCancel(udp.Close)
				err = p.serveUDP(udp, inflightRequests)
			}
			cancel(fmt.Errorf("udp: %w", err))
		})

		listeners.Go(func() {
			p.logInfof("Listening on TCP/%s", addr)
			tcp, err := lc.Listen(ctx, "tcp", addr)
			if err == nil {
				closeOnCancel(tcp.Close)
				err = p.serveTCP(ctx, tcp, inflightRequests, tcpConnections)
			}
			cancel(fmt.Errorf("tcp: %w", err))
		})
	}

	<-ctx.Done()
	listeners.Wait()
	return fmt.Errorf("proxy: %w", context.Cause(ctx))
}

// Resolve uses the caller's deadline. The UDP and TCP handlers also impose
// the configured request timeout.
func (p Proxy) Resolve(ctx context.Context, q query.Query, buf []byte) (int, resolver.ResolveInfo, error) {
	return p.resolve(ctx, 0, q, buf)
}

func (p Proxy) resolve(ctx context.Context, timeout time.Duration, q query.Query, buf []byte) (n int, i resolver.ResolveInfo, err error) {
	// Keep the client context separate. Once a request times out, its context
	// cannot tell us whether the client disconnected before discovery.
	requestCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		requestCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	if p.LocalResolver != nil {
		if _n, _i, _err := hostsResolve(p.LocalResolver, q, buf); _err == nil {
			return _n, _i, nil
		}
	}

	privatePTR := p.BogusPriv && q.Type == query.TypePTR && isPrivateReverse(q.Name)
	if !privatePTR {
		n, i, err = p.Upstream.Resolve(requestCtx, q, buf)
	}

	if q.RecursionDesired && p.DiscoveryResolver != nil && (n <= 0 || isNXDomain(buf[:n])) {
		if ctx.Err() == context.Canceled || errors.Is(err, context.Canceled) {
			if err == nil {
				err = ctx.Err()
			}
			return n, i, err
		}
		if _n, _i, _err := hostsResolve(p.DiscoveryResolver, q, buf); _err == nil {
			return _n, _i, nil
		}
	}

	if privatePTR {
		n = replyRCode(dnsmessage.RCodeNameError, q, buf)
		return n, i, nil
	}

	return n, i, err
}

// hasResponse reports whether the n bytes written by resolve are a response for
// the client. An error alone does not mean there is none: on upstream failure,
// the resolver falls back on the expired cache entry when there is one.
func hasResponse(n int, i resolver.ResolveInfo, err error) bool {
	return n > 0 && n <= maxTCPSize && (err == nil || i.FromCache)
}

func (p Proxy) maxInflightRequests() int {
	if p.MaxInflightRequests == 0 {
		return defaultMaxInflightRequests
	}
	return int(p.MaxInflightRequests)
}

func tryAcquireSlot(slots chan struct{}) bool {
	select {
	case slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (p Proxy) logQuery(q QueryInfo) {
	if p.QueryLog != nil {
		p.QueryLog(q)
	}
}

func (p Proxy) logInfof(format string, a ...any) {
	if p.InfoLog != nil {
		p.InfoLog(fmt.Sprintf(format, a...))
	}
}

func (p Proxy) logErr(err error) {
	if err != nil && p.ErrorLog != nil {
		p.ErrorLog(err)
	}
}
