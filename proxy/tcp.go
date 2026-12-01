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

var tcpClientReadTimeout = 10 * time.Second
var tcpClientWriteTimeout = 10 * time.Second

const maxTCPPipelinedRequests = 4

func (p Proxy) serveTCP(l net.Listener, inflightRequests chan struct{}) error {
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
		go func() {
			if err := p.serveTCPConn(c, inflightRequests, bpool); err != nil {
				if p.ErrorLog != nil {
					p.ErrorLog(err)
				}
			}
		}()
	}
}

func (p Proxy) serveTCPConn(c net.Conn, inflightRequests chan struct{}, bpool *sync.Pool) error {
	defer c.Close()
	localAddr := c.LocalAddr()
	remoteAddr := c.RemoteAddr()
	localIP := addrIP(localAddr)
	sourceIP := addrIP(remoteAddr)
	localPort := addrPort(localAddr)
	remotePort := addrPort(remoteAddr)
	var writeMu sync.Mutex
	pending := make(chan struct{}, maxTCPPipelinedRequests)

	for {
		pending <- struct{}{}
		if tcpClientReadTimeout > 0 {
			_ = c.SetReadDeadline(time.Now().Add(tcpClientReadTimeout))
		}
		bp := bpool.Get().(*tcpBuf)
		buf := bp[:]
		qsize, err := readTCP(c, buf)
		_ = c.SetReadDeadline(time.Time{})
		if err != nil {
			bpool.Put(bp)
			<-pending
			if err == io.EOF {
				return nil
			}
			return fmt.Errorf("TCP read: %v", err)
		}
		if qsize <= 14 {
			bpool.Put(bp)
			<-pending
			return fmt.Errorf("query too small: %d", qsize)
		}
		if !tryAcquireRequest(inflightRequests) {
			bpool.Put(bp)
			<-pending
			return errTooManyInflightRequests
		}
		start := time.Now()
		go func(bp *tcpBuf, qsize int, start time.Time) {
			var err error
			var rsize int
			var ri resolver.ResolveInfo
			buf := bp[:]
			q, err := query.New(buf[:qsize], sourceIP, localIP)
			if err != nil {
				p.logErr(err)
			}
			rbp := bpool.Get().(*tcpBuf)
			rbuf := rbp[:]
			released := false
			release := func() {
				if !released {
					bpool.Put(bp)
					bpool.Put(rbp)
					<-inflightRequests
					released = true
				}
			}
			defer func() { <-pending }()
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
			// EDNS client addresses can point into the pooled request buffer.
			q.PeerIP = append(net.IP(nil), q.PeerIP...)
			release()
			writeMu.Lock()
			if tcpClientWriteTimeout > 0 {
				_ = c.SetWriteDeadline(time.Now().Add(tcpClientWriteTimeout))
			}
			n, werr := c.Write(frame)
			if werr == nil && n != len(frame) {
				werr = io.ErrShortWrite
			}
			if werr != nil {
				_ = c.Close()
			}
			writeMu.Unlock()
			if err == nil {
				err = werr
			} else if werr != nil {
				err = fmt.Errorf("%v (write: %w)", err, werr)
			}
		}(bp, qsize, start)
	}
}

func readTCP(r io.Reader, buf []byte) (int, error) {
	var length uint16
	if err := binary.Read(r, binary.BigEndian, &length); err != nil {
		return -1, err
	}
	if length > maxTCPSize {
		return -1, errors.New("message too large")
	}
	return io.ReadFull(r, buf[:length])
}
