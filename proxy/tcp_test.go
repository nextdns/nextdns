package proxy

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nextdns/nextdns/resolver"
	"github.com/nextdns/nextdns/resolver/query"
	"golang.org/x/net/dns/dnsmessage"
)

type tcpTestConn struct{ net.Conn }

func (tcpTestConn) RemoteAddr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

func serveTestTCP(p Proxy, slots chan struct{}) (net.Conn, <-chan error) {
	server, client := net.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- p.serveTCPConn(tcpTestConn{server}, slots, &sync.Pool{New: func() any { return new(tcpBuf) }})
	}()
	return client, done
}

func tcpTestQuery(t *testing.T, id uint16) []byte {
	t.Helper()
	payload := truncationQuery(t, -1).Payload
	frame := binary.BigEndian.AppendUint16(nil, uint16(len(payload)))
	frame = append(frame, payload...)
	binary.BigEndian.PutUint16(frame[2:], id)
	return frame
}

func sendTestQuery(t *testing.T, c net.Conn, id uint16) {
	t.Helper()
	if _, err := c.Write(tcpTestQuery(t, id)); err != nil {
		t.Fatal(err)
	}
}

func TestServeTCPConn_IdleReadTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := make(chan struct{}, 1)
		client, done := serveTestTCP(Proxy{}, slots)
		defer client.Close()
		synctest.Wait()
		if got := len(slots); got != 0 {
			t.Fatalf("idle connection holds %d slots", got)
		}
		err := <-done
		var timeout net.Error
		if !errors.As(err, &timeout) || !timeout.Timeout() {
			t.Fatalf("expected read timeout, got %v", err)
		}
	})
}

func TestServeTCPConn_FullLimitDoesNotBlock(t *testing.T) {
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	client, done := serveTestTCP(Proxy{}, slots)
	defer client.Close()
	sendTestQuery(t, client, 1)
	if err := <-done; !errors.Is(err, errTooManyInflightRequests) {
		t.Fatalf("expected full limit error, got %v", err)
	}
}

type gatedTCPResolver struct {
	started chan context.Context
	resume  chan struct{}
	truncationResolver
}

func newGatedTCPResolver(t *testing.T) gatedTCPResolver {
	return gatedTCPResolver{
		started:            make(chan context.Context, maxTCPPipelinedRequests),
		resume:             make(chan struct{}),
		truncationResolver: truncationResolver{packTruncationMessage(t, truncationMessage(1))},
	}
}

func (r gatedTCPResolver) Resolve(ctx context.Context, q query.Query, dst []byte) (int, resolver.ResolveInfo, error) {
	r.started <- ctx
	<-r.resume
	return r.truncationResolver.Resolve(ctx, q, dst)
}

func TestServeTCPConn_QuerySlotLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newGatedTCPResolver(t)
		slots := make(chan struct{}, 1)
		client, done := serveTestTCP(Proxy{Upstream: r}, slots)
		defer client.Close()
		sendTestQuery(t, client, 7)
		<-r.started
		if len(slots) != 1 {
			t.Error("active lookup has no slot")
		}
		close(r.resume)
		synctest.Wait()
		if len(slots) != 0 {
			t.Error("blocked response write retained query slot")
		}
		readTestResponse(t, client)
		client.Close()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestServeTCP_DisconnectCancelsLookups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newGatedTCPResolver(t)
		p := Proxy{Upstream: r} // No request timeout.
		l := make(pipeListener)
		defer l.Close()
		slots, connections := make(chan struct{}, maxTCPPipelinedRequests), make(chan struct{}, 1)
		go func() { _ = p.serveTCP(l, slots, connections) }()
		server, client := net.Pipe()
		l <- tcpTestConn{server}
		for i := range cap(slots) {
			sendTestQuery(t, client, uint16(i))
		}
		synctest.Wait()
		client.Close()
		synctest.Wait()
		if len(connections) != 0 || len(slots) != cap(slots) {
			t.Errorf("after disconnect: %d connections, %d active lookups", len(connections), len(slots))
		}
		for range cap(slots) {
			if ctx := <-r.started; ctx.Err() != context.Canceled {
				t.Error("disconnect did not cancel lookup")
			}
		}
		close(r.resume)
		synctest.Wait()
		if len(slots) != 0 {
			t.Fatal("canceled lookups retained slots after returning")
		}
	})
}

func readTestResponse(t *testing.T, c net.Conn) uint16 {
	t.Helper()
	var size uint16
	if err := binary.Read(c, binary.BigEndian, &size); err != nil {
		t.Fatal(err)
	}
	frame := make([]byte, size)
	if _, err := io.ReadFull(c, frame); err != nil {
		t.Fatal(err)
	}
	var m dnsmessage.Message
	if err := m.Unpack(frame); err != nil {
		t.Fatal(err)
	}
	if !m.Response || len(m.Answers) != 1 {
		t.Fatalf("unexpected DNS response: %+v", m)
	}
	return m.ID
}

func TestServeTCPConn_Pipeline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newGatedTCPResolver(t)
		p := Proxy{Upstream: r, Timeout: 30 * time.Second}
		slots := make(chan struct{}, maxTCPPipelinedRequests)
		client, done := serveTestTCP(p, slots)
		defer client.Close()
		for i := 1; i <= cap(slots); i++ {
			sendTestQuery(t, client, uint16(i))
			<-r.started
		}
		last := uint16(cap(slots) + 1)
		frame := tcpTestQuery(t, last)
		sent := make(chan error, 1)
		go func() { _, err := client.Write(frame); sent <- err }()
		synctest.Wait()
		select {
		case <-sent:
			t.Fatal("read beyond pipeline limit")
		default:
		}
		// All four lookups finish just before the request deadline. The client
		// resumes reading after that deadline, within the first write window.
		time.Sleep(29 * time.Second)
		close(r.resume)
		time.Sleep(2 * time.Second)
		seen := map[uint16]bool{readTestResponse(t, client): true}
		if err := <-sent; err != nil {
			t.Fatal(err)
		}
		for i := 1; i < int(last); i++ {
			// Each serialized write gets its own deadline.
			time.Sleep(tcpClientWriteTimeout - time.Second)
			seen[readTestResponse(t, client)] = true
		}
		for id := uint16(1); id <= last; id++ {
			if !seen[id] {
				t.Errorf("missing reply %d", id)
			}
		}
		client.Close()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestServeTCPConn_BlockedWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logged := make(chan QueryInfo, maxTCPPipelinedRequests)
		p := Proxy{
			Upstream: truncationResolver{packTruncationMessage(t, truncationMessage(1))},
			QueryLog: func(info QueryInfo) { logged <- info },
		}
		slots := make(chan struct{}, maxTCPPipelinedRequests)
		client, done := serveTestTCP(p, slots)
		defer client.Close()
		for i := range cap(slots) {
			sendTestQuery(t, client, uint16(i))
		}
		<-done
		var timedOut bool
		for range cap(slots) {
			info := <-logged
			var e net.Error
			if errors.As(info.Error, &e) && e.Timeout() {
				timedOut = true
			}
		}
		if !timedOut {
			t.Error("no write timed out")
		}
		if len(slots) != 0 {
			t.Fatal("query slots retained after closing")
		}
	})
}

func TestServeTCP_BlockedLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resume := make(chan struct{})
		defer close(resume)
		queries, errs := make(chan struct{}, maxTCPLogCallbacks+1), make(chan struct{}, maxTCPLogCallbacks+1)
		p := Proxy{
			Upstream: truncationResolver{packTruncationMessage(t, truncationMessage(1))},
			QueryLog: func(QueryInfo) { queries <- struct{}{}; <-resume },
			ErrorLog: func(error) { errs <- struct{}{}; <-resume },
		}
		l := make(pipeListener)
		defer l.Close()
		slots, connections := make(chan struct{}, 1), make(chan struct{}, 1)
		go func() { _ = p.serveTCP(l, slots, connections) }()
		// Each connection produces one reply, then an invalid length. Neither
		// blocked log sink should prevent the next connection being served.
		for i := range maxTCPLogCallbacks + 1 {
			server, client := net.Pipe()
			l <- tcpTestConn{server}
			sendTestQuery(t, client, uint16(i))
			readTestResponse(t, client)
			if _, err := client.Write([]byte{0, 0}); err != nil {
				t.Fatal(err)
			}
			client.Close()
			synctest.Wait()
			if len(connections) != 0 || len(slots) != 0 {
				t.Fatal("blocked logging retained admission slots")
			}
		}
		if len(queries) != maxTCPLogCallbacks || len(errs) != maxTCPLogCallbacks {
			t.Fatalf("blocked callbacks: %d queries, %d errors", len(queries), len(errs))
		}
	})
}

type pipeListener chan net.Conn

func (l pipeListener) Accept() (net.Conn, error) {
	c, ok := <-l
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}
func (l pipeListener) Close() error   { close(l); return nil }
func (l pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

func TestServeTCP_ReadTimeoutLogging(t *testing.T) {
	for _, tt := range []struct {
		name       string
		afterQuery bool
		partial    int
	}{
		{name: "idle"},
		{name: "idle after reply", afterQuery: true},
		{name: "partial header", partial: 1},
		{name: "header only", partial: 2},
		{name: "partial body", afterQuery: true, partial: 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logged := make(chan error, 1)
				resume := make(chan struct{})
				defer close(resume)
				p := Proxy{
					Upstream: truncationResolver{packTruncationMessage(t, truncationMessage(1))},
					// A stalled log for the previous reply must not keep the connection busy.
					QueryLog: func(QueryInfo) { <-resume },
					ErrorLog: func(err error) { logged <- err },
				}
				l := make(pipeListener)
				defer l.Close()
				slots, connections := make(chan struct{}, 1), make(chan struct{}, 1)
				go func() { _ = p.serveTCP(l, slots, connections) }()
				server, client := net.Pipe()
				defer client.Close()
				l <- tcpTestConn{server}
				if tt.afterQuery {
					sendTestQuery(t, client, 7)
					readTestResponse(t, client)
				}
				if tt.partial > 0 {
					if _, err := client.Write(tcpTestQuery(t, 8)[:tt.partial]); err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(tcpClientReadTimeout)
				synctest.Wait()
				if len(connections) != 0 || len(slots) != 0 {
					t.Fatal("read timeout retained a connection or query slot")
				}
				select {
				case err := <-logged:
					var timeout net.Error
					if tt.partial == 0 || !errors.As(err, &timeout) || !timeout.Timeout() {
						t.Fatalf("unexpected error log: %v", err)
					}
				default:
					if tt.partial != 0 {
						t.Fatal("missing partial frame timeout")
					}
				}
			})
		})
	}
}

func TestServeTCP_ConnectionLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := make(pipeListener)
		defer l.Close()
		slots, connections := make(chan struct{}, 1), make(chan struct{}, 1)
		go func() { _ = (Proxy{}).serveTCP(l, slots, connections) }()
		server, idle := net.Pipe()
		l <- server
		// With just the first byte of a frame, this client owns only a connection slot.
		if _, err := idle.Write([]byte{0}); err != nil {
			t.Fatal(err)
		}
		server, extra := net.Pipe()
		l <- server
		var b [1]byte
		if _, err := extra.Read(b[:]); err != io.EOF {
			t.Fatalf("expected closed connection, got %v", err)
		}
		extra.Close()
		if len(slots) != 0 || len(connections) != 1 {
			t.Fatal("unexpected admission counts")
		}
		idle.Close()
		synctest.Wait()
		if len(connections) != 0 {
			t.Fatal("connection slot leaked")
		}
	})
}
