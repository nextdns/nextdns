package resolver

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/nextdns/nextdns/resolver/query"
)

// testTTL returns the TTL of the only answer of the message returned by
// cachedTestQuery.
func testTTL(msg []byte) uint32 {
	return binary.BigEndian.Uint32(msg[len(msg)-10:])
}

// zeroTTL sets the TTL of the only answer of msg to 0.
func zeroTTL(msg []byte) []byte {
	binary.BigEndian.PutUint32(msg[len(msg)-10:], 0)
	return msg
}

// servFail turns msg into a SERVFAIL response without any record.
func servFail(msg []byte) []byte {
	msg = msg[:len(msg)-16]
	msg[3] = msg[3]&0xf0 | 2
	msg[7] = 0
	return msg
}

// brokenBody returns a partial response before failing.
type brokenBody struct{ sent bool }

func (b *brokenBody) Read(p []byte) (int, error) {
	if b.sent {
		return 0, errors.New("stream reset")
	}
	b.sent = true
	return copy(p, "partial response"), nil
}

func (*brokenBody) Close() error { return nil }

func TestDOHUpstreamFailureFallback(t *testing.T) {
	const url = "https://resolver.test/dns-query"
	upstreamErr := errors.New("upstream failure")
	failed := func(*http.Request) (*http.Response, error) { return nil, upstreamErr }
	response := func(status int, body io.ReadCloser) roundTripperFunc {
		return func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Proto: "HTTP/2.0", Header: http.Header{}, Body: body}, nil
		}
	}
	tests := []struct {
		name         string
		age          time.Duration
		maxTTL       uint32
		confChanged  bool
		busy         bool
		edit         func([]byte) []byte
		rt           roundTripperFunc
		wantFallback bool
		wantTTL      uint32
	}{
		{name: "request failure", age: time.Hour, rt: failed, wantFallback: true, wantTTL: 30},
		{name: "max TTL", age: time.Hour, maxTTL: 5, rt: failed, wantFallback: true, wantTTL: 5},
		{name: "error status", age: time.Hour, rt: response(http.StatusBadGateway, http.NoBody), wantFallback: true, wantTTL: 30},
		{name: "failure while reading the body", age: time.Hour, rt: response(http.StatusOK, &brokenBody{}), wantFallback: true, wantTTL: 30},
		{name: "busy upstream", age: time.Hour, busy: true, rt: failed, wantFallback: true, wantTTL: 30},
		{name: "entry older than the configuration", age: time.Hour, confChanged: true, rt: failed},
		{name: "fresh entry older than the configuration", age: time.Second, confChanged: true, rt: failed},
		{name: "entry expired for too long", age: 4 * 24 * time.Hour, rt: failed},
		{name: "entry with a TTL of 0", age: time.Hour, edit: zeroTTL, rt: failed},
		{name: "cached error response", age: time.Hour, edit: servFail, rt: failed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q, cached := cachedTestQuery(t)
			if tt.edit != nil {
				cached = tt.edit(cached)
			}
			r := DOH{
				URL:    url,
				MaxTTL: tt.maxTTL,
				Cache:  staticCache{value: &cacheValue{time: time.Now().Add(-tt.age), msg: cached, trans: "cached"}},
			}
			if tt.confChanged {
				r.lastModified = map[string]time.Time{url: time.Now()}
			}
			l := newRequestLimiter(1)
			if tt.busy {
				if err := l.tryAcquire(); err != nil {
					t.Fatal(err)
				}
			}
			buf := make([]byte, 512)
			n, info, err := r.resolve(context.Background(), q, buf, tt.rt, l)
			if err == nil {
				// The error must reach the endpoint manager, or a failing
				// endpoint would never be replaced.
				t.Fatal("resolve() error = nil, want the upstream error")
			}
			if got := n > 0 && info.FromCache; got != tt.wantFallback {
				t.Fatalf("resolve() = n %d, FromCache %v; want fallback %v", n, info.FromCache, tt.wantFallback)
			}
			if !tt.wantFallback {
				return
			}
			if n != len(cached) || buf[n-1] != cached[n-1] {
				t.Fatalf("resolve() = %v, want the cached response", buf[:n])
			}
			if got := testTTL(buf[:n]); got != tt.wantTTL {
				t.Fatalf("TTL = %d, want %d", got, tt.wantTTL)
			}
		})
	}
}

func TestDNS53UpstreamFailureFallback(t *testing.T) {
	addr, _, release := startTestDNSServer(t, true)
	defer close(release)
	for _, tt := range []struct {
		name         string
		age          time.Duration
		edit         func([]byte) []byte
		wantFallback bool
	}{
		{name: "expired entry", age: time.Hour, wantFallback: true},
		{name: "entry expired for too long", age: 4 * 24 * time.Hour},
		{name: "entry with a TTL of 0", age: time.Hour, edit: zeroTTL},
	} {
		t.Run(tt.name, func(t *testing.T) {
			q, cached := cachedTestQuery(t)
			if tt.edit != nil {
				cached = tt.edit(cached)
			}
			r := DNS53{Cache: staticCache{value: &cacheValue{time: time.Now().Add(-tt.age), msg: cached}}}
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			buf := make([]byte, 512)
			n, info, err := r.resolve(ctx, q, buf, addr, newRequestLimiter(1))
			if err == nil {
				t.Fatal("resolve() error = nil, want the upstream error")
			}
			if got := n > 0 && info.FromCache; got != tt.wantFallback {
				t.Fatalf("resolve() = n %d, FromCache %v; want fallback %v", n, info.FromCache, tt.wantFallback)
			}
			if tt.wantFallback && testTTL(buf[:n]) != 30 {
				t.Fatalf("TTL = %d, want 30", testTTL(buf[:n]))
			}
		})
	}
}

// mapCache is a Cacher which, unlike staticCache, takes the key into account.
type mapCache map[uint64]*cacheValue

func (c mapCache) Get(key uint64) (*cacheValue, bool) {
	v, found := c[key]
	return v, found
}

func (c mapCache) Set(key uint64, v *cacheValue) { c[key] = v }

// An expired response may only be used for the profile it was received for, as
// another profile may block the name.
func TestDOHFallbackIsIsolatedPerProfile(t *testing.T) {
	const cachedURL, otherURL = "https://resolver.test/abc123", "https://resolver.test/def456"
	q, cached := cachedTestQuery(t)
	cache := mapCache{}
	cache.Set(cacheKey{cachedURL, q.Class, q.Type, q.Name}.Hash(), &cacheValue{time: time.Now().Add(-time.Hour), msg: cached})
	failed := roundTripperFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("upstream failure") })
	for url, wantFallback := range map[string]bool{cachedURL: true, otherURL: false} {
		r := DOH{
			GetProfileURL: func(query.Query) (string, string) { return url, "" },
			Cache:         cache,
		}
		n, info, err := r.resolve(context.Background(), q, make([]byte, 512), failed, newRequestLimiter(1))
		if err == nil {
			t.Fatalf("%s: resolve() error = nil, want the upstream error", url)
		}
		if got := n > 0 && info.FromCache; got != wantFallback {
			t.Fatalf("%s: resolve() = n %d, FromCache %v; want fallback %v", url, n, info.FromCache, wantFallback)
		}
	}
}
