package proxy

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/nextdns/nextdns/resolver"
	"github.com/nextdns/nextdns/resolver/query"
)

// failingResolver mimics an upstream failure. When response is set, a response is
// written to buf along with the error. As documented by resolver.Resolver, it is
// an expired cache entry only if fromCache is set too.
type failingResolver struct {
	response, fromCache bool
}

func (r failingResolver) Resolve(ctx context.Context, q query.Query, buf []byte) (int, resolver.ResolveInfo, error) {
	err := errors.New("upstream failure")
	if !r.response {
		return 0, resolver.ResolveInfo{}, err
	}
	name := dnsmessage.MustNewName(q.Name)
	b := dnsmessage.NewBuilder(buf[:0], dnsmessage.Header{ID: q.ID, Response: true})
	_ = b.StartQuestions()
	_ = b.Question(dnsmessage.Question{Name: name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET})
	_ = b.StartAnswers()
	_ = b.AResource(dnsmessage.ResourceHeader{Name: name, Class: dnsmessage.ClassINET, TTL: 5},
		dnsmessage.AResource{A: [4]byte{192, 0, 2, 1}})
	msg, buildErr := b.Finish()
	if buildErr != nil {
		return 0, resolver.ResolveInfo{}, buildErr
	}
	return len(msg), resolver.ResolveInfo{FromCache: r.fromCache}, err
}

var fallbackTests = []struct {
	name        string
	upstream    failingResolver
	wantRCode   dnsmessage.RCode
	wantAnswers int
}{
	{name: "expired cache entry", upstream: failingResolver{response: true, fromCache: true}, wantRCode: dnsmessage.RCodeSuccess, wantAnswers: 1},
	{name: "response not from the cache", upstream: failingResolver{response: true}, wantRCode: dnsmessage.RCodeServerFailure},
	{name: "no response", wantRCode: dnsmessage.RCodeServerFailure},
}

func checkFallbackResponse(t *testing.T, msg []byte, wantRCode dnsmessage.RCode, wantAnswers int) {
	t.Helper()
	var m dnsmessage.Message
	if err := m.Unpack(msg); err != nil {
		t.Fatalf("Unpack() error = %v", err)
	}
	if m.RCode != wantRCode || len(m.Answers) != wantAnswers {
		t.Fatalf("response = %v with %d answers, want %v with %d", m.RCode, len(m.Answers), wantRCode, wantAnswers)
	}
}

var fallbackQuery = []byte{
	0x00, 0x01, 0x01, 0x00, 0x00, 0x01, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x00,
	0x04, 't', 'e', 's', 't', 0x00, 0x00, 0x01, 0x00, 0x01,
}

func TestServeUDP_UpstreamFailure(t *testing.T) {
	for _, tt := range fallbackTests {
		t.Run(tt.name, func(t *testing.T) {
			server, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
			if err != nil {
				t.Fatalf("ListenUDP() error = %v", err)
			}
			logged := make(chan QueryInfo, 1)
			p := Proxy{
				Upstream: tt.upstream,
				QueryLog: func(q QueryInfo) { logged <- q },
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = p.serveUDP(server, make(chan struct{}, 1))
			}()
			defer func() {
				_ = server.Close()
				<-done
			}()

			client, err := net.DialUDP("udp", nil, server.LocalAddr().(*net.UDPAddr))
			if err != nil {
				t.Fatalf("DialUDP() error = %v", err)
			}
			defer func() { _ = client.Close() }()
			_ = client.SetDeadline(time.Now().Add(2 * time.Second))
			if _, err := client.Write(fallbackQuery); err != nil {
				t.Fatalf("Write() error = %v", err)
			}
			buf := make([]byte, 512)
			n, err := client.Read(buf)
			if err != nil {
				t.Fatalf("Read() error = %v", err)
			}
			checkFallbackResponse(t, buf[:n], tt.wantRCode, tt.wantAnswers)
			select {
			case q := <-logged:
				if q.Error == nil {
					t.Fatal("the upstream error was not logged")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("query not logged")
			}
		})
	}
}

func TestServeTCPConn_UpstreamFailure(t *testing.T) {
	for _, tt := range fallbackTests {
		t.Run(tt.name, func(t *testing.T) {
			client, done := serveTestTCP(Proxy{Upstream: tt.upstream}, make(chan struct{}, 1))
			defer func() {
				_ = client.Close()
				if err := <-done; err != nil {
					t.Errorf("serveTCPConn() error = %v", err)
				}
			}()
			_ = client.SetDeadline(time.Now().Add(2 * time.Second))
			frame := binary.BigEndian.AppendUint16(nil, uint16(len(fallbackQuery)))
			if _, err := client.Write(append(frame, fallbackQuery...)); err != nil {
				t.Fatalf("Write() error = %v", err)
			}
			var size [2]byte
			if _, err := io.ReadFull(client, size[:]); err != nil {
				t.Fatalf("read size error = %v", err)
			}
			buf := make([]byte, binary.BigEndian.Uint16(size[:]))
			if _, err := io.ReadFull(client, buf); err != nil {
				t.Fatalf("read response error = %v", err)
			}
			checkFallbackResponse(t, buf, tt.wantRCode, tt.wantAnswers)
		})
	}
}
