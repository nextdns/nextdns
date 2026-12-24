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

var errTCPIdle = errors.New("idle TCP connection")

func (p Proxy) serveTCP(l net.Listener, inflightRequests, connections chan struct{}) error {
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
			defer func() { <-connections }()
			if err := p.serveTCPConn(c, inflightRequests, bpool); !errors.Is(err, errTCPIdle) {
				p.logErr(err)
			}
		}()
	}
}

func (p Proxy) serveTCPConn(c net.Conn, inflightRequests chan struct{}, bpool *sync.Pool) error {
	// Close the socket before waiting for workers. Keep the connection budget
	// until the last worker exits, including any synchronous log callback.
	var workers sync.WaitGroup
	defer workers.Wait()
	defer c.Close()
	localAddr := c.LocalAddr()
	remoteAddr := c.RemoteAddr()
	localIP := addrIP(localAddr)
	sourceIP := addrIP(remoteAddr)
	localPort := addrPort(localAddr)
	remotePort := addrPort(remoteAddr)
	writer := make(chan struct{}, 1)
	pending := make(chan struct{}, maxTCPPipelinedRequests)

	for {
		// A full pipeline may be waiting on a synchronous logging callback.
		// Bound that wait so the socket can still close.
		if !tryAcquireRequest(pending) {
			select {
			case pending <- struct{}{}:
			case <-time.After(max(tcpClientReadTimeout, p.Timeout)):
				return errors.New("TCP pipeline wait timed out")
			}
		}
		_ = c.SetReadDeadline(time.Now().Add(tcpClientReadTimeout))
		buf, err := readTCP(c)
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return fmt.Errorf("TCP read: %w", err)
		}
		if !tryAcquireRequest(inflightRequests) {
			return errTooManyInflightRequests
		}
		qsize := len(buf)
		start := time.Now()
		workers.Go(func() {
			defer func() { <-pending }()
			var err error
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
					Duration:          time.Since(start),
					Profile:           ri.Profile,
					FromCache:         ri.FromCache,
					UpstreamTransport: ri.Transport,
					Error:             err,
				})
			}()

			q, err = query.New(buf, sourceIP, localIP)
			parseErr := err
			if err != nil {
				// Malformed query: reply with FORMERR and skip upstream resolution.
				rsize = replyRCode(dnsmessage.RCodeFormatError, q, rbuf)
			} else {
				ctx := context.Background()
				if p.Timeout > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, p.Timeout)
					defer cancel()
				}
				if rsize, ri, err = p.Resolve(ctx, q, rbuf); err != nil || rsize <= 0 || rsize > maxTCPSize {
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
				_ = c.Close()
			}
			<-writer
			if parseErr != nil {
				p.logErr(parseErr)
			}
			if err == nil {
				err = werr
			} else if werr != nil {
				err = fmt.Errorf("%v (write: %w)", err, werr)
			}
		})
	}
}

func readTCP(r io.Reader) ([]byte, error) {
	var header [2]byte
	if n, err := io.ReadFull(r, header[:]); err != nil {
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
	_, err := io.ReadFull(r, buf)
	return buf, err
}
