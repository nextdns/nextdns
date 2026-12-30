package endpoint

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"time"
)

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
