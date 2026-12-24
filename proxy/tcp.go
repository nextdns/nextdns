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
const maxTCPQueuedRequests = 32

var errTCPIdle = errors.New("idle TCP connection")
var errTCPPipelineTimeout = errors.New("TCP pipeline wait timed out")
var errTCPQueueFull = errors.New("TCP query queue full")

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

func (p Proxy) serveTCP(ctx context.Context, l net.Listener, inflightRequests, connections chan struct{}) error {
	// On shutdown or an accept failure, close all accepted sockets before
	// returning. A restart can then safely allocate a new connection budget.
	ctx, cancel := context.WithCancel(ctx)
	var handlers sync.WaitGroup
	defer handlers.Wait()
	defer cancel()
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
		if ctx.Err() != nil {
			c.Close()
			return ctx.Err()
		}
		select {
		case connections <- struct{}{}:
		default:
			c.Close()
			continue
		}
		handlers.Add(1)
		go func() {
			err := p.serveTCPConn(ctx, c, inflightRequests, bpool)
			<-connections
			handlers.Done()
			if err != nil && !errors.Is(err, errTCPIdle) {
				p.logErr(err)
			}
		}()
	}
}

func (p Proxy) serveTCPConn(ctx context.Context, c net.Conn, inflightRequests chan struct{}, bpool *sync.Pool) error {
	// Outstanding lookups keep their own inflight slots until they return.
	// Closing a connection must not wait for a resolver or a log callback.
	connCtx, cancelConn := context.WithCancel(ctx)
	defer c.Close()
	defer cancelConn()
	localAddr := c.LocalAddr()
	remoteAddr := c.RemoteAddr()
	localIP := addrIP(localAddr)
	sourceIP := addrIP(remoteAddr)
	localPort := addrPort(localAddr)
	remotePort := addrPort(remoteAddr)
	writer := make(chan struct{}, 1)

	// Keep reading while all workers are busy so a disconnect can cancel
	// outstanding lookups, even in the middle of another frame.
	frames := make(chan tcpFrame)
	go readTCPFrames(connCtx, c, frames)
	finished := make(chan struct{}, maxTCPPipelinedRequests)
	var queue [][]byte
	var active, queuedBytes int
	var timer *time.Timer
	var pipelineTimeout <-chan time.Time
	for {
		var buf []byte
		select {
		case <-connCtx.Done():
			return nil
		case frame := <-frames:
			if frame.err != nil {
				if frame.err == io.EOF || connCtx.Err() != nil {
					return nil
				}
				if active > 0 && errors.Is(frame.err, errTCPIdle) {
					continue
				}
				return fmt.Errorf("TCP read: %w", frame.err)
			}
			buf = frame.buf
			if active == maxTCPPipelinedRequests {
				// Bound both queue length and aggregate payload on small routers.
				if len(queue) == maxTCPQueuedRequests || queuedBytes+len(buf) > maxTCPSize {
					return errTCPQueueFull
				}
				queue = append(queue, buf)
				queuedBytes += len(buf)
				continue
			}
		case <-finished:
			active--
			if len(queue) == 0 {
				if pipelineTimeout != nil {
					timer.Stop()
					pipelineTimeout = nil
				}
				continue
			}
			buf, queue[0] = queue[0], nil
			queue = queue[1:]
			queuedBytes -= len(buf)
		case <-pipelineTimeout:
			return errTCPPipelineTimeout
		}
		// A frame or completion can be ready at the same time as shutdown.
		if connCtx.Err() != nil {
			return nil
		}
		active++
		// Only a full pipeline can stall admission. Allow time for resolution
		// and all serialized writes before closing a stalled connection.
		if active == maxTCPPipelinedRequests {
			deadline := time.Now().Add(max(tcpClientReadTimeout, p.Timeout))
			wait := time.Until(deadline.Add(maxTCPPipelinedRequests * tcpClientWriteTimeout))
			if timer == nil {
				timer = time.NewTimer(wait)
				defer timer.Stop()
			} else {
				timer.Reset(wait)
			}
			pipelineTimeout = timer.C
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
				finished <- struct{}{}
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
				if err = connCtx.Err(); err != nil {
					return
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

type tcpFrame struct {
	buf []byte
	err error
}

func readTCPFrames(ctx context.Context, c net.Conn, frames chan<- tcpFrame) {
	for {
		buf, err := readTCP(c)
		select {
		case frames <- tcpFrame{buf, err}:
		case <-ctx.Done():
			return
		}
		if err != nil && !errors.Is(err, errTCPIdle) {
			return
		}
	}
}

func readTCP(c net.Conn) ([]byte, error) {
	var header [2]byte
	_ = c.SetReadDeadline(time.Now().Add(tcpClientReadTimeout))
	if n, err := io.ReadFull(c, header[:]); err != nil {
		// Only a timeout between frames is a normal idle close.
		var netErr net.Error
		if n == 0 && errors.As(err, &netErr) && netErr.Timeout() {
			return nil, fmt.Errorf("%w: %w", errTCPIdle, err)
		}
		return nil, err
	}
	size := binary.BigEndian.Uint16(header[:])
	if size <= 14 {
		return nil, fmt.Errorf("query too small: %d", size)
	}
	buf := make([]byte, size)
	_, err := io.ReadFull(c, buf)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return buf, err
}
