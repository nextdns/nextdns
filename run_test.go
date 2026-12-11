package main

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nextdns/nextdns/config"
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
