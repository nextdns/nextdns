package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/nextdns/nextdns/resolver"
	"github.com/nextdns/nextdns/resolver/query"
	"golang.org/x/net/dns/dnsmessage"
)

type proxyResolverFunc func(context.Context, query.Query, []byte) (int, resolver.ResolveInfo, error)

func (f proxyResolverFunc) Resolve(ctx context.Context, q query.Query, buf []byte) (int, resolver.ResolveInfo, error) {
	return f(ctx, q, buf)
}

type proxyHostResolver struct{ calls int }

func (r *proxyHostResolver) LookupHost(string) []string {
	r.calls++
	return []string{"192.0.2.1"}
}

func (r *proxyHostResolver) LookupAddr(string) []string {
	r.calls++
	return nil
}

func TestProxy_maxInflightRequests(t *testing.T) {
	tests := []struct {
		name string
		p    Proxy
		want int
	}{
		{
			name: "default when unset",
			p:    Proxy{},
			want: defaultMaxInflightRequests,
		},
		{
			name: "configured limit",
			p:    Proxy{MaxInflightRequests: 123},
			want: 123,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.p.maxInflightRequests(); got != tt.want {
				t.Fatalf("maxInflightRequests() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestProxy_ListenAndServeCanceledDuringStartup(t *testing.T) {
	// Hold both listeners just before binding. Even a successful bind after
	// cancellation must be closed before ListenAndServe returns.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	starting := make(chan struct{}, 2)
	resume := make(chan struct{})
	p := Proxy{
		Addrs: []string{"127.0.0.1:0"},
		InfoLog: func(string) {
			starting <- struct{}{}
			<-resume
		},
	}
	done := make(chan error, 1)
	go func() { done <- p.ListenAndServe(ctx) }()
	<-starting
	<-starting
	cancel()
	close(resume)
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ListenAndServe returned %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown missed a late listener")
	}
}

func TestProxy_ListenAndServeBindFailure(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	p := Proxy{Addrs: []string{l.Addr().String()}}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	err = p.ListenAndServe(ctx)
	var op *net.OpError
	if !errors.As(err, &op) || op.Op != "listen" || errors.Is(err, net.ErrClosed) {
		t.Fatalf("expected original listen error, got %v", err)
	}
}

func TestProxy_ResolveDiscoveryFallback(t *testing.T) {
	m := truncationMessage(0)
	m.Header = dnsmessage.Header{ID: 1, RecursionDesired: true}
	m.Questions[0].Type = dnsmessage.TypeA
	q, err := query.New(packTruncationMessage(t, m), net.IPv4(127, 0, 0, 1), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name     string
		upstream error
		cancel   bool
		deadline bool
		discover bool
	}{
		{name: "disconnect during lookup", upstream: errors.New("socket closed"), cancel: true},
		{name: "canceled upstream", upstream: fmt.Errorf("resolve: %w", context.Canceled)},
		{name: "live caller with upstream timeout", upstream: fmt.Errorf("resolve: %w", context.DeadlineExceeded), discover: true},
		{name: "elapsed caller deadline", upstream: fmt.Errorf("resolve: %w", context.DeadlineExceeded), deadline: true, discover: true},
		{name: "upstream unavailable", upstream: errors.New("upstream unavailable"), discover: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			discovery := &proxyHostResolver{}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.deadline {
				var deadlineCancel context.CancelFunc
				ctx, deadlineCancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer deadlineCancel()
			}
			p := Proxy{
				Upstream: proxyResolverFunc(func(context.Context, query.Query, []byte) (int, resolver.ResolveInfo, error) {
					if tt.cancel {
						cancel()
					}
					return 0, resolver.ResolveInfo{}, tt.upstream
				}),
				DiscoveryResolver: discovery,
			}
			n, _, err := p.Resolve(ctx, q, make([]byte, 512))
			if tt.discover {
				if err != nil || n == 0 || discovery.calls != 1 {
					t.Fatalf("want discovery answer, got n=%d err=%v calls=%d", n, err, discovery.calls)
				}
			} else if !errors.Is(err, tt.upstream) || discovery.calls != 0 {
				t.Fatalf("want original error without discovery, got err=%v calls=%d", err, discovery.calls)
			}
		})
	}
}

func TestProxy_ResolveCanceledBogusPriv(t *testing.T) {
	m := truncationMessage(0)
	m.Header = dnsmessage.Header{ID: 2, RecursionDesired: true}
	m.Questions[0].Type = dnsmessage.TypePTR
	m.Questions[0].Name = dnsmessage.MustNewName("1.0.168.192.in-addr.arpa.")
	q, err := query.New(packTruncationMessage(t, m), net.IPv4(127, 0, 0, 1), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	discovery := &proxyHostResolver{}
	p := Proxy{BogusPriv: true, DiscoveryResolver: discovery}
	if _, _, err := p.Resolve(ctx, q, make([]byte, 512)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Resolve() error = %v, want context.Canceled", err)
	}
	if discovery.calls != 0 {
		t.Fatalf("discovery calls = %d, want 0", discovery.calls)
	}
}
