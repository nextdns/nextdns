package endpoint

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

type ClientInfo struct {
	ID    string
	IP    string
	Model string
	Name  string
}

// Endpoint represents a DoH  server endpoint.
type DOHEndpoint struct {
	// Hostname use to contact the DoH server. If Bootstrap is provided,
	// Hostname is only used for TLS verification.
	Hostname string

	// Path to use with DoH HTTP requests. If empty, the path received in the
	// request by Transport is left untouched.
	Path string

	// Bootstrap is the IPs to use to contact the DoH server. When provided, no
	// DNS request is necessary to contact the DoH server. The fastest IP is
	// used.
	Bootstrap []string `json:"ips"`

	// ALPN is the list of alpn-id declared to be supported by the endpoint
	// through HTTPSSVC or Alt-Svc. If missing, h2 is assumed.
	ALPN []string

	once        sync.Once
	transport   http.RoundTripper
	onConnectMu sync.RWMutex
	onConnect   func(*ConnectInfo)
}

func (e *DOHEndpoint) Protocol() Protocol {
	return ProtocolDOH
}

func (e *DOHEndpoint) Equal(e2 Endpoint) bool {
	if e2, ok := e2.(*DOHEndpoint); ok {
		if e.Hostname != e2.Hostname || e.Path != e2.Path || len(e.Bootstrap) != len(e2.Bootstrap) {
			return false
		}
		for i := range e.Bootstrap {
			if e.Bootstrap[i] != e2.Bootstrap[i] {
				return false
			}
		}
		return true
	}
	return false
}

func (e *DOHEndpoint) String() string {
	if len(e.Bootstrap) != 0 {
		return fmt.Sprintf("https://%s%s#%s", e.Hostname, e.Path, strings.Join(e.Bootstrap, ","))
	}
	return fmt.Sprintf("https://%s%s", e.Hostname, e.Path)
}

func (e *DOHEndpoint) Exchange(ctx context.Context, payload, buf []byte) (n int, err error) {
	req, _ := http.NewRequest("POST", "https://nowhere"+e.Path, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/dns-message")
	req = req.WithContext(ctx)
	res, err := e.RoundTrip(req)
	if err != nil {
		var uaeErr x509.UnknownAuthorityError
		if errors.As(err, &uaeErr) {
			return 0, fmt.Errorf("roundtrip: %v (subject=%v, issuer=%v)",
				err, uaeErr.Cert.Subject, uaeErr.Cert.Issuer)
		}
		var invalid x509.CertificateInvalidError
		if errors.As(err, &invalid) {
			return 0, fmt.Errorf("roundtrip: %w", certificateTimeError(err, e.Hostname, getRootCAs(), time.Now()))
		}
		return 0, fmt.Errorf("roundtrip: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("status: %d", res.StatusCode)
	}
	n, err = res.Body.Read(buf)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, fmt.Errorf("read: %v", err)
	}
	return n, nil
}

// NotYetValidError marks a rejected DoH handshake whose certificate chain
// verifies for the intended host once the clock reaches NotBefore.
type NotYetValidError struct {
	Err       error
	NotBefore time.Time
}

func (e *NotYetValidError) Error() string { return e.Err.Error() }
func (e *NotYetValidError) Unwrap() error { return e.Err }

// The time check can fail before the hostname or chain has been checked.
// Recheck the rejected chain for clock recovery only. Never accept this
// connection or change the TLS transport's clock or trust settings.
func certificateTimeError(err error, hostname string, roots *x509.CertPool, now time.Time) error {
	var verification *tls.CertificateVerificationError
	if hostname == "" || !errors.As(err, &verification) || len(verification.UnverifiedCertificates) == 0 {
		return err
	}
	chain := verification.UnverifiedCertificates
	// Go uses Expired for both ends of a certificate's validity period.
	var invalid x509.CertificateInvalidError
	if !errors.As(verification.Err, &invalid) || invalid.Reason != x509.Expired ||
		invalid.Cert == nil || chain[0] == nil || !invalid.Cert.Equal(chain[0]) ||
		!now.Before(chain[0].NotBefore) {
		return err
	}
	opts := x509.VerifyOptions{
		DNSName:       hostname,
		Roots:         roots,
		Intermediates: x509.NewCertPool(),
		CurrentTime:   chain[0].NotBefore,
	}
	for _, cert := range chain[1:] {
		if cert == nil {
			return err
		}
		opts.Intermediates.AddCert(cert)
	}
	if _, verifyErr := chain[0].Verify(opts); verifyErr != nil {
		return err
	}
	return &NotYetValidError{Err: err, NotBefore: chain[0].NotBefore}
}

// initTransport lazily builds the transport exactly once. Both RoundTrip and
// closeTransport go through it so every read of e.transport is ordered after the
// single write -- important now that queries read the active endpoint lock-free
// and can race an endpoint swap's closeTransport against a first-use init.
func (e *DOHEndpoint) initTransport() {
	e.once.Do(func() {
		if e.transport == nil {
			e.transport = newTransport(e)
		}
	})
}

func (e *DOHEndpoint) RoundTrip(req *http.Request) (resp *http.Response, err error) {
	e.initTransport()
	return e.transport.RoundTrip(req)
}

func (e *DOHEndpoint) closeTransport() {
	if e == nil {
		return
	}
	e.initTransport()
	rt := e.transport
	for {
		switch t := rt.(type) {
		case nil:
			return
		case transport:
			rt = t.RoundTripper
		case *transport:
			rt = t.RoundTripper
		case roundTripperConnectTracer:
			rt = t.RoundTripper
		case *roundTripperConnectTracer:
			rt = t.RoundTripper
		case interface{ CloseIdleConnections() }:
			t.CloseIdleConnections()
			return
		default:
			return
		}
	}
}

func (e *DOHEndpoint) setOnConnect(fn func(*ConnectInfo)) {
	e.onConnectMu.Lock()
	e.onConnect = fn
	e.onConnectMu.Unlock()
}

func (e *DOHEndpoint) getOnConnect() func(*ConnectInfo) {
	e.onConnectMu.RLock()
	fn := e.onConnect
	e.onConnectMu.RUnlock()
	return fn
}
