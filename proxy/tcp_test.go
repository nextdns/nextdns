package proxy

import (
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"testing"
	"time"
)

type observedConn struct {
	net.Conn
	reading chan struct{}
	writing chan struct{}
}

func (c observedConn) Read(p []byte) (int, error) {
	if c.reading != nil {
		select {
		case c.reading <- struct{}{}:
		default:
		}
	}
	return c.Conn.Read(p)
}

func (c observedConn) Write(p []byte) (int, error) {
	if c.writing != nil {
		select {
		case c.writing <- struct{}{}:
		default:
		}
	}
	return c.Conn.Write(p)
}

func TestServeTCPConn_IdleReadTimeout(t *testing.T) {
	prev := tcpClientReadTimeout
	tcpClientReadTimeout = 50 * time.Millisecond
	t.Cleanup(func() {
		tcpClientReadTimeout = prev
	})

	server, client := net.Pipe()
	defer client.Close()

	bpool := &sync.Pool{
		New: func() any {
			return new(tcpBuf)
		},
	}
	inflightRequests := make(chan struct{}, 1)
	errC := make(chan error, 1)
	reading := make(chan struct{}, 1)

	go func() {
		errC <- (Proxy{}).serveTCPConn(observedConn{Conn: server, reading: reading}, inflightRequests, bpool)
	}()

	<-reading
	// An idle connection must not reserve a shared query slot.
	if got := len(inflightRequests); got != 0 {
		t.Fatalf("idle connection holds %d slots", got)
	}

	select {
	case err := <-errC:
		if err == nil {
			t.Fatal("serveTCPConn() err = nil, want timeout error")
		}
	case <-time.After(250 * time.Millisecond):
		t.Fatal("serveTCPConn() did not time out idle client")
	}

	if got := len(inflightRequests); got != 0 {
		t.Fatalf("inflightRequests len = %d, want 0", got)
	}
}

func TestServeTCPConn_FullLimitDoesNotBlock(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close()

	bpool := &sync.Pool{New: func() any { return new(tcpBuf) }}
	inflightRequests := make(chan struct{}, 1)
	inflightRequests <- struct{}{}
	errC := make(chan error, 1)
	go func() {
		errC <- (Proxy{}).serveTCPConn(server, inflightRequests, bpool)
	}()

	go func() {
		frame := make([]byte, 17)
		binary.BigEndian.PutUint16(frame, 15)
		_, _ = client.Write(frame)
	}()

	select {
	case err := <-errC:
		if !errors.Is(err, errTooManyInflightRequests) {
			t.Fatalf("serveTCPConn() error = %v, want inflight limit error", err)
		}
	case <-time.After(250 * time.Millisecond):
		t.Fatal("serveTCPConn() blocked on a full inflight limit")
	}
}

// A client that does not read its reply must not retain the shared slot.
func TestServeTCPConn_BlockedReplyReleasesSlot(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close()
	bpool := &sync.Pool{New: func() any { return new(tcpBuf) }}
	inflight := make(chan struct{}, 1)
	errC := make(chan error, 1)
	writing := make(chan struct{}, 1)
	go func() { errC <- (Proxy{}).serveTCPConn(observedConn{Conn: server, writing: writing}, inflight, bpool) }()

	frame := make([]byte, 17)
	binary.BigEndian.PutUint16(frame, 15)
	if _, err := client.Write(frame); err != nil {
		t.Fatal(err)
	}
	select {
	case <-writing:
	case <-time.After(time.Second):
		t.Fatal("response write did not start")
	}
	// The response is a FORMERR; do not read it until after another query
	// can acquire the shared slot.
	deadline := time.After(time.Second)
	for !tryAcquireRequest(inflight) {
		select {
		case <-deadline:
			t.Fatal("blocked reply retained the shared slot")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	<-inflight
	if _, err := readTCP(client, make([]byte, maxTCPSize)); err != nil {
		t.Fatal(err)
	}
	client.Close()
	select {
	case <-errC:
	case <-time.After(time.Second):
		t.Fatal("connection did not stop")
	}
}

func TestServeTCPConn_BlockedReplyTimesOut(t *testing.T) {
	prev := tcpClientWriteTimeout
	tcpClientWriteTimeout = 50 * time.Millisecond
	t.Cleanup(func() { tcpClientWriteTimeout = prev })
	server, client := net.Pipe()
	defer client.Close()
	bpool := &sync.Pool{New: func() any { return new(tcpBuf) }}
	logged := make(chan QueryInfo, 1)
	errC := make(chan error, 1)
	p := Proxy{QueryLog: func(info QueryInfo) { logged <- info }}
	go func() { errC <- p.serveTCPConn(server, make(chan struct{}, 1), bpool) }()
	frame := make([]byte, 17)
	binary.BigEndian.PutUint16(frame, 15)
	if _, err := client.Write(frame); err != nil {
		t.Fatal(err)
	}
	select {
	case info := <-logged:
		if info.Error == nil {
			t.Fatal("expected write timeout error")
		}
	case <-time.After(time.Second):
		t.Fatal("blocked reply did not time out")
	}
	select {
	case <-errC:
	case <-time.After(time.Second):
		t.Fatal("write timeout did not close the connection")
	}
}
