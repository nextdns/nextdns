package endpoint

import (
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestManagerSetsOnConnectForHTTPSVCSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr, _ := newTestH2Transport(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			wire, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			wire[2] |= 0x80 // Reply with no HTTPS records.
			_, _ = w.Write(wire)
		}))
		source := &DOHEndpoint{Hostname: "example.test"}
		source.transport = roundTripperConnectTracer{RoundTripper: tr, endpoint: source}
		var verified atomic.Int32
		connects := 0
		m := Manager{
			OnTLSVerified: func() { verified.Add(1) },
			Providers:     []Provider{&SourceHTTPSSVCProvider{Hostname: source.Hostname, Source: source}},
			OnConnect:     func(*ConnectInfo) { connects++ },
		}
		if err := m.Test(t.Context()); err == nil {
			t.Fatal("expected no endpoints from empty HTTPS response")
		}
		if verified.Load() != 1 || connects != 1 {
			t.Fatalf("discovery notifications: TLS = %d, connected = %d, want one each", verified.Load(), connects)
		}
	})
}

func TestManagerStopsFallbackBeforeResponseHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		request := make(chan struct{})
		release := make(chan struct{})
		tr, _ := newTestH2Transport(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(request)
			<-release
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		// Start a minute before the test certificate becomes valid.
		tr.TLSClientConfig.Time = func() time.Time { return time.Now().Add(-61 * time.Minute) }
		doh := &DOHEndpoint{Hostname: "example.test"}
		doh.transport = roundTripperConnectTracer{RoundTripper: tr, endpoint: doh}
		dns := &DNSEndpoint{Addr: "192.0.2.1:53"}
		var verified atomic.Bool
		m := Manager{
			InitEndpoint:  doh,
			Providers:     []Provider{StaticProvider{doh}},
			Fallback:      func([]error) Endpoint { return dns },
			OnTLSVerified: func() { verified.Store(true) },
			CanUse:        func(e Endpoint) bool { return e != dns || !verified.Load() },
		}
		if err := m.Test(t.Context()); err != nil {
			t.Fatal(err)
		}
		if verified.Load() || m.activeEndpoint.Load().Endpoint != dns {
			t.Fatal("rejected handshake should leave fallback available")
		}

		// The next handshake succeeds, but the retest cannot finish yet.
		time.Sleep(2 * time.Minute)
		done := make(chan error, 1)
		go func() { done <- m.Test(t.Context()) }()
		select {
		case <-request:
		case err := <-done:
			t.Fatalf("retest ended before the HTTP request arrived: %v", err)
		}
		err := m.Do(t.Context(), func(e Endpoint) error {
			if e != doh {
				t.Errorf("query used %v while awaiting response headers, want DoH", e)
			}
			return nil
		})
		close(release)
		if err != nil {
			t.Error(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}
