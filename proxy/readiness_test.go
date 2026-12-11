package proxy

import (
	"testing"

	"github.com/nextdns/nextdns/resolver/query"
	"golang.org/x/net/dns/dnsmessage"
)

func TestReadyResolver(t *testing.T) {
	ready := false
	p := Proxy{Upstream: ReadyResolver{
		Resolver: largeAnswerResolver{},
		Ready:    func(query.Query) bool { return ready },
	}}
	q := query.Query{ID: 42, Class: query.ClassINET, Type: query.TypeTXT, Name: "example.com.", RecursionDesired: true}
	buf := make([]byte, 4096)
	for _, want := range []dnsmessage.RCode{dnsmessage.RCodeServerFailure, dnsmessage.RCodeSuccess} {
		n, _, err := p.Resolve(t.Context(), q, buf)
		if err != nil {
			t.Fatal(err)
		}
		var msg dnsmessage.Message
		if err := msg.Unpack(buf[:n]); err != nil {
			t.Fatal(err)
		}
		if msg.ID != q.ID || msg.RCode != want {
			t.Fatalf("ready=%v: got ID %d and rcode %s, want %d and %s", ready, msg.ID, msg.RCode, q.ID, want)
		}
		ready = true
	}
}
