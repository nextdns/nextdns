package main

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nextdns/nextdns/config"
	"github.com/nextdns/nextdns/netstatus"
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

func TestInitialProfiles(t *testing.T) {
	var rules config.Profiles
	for _, rule := range []string{"default", "lan0=lan", "vpn0=vpn"} {
		if err := rules.Set(rule); err != nil {
			t.Fatal(err)
		}
	}
	ip := net.ParseIP("192.0.2.1")
	// The address moved between interfaces after the rules were parsed.
	rules = rules.WithInterfaces([]netstatus.Interface{{Name: "lan0", Addrs: []net.Addr{&net.IPNet{IP: ip}}}})
	calls := 0
	initial, err := initialProfiles(rules, func(name string) ([]netstatus.Interface, error) {
		calls++
		if name != "" {
			t.Fatalf("expected a full interface snapshot, got a read for %q", name)
		}
		return []netstatus.Interface{{Name: "vpn0", Addrs: []net.Addr{&net.IPNet{IP: ip}}}}, nil
	})
	if err != nil || calls != 1 || initial.Get(nil, ip, nil) != "vpn" {
		t.Fatalf("initial profiles = %v, reads = %d, error = %v", initial, calls, err)
	}
	wantErr := errors.New("address enumeration failed")
	initial, err = initialProfiles(rules, func(string) ([]netstatus.Interface, error) { return nil, wantErr })
	if initial != nil || !errors.Is(err, wantErr) {
		t.Fatalf("failed snapshot returned profiles %v, error %v", initial, err)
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
