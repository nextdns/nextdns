package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"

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

func (*proxyHostResolver) LookupAddr(string) []string { return nil }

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
		discover bool
	}{
		{name: "disconnect during lookup", upstream: errors.New("socket closed"), cancel: true},
		{name: "canceled upstream", upstream: fmt.Errorf("resolve: %w", context.Canceled)},
		{name: "expired deadline", upstream: fmt.Errorf("resolve: %w", context.DeadlineExceeded)},
		{name: "upstream unavailable", upstream: errors.New("upstream unavailable"), discover: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			discovery := &proxyHostResolver{}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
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
