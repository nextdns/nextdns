package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nextdns/nextdns/config"
	"github.com/nextdns/nextdns/host"
	"github.com/nextdns/nextdns/resolver/endpoint"
)

func Test_isLocalhostMode(t *testing.T) {
	tests := []struct {
		listens []string
		want    bool
	}{
		{[]string{"127.0.0.1:53"}, true},
		{[]string{"127.0.0.1:5353"}, true},
		{[]string{"10.0.0.1:53"}, false},
		{[]string{"127.0.0.1:53", "10.0.0.1:53"}, false},
		{[]string{"10.0.0.1:53", "127.0.0.1:53"}, false},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.listens, ","), func(t *testing.T) {
			if got := isLocalhostMode(&config.Config{Listens: tt.listens}); got != tt.want {
				t.Errorf("isLocalhostMode() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPlainDNSFallbackSelection(t *testing.T) {
	for _, tt := range []struct {
		name      string
		systemDNS []string
		want      string
	}{
		{"IPv4 first", []string{"192.0.2.1", "2001:db8::1"}, "192.0.2.1:53"},
		{"IPv6 first", []string{"2001:db8::1", "192.0.2.1"}, "[2001:db8::1]:53"},
		{"no system DNS", nil, "45.90.28.0:53"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := fallbackManager(t, []string{"-detect-captive-portals"}, "",
				func() error { return context.DeadlineExceeded },
				func() []string { return tt.systemDNS })
			if err := m.Test(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := m.Do(t.Context(), func(e endpoint.Endpoint) error {
				if !e.Equal(&endpoint.DNSEndpoint{Addr: tt.want}) {
					t.Errorf("selected %v, want DNS at %s", e, tt.want)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func certTimeError(notBefore time.Time) error {
	return fmt.Errorf("roundtrip: %w", &endpoint.NotYetValidError{
		Err: errors.New("certificate is not yet valid"), NotBefore: notBefore,
	})
}

// Exercise the normal manager selection and query path without network I/O.
func fallbackManager(t *testing.T, args []string, build string, probe func() error, systemDNS func() []string) *endpoint.Manager {
	t.Helper()
	var c config.Config
	c.Parse("nextdns run", args, false)
	m := nextdnsEndpointManager(host.NewConsoleLogger("test"), &c, systemDNS, build)
	m.Providers = m.Providers[1:] // Skip HTTPS record discovery.
	m.OnChange, m.OnError = nil, nil
	m.EndpointTester = func(e endpoint.Endpoint) endpoint.Tester {
		if e.Protocol() != endpoint.ProtocolDOH {
			t.Errorf("unexpected plaintext probe to %v", e)
		}
		return func(context.Context, string) error { return probe() }
	}
	return m
}

func checkQueryProtocol(t *testing.T, m *endpoint.Manager, want endpoint.Protocol) {
	t.Helper()
	if err := m.Do(t.Context(), func(e endpoint.Endpoint) error {
		if e.Protocol() != want {
			t.Errorf("query used %v, want %v", e, want)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestNextDNSFallbackPolicy(t *testing.T) {
	now := time.Now()
	built := now.Add(time.Hour).Format(time.RFC3339)
	future := certTimeError(now.Add(time.Hour))
	timeout := context.DeadlineExceeded
	unverified := &x509.Certificate{NotBefore: now.Add(time.Hour), DNSNames: []string{"unrelated.test"}}
	invalid := x509.CertificateInvalidError{Reason: x509.Expired, Cert: unverified}
	for _, tt := range []struct {
		name    string
		build   string
		err     error
		args    []string
		wantDNS bool
	}{
		{"cold boot", built, future, nil, true},
		{"healthy DoH", built, nil, nil, false},
		{"ordinary outage", built, timeout, nil, false},
		{"invalid DNS response", built, errors.New("invalid response"), nil, false},
		{"expired", built, certTimeError(now.Add(-2 * time.Hour)), nil, false},
		{"unverified future certificate", built, &tls.CertificateVerificationError{
			UnverifiedCertificates: []*x509.Certificate{unverified}, Err: invalid,
		}, nil, false},
		{"missing peer chain", built, &tls.CertificateVerificationError{Err: invalid}, nil, false},
		{"wrong hostname", built, x509.HostnameError{}, nil, false},
		{"unknown CA", built, x509.UnknownAuthorityError{}, nil, false},
		{"other certificate error", built, x509.CertificateInvalidError{Reason: x509.CANotAuthorizedForThisName, Cert: &x509.Certificate{NotBefore: now.Add(time.Hour)}}, nil, false},
		{"missing certificate", built, x509.CertificateInvalidError{Reason: x509.Expired}, nil, false},
		{"plausible clock", now.Add(-time.Hour).Format(time.RFC3339), future, nil, false},
		{"missing build date", "", future, nil, false},
		{"invalid build date", "unknown", future, nil, false},
		{"explicit opt-out", "", timeout, []string{"-detect-captive-portals=false"}, false},
		{"explicit opt-in", "", timeout, []string{"-detect-captive-portals"}, true},
		{"disable clock recovery", built, future, []string{"-disable-unsecure-dns-fallback"}, false},
		{"disable captive portal first", built, timeout, []string{"-disable-unsecure-dns-fallback", "-detect-captive-portals"}, false},
		{"disable captive portal last", built, future, []string{"-detect-captive-portals", "-disable-unsecure-dns-fallback"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			discovered := false
			m := fallbackManager(t, tt.args, tt.build, func() error { return tt.err }, func() []string {
				discovered = true
				return []string{"192.0.2.1"}
			})
			if err := m.Test(t.Context()); err != nil {
				t.Fatal(err)
			}
			if discovered != tt.wantDNS {
				t.Errorf("system DNS discovery = %t, want %t", discovered, tt.wantDNS)
			}
			want := endpoint.ProtocolDOH
			if tt.wantDNS {
				want = endpoint.ProtocolDNS
			}
			checkQueryProtocol(t, m, want)
		})
	}
}

func TestClockFallbackPrefersWorkingDoH(t *testing.T) {
	built := time.Now().Add(time.Hour).Format(time.RFC3339)
	future := certTimeError(time.Now().Add(time.Hour))
	// The first anycast endpoint fails the time check, the second works.
	attempts := 0
	m := fallbackManager(t, nil, built, func() error {
		attempts++
		if attempts == 1 {
			return future
		}
		return nil
	}, func() []string {
		t.Fatal("looked up system DNS despite healthy DoH")
		return nil
	})
	if err := m.Test(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkQueryProtocol(t, m, endpoint.ProtocolDOH)
}

func TestClockFallbackRequiresFreshProbe(t *testing.T) {
	built := time.Now().Add(time.Hour).Format(time.RFC3339)
	future := certTimeError(time.Now().Add(time.Hour))
	var probeErr error
	m := fallbackManager(t, nil, built, func() error { return probeErr }, func() []string { return nil })
	for _, step := range []struct {
		err  error
		want endpoint.Protocol
	}{
		{future, endpoint.ProtocolDNS},
		{context.DeadlineExceeded, endpoint.ProtocolDOH},
		{future, endpoint.ProtocolDNS},
		{nil, endpoint.ProtocolDOH},
	} {
		probeErr = step.err
		if err := m.Test(t.Context()); err != nil {
			t.Fatal(err)
		}
		checkQueryProtocol(t, m, step.want)
	}
}

func TestClockFallbackShortensCutoffDuringRetest(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		t.Run(fmt.Sprintf("parallel=%t", parallel), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				build := start.Add(time.Hour).Format(time.RFC3339)
				m := fallbackManager(t, nil, build, func() error {
					return certTimeError(start.Add(30 * time.Minute))
				}, func() []string { return nil })
				if err := m.Test(t.Context()); err != nil {
					t.Fatal(err)
				}
				checkQueryProtocol(t, m, endpoint.ProtocolDNS)

				// In the parallel case, stall the preferred endpoint to make
				// the earlier cutoff arrive out of preference order.
				ctx := t.Context()
				slow := endpoint.MustNew("https://slow.test")
				fast := endpoint.MustNew("https://fast.test")
				endpoints := endpoint.StaticProvider{fast, slow}
				if parallel {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
					defer cancel()
					endpoints = endpoint.StaticProvider{slow, fast}
				}
				m.Providers = []endpoint.Provider{endpoints}
				release := make(chan struct{})
				m.EndpointTester = func(e endpoint.Endpoint) endpoint.Tester {
					return func(context.Context, string) error {
						if e == slow {
							<-release
							return context.DeadlineExceeded
						}
						return certTimeError(start.Add(time.Second))
					}
				}
				done := make(chan error, 1)
				go func() { done <- m.Test(ctx) }()
				synctest.Wait()
				checkQueryProtocol(t, m, endpoint.ProtocolDNS)
				time.Sleep(time.Second)
				checkQueryProtocol(t, m, endpoint.ProtocolDOH)
				close(release)
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				checkQueryProtocol(t, m, endpoint.ProtocolDOH)
			})
		})
	}
}

func TestClockFallbackStopsBeforeNextQuery(t *testing.T) {
	for _, tt := range []struct {
		name       string
		buildAfter time.Duration
		certAfter  time.Duration
		stopAfter  time.Duration
		connect    bool
	}{
		{"clock reaches build time", time.Minute, time.Hour, time.Minute, false},
		{"certificate becomes valid", time.Hour, time.Minute, time.Minute, false},
		{"startup deadline", time.Hour, time.Hour, 10 * time.Minute, false},
		{"verified connection", time.Hour, time.Hour, time.Minute, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				build := time.Now().Add(tt.buildAfter).Format(time.RFC3339)
				future := certTimeError(time.Now().Add(tt.certAfter))
				m := fallbackManager(t, nil, build, func() error { return future }, func() []string { return nil })
				if err := m.Test(t.Context()); err != nil {
					t.Fatal(err)
				}
				// A network change just before the deadline must not extend it.
				time.Sleep(tt.stopAfter - time.Second)
				// A replacement certificate cannot postpone the first cutoff.
				future = certTimeError(time.Now().Add(time.Hour))
				if err := m.Test(t.Context()); err != nil {
					t.Fatal(err)
				}
				checkQueryProtocol(t, m, endpoint.ProtocolDNS)
				time.Sleep(time.Second)
				if tt.connect {
					m.OnTLSVerified()
				}
				// Do not wait for the next opportunistic test to stop using UDP.
				checkQueryProtocol(t, m, endpoint.ProtocolDOH)
				synctest.Wait()
				checkQueryProtocol(t, m, endpoint.ProtocolDOH)
			})
		})
	}
}

func TestEndpointRetests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		started := make(chan struct{}, 10)
		finished := make(chan error, 10)
		request := startEndpointRetests(ctx, func(probe context.Context) {
			started <- struct{}{}
			<-probe.Done()
			finished <- probe.Err()
		})
		request()
		<-started
		for range 5 {
			request()
		}
		synctest.Wait()
		if len(started) != 0 {
			t.Fatal("started another retest while the first was blocked")
		}
		for range 2 {
			time.Sleep(endpoint.DefaultBackgroundTestTimeout)
			synctest.Wait()
			if err := <-finished; err != context.DeadlineExceeded {
				t.Fatalf("retest ended with %v, want deadline exceeded", err)
			}
		}
		if len(started) != 1 {
			t.Fatalf("burst started %d follow-up retests, want one", len(started))
		}
		<-started

		request()
		<-started
		request() // One more change is pending when the service stops.
		cancel()
		synctest.Wait()
		if err := <-finished; err != context.Canceled || len(started) != 0 {
			t.Fatalf("shutdown: retest error %v, extra starts %d", err, len(started))
		}
	})
}
