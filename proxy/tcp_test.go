package proxy

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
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
		done <- p.serveTCPConn(context.Background(), tcpTestConn{server}, slots, &sync.Pool{New: func() any { return new(tcpBuf) }})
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
	if err := ctx.Err(); err != nil {
		return 0, resolver.ResolveInfo{}, err
	}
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

func TestServeTCP_Shutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := newGatedTCPResolver(t)
		p := Proxy{Upstream: r}
		l := make(pipeListener)
		slots := make(chan struct{}, maxTCPPipelinedRequests)
		connections := make(chan struct{}, 2)
		done := make(chan error, 1)
		go func() { done <- p.serveTCP(ctx, l, slots, connections) }()

		server, idle := net.Pipe()
		defer idle.Close()
		l <- tcpTestConn{server}
		server, busy := net.Pipe()
		defer busy.Close()
		l <- tcpTestConn{server}
		for i := range cap(slots) + 1 {
			sendTestQuery(t, busy, uint16(i))
		}
		synctest.Wait()
		if len(r.started) != cap(slots) {
			t.Fatal("expected a full pipeline with one queued query")
		}

		// The resolver deliberately remains blocked throughout shutdown.
		cancel()
		l.Close()
		if err := <-done; !errors.Is(err, net.ErrClosed) {
			t.Fatalf("unexpected accept error: %v", err)
		}
		if len(connections) != 0 {
			t.Error("shutdown retained TCP connections")
		}
		for _, c := range []net.Conn{idle, busy} {
			var b [1]byte
			if _, err := c.Read(b[:]); err != io.EOF {
				t.Errorf("expected EOF after shutdown, got %v", err)
			}
		}
		for range cap(slots) {
			if ctx := <-r.started; ctx.Err() != context.Canceled {
				t.Error("shutdown did not cancel lookup")
			}
		}
		close(r.resume)
		synctest.Wait()
		if len(r.started) != 0 || len(slots) != 0 {
			t.Error("queued query started or lookup slot leaked after shutdown")
		}
	})
}

func TestServeTCP_DisconnectCancelsLookups(t *testing.T) {
	frame := tcpTestQuery(t, maxTCPPipelinedRequests+1)
	for _, tt := range []struct {
		name string
		next []byte
	}{
		{name: "between frames"},
		{name: "next length", next: frame[:2]},
		{name: "partial next query", next: frame[:3]},
		{name: "complete next query", next: frame},
		{name: "queued query and next length", next: append(frame, frame[:2]...)},
	} {
		t.Run(tt.name, func(t *testing.T) { testTCPDisconnect(t, tt.next) })
	}
}

func testTCPDisconnect(t *testing.T, next []byte) {
	synctest.Test(t, func(t *testing.T) {
		r := newGatedTCPResolver(t)
		p := Proxy{Upstream: r} // No request timeout.
		l := make(pipeListener)
		defer l.Close()
		slots, connections := make(chan struct{}, maxTCPPipelinedRequests), make(chan struct{}, 1)
		go func() { _ = p.serveTCP(context.Background(), l, slots, connections) }()
		server, client := net.Pipe()
		l <- tcpTestConn{server}
		for i := range cap(slots) {
			sendTestQuery(t, client, uint16(i))
		}
		synctest.Wait()
		if len(next) > 0 {
			if _, err := client.Write(next); err != nil {
				close(r.resume)
				t.Fatal(err)
			}
		}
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

func TestServeTCPConn_DisconnectAfterTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newGatedTCPResolver(t)
		discovery := &proxyHostResolver{}
		p := Proxy{Upstream: r, Timeout: time.Second, DiscoveryResolver: discovery}
		slots := make(chan struct{}, 1)
		client, done := serveTestTCP(p, slots)
		sendTestQuery(t, client, 1)
		// Keep the upstream blocked until the deadline and then the disconnect.
		ctx := <-r.started
		time.Sleep(p.Timeout)
		synctest.Wait()
		if ctx.Err() != context.DeadlineExceeded {
			t.Errorf("expected request deadline before disconnect, got %v", ctx.Err())
		}
		client.Close()
		if err := <-done; err != nil {
			t.Error(err)
		}
		close(r.resume)
		synctest.Wait()
		if discovery.calls != 0 || len(slots) != 0 {
			t.Fatalf("after disconnect: %d discovery calls, %d active queries", discovery.calls, len(slots))
		}
	})
}

func TestServeTCPConn_PartialPipelineHasNoTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const wait = tcpClientReadTimeout + maxTCPPipelinedRequests*tcpClientWriteTimeout
		r := newGatedTCPResolver(t)
		slots := make(chan struct{}, maxTCPPipelinedRequests)
		client, done := serveTestTCP(Proxy{Upstream: r}, slots)
		defer client.Close()
		defer close(r.resume)
		sendTestQuery(t, client, 1)
		ctx := <-r.started
		time.Sleep(wait + time.Second)
		if ctx.Err() != nil {
			t.Fatal("pipeline timeout canceled a lone lookup")
		}

		// Fill the pipeline, then free one slot to disarm the watchdog.
		for i := 2; i <= cap(slots); i++ {
			sendTestQuery(t, client, uint16(i))
			<-r.started
		}
		r.resume <- struct{}{}
		readTestResponse(t, client)
		time.Sleep(wait + time.Second)
		for range cap(slots) - 1 {
			r.resume <- struct{}{}
			readTestResponse(t, client)
		}
		client.Close()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestServeTCPConn_PipelineTimeouts(t *testing.T) {
	const wait = tcpClientReadTimeout + maxTCPPipelinedRequests*tcpClientWriteTimeout
	frame := tcpTestQuery(t, maxTCPPipelinedRequests+1)
	for _, tt := range []struct {
		name  string
		next  []byte
		after time.Duration
		want  error
	}{
		{"no next frame", nil, wait, errTCPPipelineTimeout},
		{"queued frame", frame, wait, errTCPPipelineTimeout},
		// The reader stays active while the pipeline is full. An incomplete
		// fifth query therefore gets the normal frame read deadline.
		{"header only", frame[:2], tcpClientReadTimeout, os.ErrDeadlineExceeded},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newGatedTCPResolver(t)
				defer close(r.resume)
				slots := make(chan struct{}, maxTCPPipelinedRequests)
				client, done := serveTestTCP(Proxy{Upstream: r}, slots)
				defer client.Close()
				for i := range cap(slots) {
					sendTestQuery(t, client, uint16(i))
				}
				synctest.Wait()
				if len(tt.next) > 0 {
					if _, err := client.Write(tt.next); err != nil {
						t.Fatal(err)
					}
				}
				start := time.Now()
				err := <-done
				if elapsed := time.Since(start); elapsed != tt.after || !errors.Is(err, tt.want) {
					t.Fatalf("closed after %v with %v, want %v with %v", elapsed, err, tt.after, tt.want)
				}
				for range cap(slots) {
					if ctx := <-r.started; ctx.Err() != context.Canceled {
						t.Fatal("pipeline timeout did not cancel lookup")
					}
				}
			})
		})
	}
}

func TestServeTCPConn_QueueLimit(t *testing.T) {
	for _, tt := range []struct {
		name   string
		frames int
		size   int
	}{
		{"count", maxTCPQueuedRequests + 1, 32},
		{"bytes", 2, maxTCPSize/2 + 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newGatedTCPResolver(t)
				defer close(r.resume)
				slots := make(chan struct{}, maxTCPPipelinedRequests)
				client, done := serveTestTCP(Proxy{Upstream: r}, slots)
				defer client.Close()
				for i := range cap(slots) {
					sendTestQuery(t, client, uint16(i))
					<-r.started
				}
				frame := make([]byte, tt.size+2)
				binary.BigEndian.PutUint16(frame, uint16(tt.size))
				for range tt.frames {
					if _, err := client.Write(frame); err != nil {
						t.Fatal(err)
					}
				}
				if err := <-done; !errors.Is(err, errTCPQueueFull) {
					t.Fatalf("want full queue, got %v", err)
				}
			})
		})
	}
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
		// Leave room in the shared budget so only the TCP pipeline gates admission.
		const last = maxTCPPipelinedRequests + 2
		slots := make(chan struct{}, last)
		client, done := serveTestTCP(p, slots)
		defer client.Close()
		for i := 1; i <= maxTCPPipelinedRequests; i++ {
			sendTestQuery(t, client, uint16(i))
			<-r.started
		}
		sendTestQuery(t, client, last-1)
		sendTestQuery(t, client, last)
		synctest.Wait()
		if len(r.started) != 0 || len(slots) != maxTCPPipelinedRequests {
			t.Error("queued frame started a fifth lookup")
		}
		// All four lookups finish just before the request deadline. The client
		// resumes reading after that deadline, within the first write window.
		time.Sleep(29 * time.Second)
		close(r.resume)
		time.Sleep(tcpClientWriteTimeout - time.Second)
		if len(r.started) != 0 {
			t.Error("queued lookup started before a reply drained")
		}
		seen := make(map[uint16]bool)
		for i := range last {
			// Each serialized write gets its own deadline.
			if i > 0 {
				time.Sleep(tcpClientWriteTimeout - time.Second)
			}
			seen[readTestResponse(t, client)] = true
			if i < last-maxTCPPipelinedRequests {
				<-r.started
				synctest.Wait()
				if len(r.started) != 0 {
					t.Error("one reply admitted multiple queued lookups")
				}
			}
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
		go func() { _ = p.serveTCP(context.Background(), l, slots, connections) }()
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
				go func() { _ = p.serveTCP(context.Background(), l, slots, connections) }()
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
		go func() { _ = (Proxy{}).serveTCP(context.Background(), l, slots, connections) }()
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
