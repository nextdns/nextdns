package proxy

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"sync"
	"time"

	"github.com/nextdns/nextdns/resolver"
	"github.com/nextdns/nextdns/resolver/query"
	"golang.org/x/net/dns/dnsmessage"
)

const maxTCPSize = 65535

type tcpBuf [maxTCPSize]byte

const tcpClientReadTimeout = 10 * time.Second
const tcpClientWriteTimeout = 10 * time.Second

const maxTCPPipelinedRequests = 4
const maxTCPConnections = 128
const maxTCPLogCallbacks = 32

var errTCPIdle = errors.New("idle TCP connection")
var errTCPPipelineTimeout = errors.New("TCP pipeline wait timed out")

// Log in the existing worker after releasing its slots. Limit the number of
// workers a slow sink can retain, independently for query and error logs.
func limitTCPLog[T any](log func(T)) func(T) {
	if log == nil {
		return nil
	}
	slots := make(chan struct{}, maxTCPLogCallbacks)
	return func(v T) {
		if !tryAcquireRequest(slots) {
			return
		}
		defer func() { <-slots }()
		log(v)
	}
}

func (p Proxy) serveTCP(l net.Listener, inflightRequests, connections chan struct{}) error {
	p.QueryLog = limitTCPLog(p.QueryLog)
	p.ErrorLog = limitTCPLog(p.ErrorLog)
	bpool := &sync.Pool{
		New: func() any {
			return new(tcpBuf)
		},
	}

	for {
		c, err := l.Accept()
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				continue
			}
			return err
		}
		select {
		case connections <- struct{}{}:
		default:
			c.Close()
			continue
		}
		go func() {
			err := p.serveTCPConn(c, inflightRequests, bpool)
			<-connections
			if err != nil && !errors.Is(err, errTCPIdle) {
				p.logErr(err)
			}
		}()
	}
}

func (p Proxy) serveTCPConn(c net.Conn, inflightRequests chan struct{}, bpool *sync.Pool) error {
	// Outstanding lookups keep their own inflight slots until they return.
	// Closing a connection must not wait for a resolver or a log callback.
	connCtx, cancelConn := context.WithCancel(context.Background())
	defer c.Close()
	defer cancelConn()
	localAddr := c.LocalAddr()
	remoteAddr := c.RemoteAddr()
	localIP := addrIP(localAddr)
	sourceIP := addrIP(remoteAddr)
	localPort := addrPort(localAddr)
	remotePort := addrPort(remoteAddr)
	writer := make(chan struct{}, 1)
	pending := make(chan struct{}, maxTCPPipelinedRequests)

	for {
		buf, err := p.readTCP(connCtx, c, pending)
		if err != nil {
			if err == io.EOF || connCtx.Err() != nil {
				return nil
			}
			return fmt.Errorf("TCP read: %w", err)
		}
		if !tryAcquireRequest(inflightRequests) {
			return errTooManyInflightRequests
		}
		qsize := len(buf)
		start := time.Now()
		go func() {
			var err, parseErr error
			var rsize int
			var ri resolver.ResolveInfo
			var q query.Query
			rbp := bpool.Get().(*tcpBuf)
			rbuf := rbp[:]
			released := false
			release := func() {
				if !released {
					bpool.Put(rbp)
					<-inflightRequests
					released = true
				}
			}
			defer func() {
				if r := recover(); r != nil {
					stackBuf := make([]byte, 64<<10)
					stackBuf = stackBuf[:runtime.Stack(stackBuf, false)]
					err = fmt.Errorf("panic: %v: %s", r, string(stackBuf))
				}
				release()
				<-pending
				duration := time.Since(start)
				p.logErr(parseErr)
				p.logQuery(QueryInfo{
					SourceIP:          sourceIP,
					RemotePort:        remotePort,
					LocalPort:         localPort,
					PeerIP:            q.PeerIP,
					Protocol:          "TCP",
					Type:              q.Type.String(),
					Name:              q.Name,
					QuerySize:         qsize,
					ResponseSize:      rsize,
					Duration:          duration,
					Profile:           ri.Profile,
					FromCache:         ri.FromCache,
					UpstreamTransport: ri.Transport,
					Error:             err,
				})
			}()

			q, err = query.New(buf, sourceIP, localIP)
			parseErr = err
			if err != nil {
				// Malformed query: reply with FORMERR and skip upstream resolution.
				rsize = replyRCode(dnsmessage.RCodeFormatError, q, rbuf)
			} else {
				ctx := connCtx
				if p.Timeout > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, p.Timeout)
					defer cancel()
				}
				rsize, ri, err = p.Resolve(ctx, q, rbuf)
				if canceled := connCtx.Err(); canceled != nil {
					err = canceled
					return
				}
				if err != nil || rsize <= 0 || rsize > maxTCPSize {
					rsize = replyRCode(dnsmessage.RCodeServerFailure, q, rbuf)
				}
			}
			// The response owns a right-sized frame, so neither the shared query
			// slot nor pooled buffers are held while a client delays reading.
			frame := make([]byte, 2+rsize)
			binary.BigEndian.PutUint16(frame, uint16(rsize))
			copy(frame[2:], rbuf[:rsize])
			release()
			writer <- struct{}{}
			_ = c.SetWriteDeadline(time.Now().Add(tcpClientWriteTimeout))
			n, werr := c.Write(frame)
			if werr == nil && n != len(frame) {
				werr = io.ErrShortWrite
			}
			if werr != nil {
				cancelConn()
				_ = c.Close()
			}
			<-writer
			if err == nil {
				err = werr
			} else if werr != nil {
				err = fmt.Errorf("%v (write: %w)", err, werr)
			}
		}()
	}
}

func (p Proxy) readTCP(ctx context.Context, c net.Conn, pending chan struct{}) ([]byte, error) {
	// A reply can wait for resolution and then for all the serialized writes.
	deadline := time.Now().Add(max(tcpClientReadTimeout, p.Timeout))
	deadline = deadline.Add(maxTCPPipelinedRequests * tcpClientWriteTimeout)

	// Read just the length even when the pipeline is full so that EOF can
	// promptly cancel outstanding lookups. Defer allocation until admission.
	var header [2]byte
	for {
		_ = c.SetReadDeadline(time.Now().Add(tcpClientReadTimeout))
		n, err := io.ReadFull(c, header[:])
		if err == nil {
			break
		}
		// Only a timeout between frames is a normal idle close.
		var netErr net.Error
		if n != 0 || !errors.As(err, &netErr) || !netErr.Timeout() {
			return nil, err
		}
		if len(pending) == 0 {
			return nil, fmt.Errorf("%w: %w", errTCPIdle, err)
		}
		if !time.Now().Before(deadline) {
			return nil, errTCPPipelineTimeout
		}
	}
	size := binary.BigEndian.Uint16(header[:])
	if size <= 14 {
		return nil, fmt.Errorf("query too small: %d", size)
	}
	if !tryAcquireRequest(pending) {
		select {
		case pending <- struct{}{}:
			_ = c.SetReadDeadline(time.Now().Add(tcpClientReadTimeout))
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Until(deadline)):
			return nil, errTCPPipelineTimeout
		}
	}
	buf := make([]byte, size)
	_, err := io.ReadFull(c, buf)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return buf, err
}
