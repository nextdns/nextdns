package endpoint

import (
	"io"
	"net/http"
	"testing"
	"testing/synctest"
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
		source.transport = roundTripperConnectTracer{
			RoundTripper: tr,
			OnConnect: func(info *ConnectInfo) {
				if connected := source.getOnConnect(); connected != nil {
					connected(info)
				}
			},
		}
		connects := 0
		m := Manager{
			Providers: []Provider{&SourceHTTPSSVCProvider{Hostname: source.Hostname, Source: source}},
			OnConnect: func(*ConnectInfo) { connects++ },
		}
		if err := m.Test(t.Context()); err == nil {
			t.Fatal("expected no endpoints from empty HTTPS response")
		}
		if connects != 1 {
			t.Fatalf("OnConnect calls during discovery = %d, want 1", connects)
		}
	})
}
