package endpoint

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestManager_DiscoveryTimeoutTriesLaterProviders(t *testing.T) {
	for _, tc := range []struct {
		name        string
		staticWorks bool
	}{
		{"static DoH available", true},
		{"only system DNS available", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				blocked := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					<-req.Context().Done()
					return nil, req.Context().Err()
				})
				static := &DOHEndpoint{Hostname: "static", transport: blocked}
				system := &DNSEndpoint{Addr: "192.0.2.1:53"}
				var want Endpoint = system
				if tc.staticWorks {
					static.transport = &errTransport{}
					want = static
				}
				m := Manager{
					Providers: []Provider{
						&SourceHTTPSSVCProvider{Hostname: "discovery.example", Source: &DOHEndpoint{transport: blocked}},
						StaticProvider{static},
						StaticProvider{system},
					},
					EndpointTester: func(e Endpoint) Tester {
						if e == system {
							return func(context.Context, string) error { return nil }
						}
						return nil
					},
				}
				ctx, cancel := context.WithTimeout(t.Context(), DefaultBackgroundTestTimeout)
				defer cancel()
				if err := m.Test(ctx); err != nil {
					t.Fatal(err)
				}
				if got := m.activeEndpoint.Load().Endpoint; got != want {
					t.Errorf("selected %v, want %v", got, want)
				}
			})
		})
	}
}

func probeCandidates() (discovered, anycast StaticProvider, system *DNSEndpoint) {
	discovered = StaticProvider{
		&DOHEndpoint{Hostname: "unicast1"}, &DOHEndpoint{Hostname: "unicast2"},
		&DOHEndpoint{Hostname: "unicast3"}, &DOHEndpoint{Hostname: "unicast4"},
		&DOHEndpoint{Hostname: "unicast5"}, &DOHEndpoint{Hostname: "unicast6"},
	}
	anycast = StaticProvider{&DOHEndpoint{Hostname: "anycast1"}, &DOHEndpoint{Hostname: "anycast2"}}
	return discovered, anycast, &DNSEndpoint{Addr: "192.0.2.1:53"}
}

func TestManager_SlowPreferredDoHBeforePlainDNS(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		discovered, anycast, system := probeCandidates()
		preferred := &closeTrackingTransport{RoundTripper: &errTransport{}}
		discovered[0].(*DOHEndpoint).transport = preferred
		discovered[2] = discovered[0]
		unused := &closeTrackingTransport{RoundTripper: &errTransport{}}
		discovered[1].(*DOHEndpoint).transport = unused
		m := Manager{
			Providers: []Provider{discovered, anycast, StaticProvider{system}},
			EndpointTester: func(e Endpoint) Tester {
				return func(ctx context.Context, _ string) error {
					if e != discovered[0] {
						return nil
					}
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(4 * time.Second):
						return nil
					}
				}
			},
		}
		ctx, cancel := context.WithTimeout(t.Context(), DefaultBackgroundTestTimeout)
		defer cancel()
		if err := m.Test(ctx); err != nil {
			t.Fatal(err)
		}
		if got := m.activeEndpoint.Load().Endpoint; got != discovered[0] {
			t.Errorf("selected %v, want %v", got, discovered[0])
		}
		if unused.closes != 1 {
			t.Errorf("unused probe idle cleanup calls = %d, want 1", unused.closes)
		}
		if preferred.closes != 0 {
			t.Error("cleanup closed the selected transport through a duplicate candidate")
		}
	})
}

func TestManager_StalledFirstProbeKeepsSlowActiveDoH(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		discovered, anycast, system := probeCandidates()
		m := Manager{
			InitEndpoint: discovered[1],
			Providers:    []Provider{discovered, anycast, StaticProvider{system}},
			EndpointTester: func(e Endpoint) Tester {
				return func(ctx context.Context, _ string) error {
					switch e {
					case discovered[1]:
						select {
						case <-time.After(4 * time.Second):
							return nil
						case <-ctx.Done():
							return ctx.Err()
						}
					case system:
						return nil
					default:
						<-ctx.Done()
						return ctx.Err()
					}
				}
			},
		}
		active, err := m.getActiveEndpoint(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), DefaultBackgroundTestTimeout)
		defer cancel()
		if err := m.Test(ctx); err != nil {
			t.Fatal(err)
		}
		if got := m.activeEndpoint.Load(); got != active {
			t.Errorf("selected %v, want %v", got.Endpoint, active.Endpoint)
		}
	})
}

func TestManager_StalledProbesLeaveTimeForFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		discovered, anycast, system := probeCandidates()
		var tried []Endpoint
		m := Manager{
			Providers: []Provider{discovered, anycast, StaticProvider{system}},
			OnError: func(e Endpoint, err error) {
				tried = append(tried, e)
			},
			EndpointTester: func(e Endpoint) Tester {
				return func(ctx context.Context, _ string) error {
					if e.Protocol() == ProtocolDNS {
						return ctx.Err()
					}
					<-ctx.Done()
					return ctx.Err()
				}
			},
		}
		ctx, cancel := context.WithTimeout(t.Context(), DefaultBackgroundTestTimeout)
		defer cancel()
		if err := m.Test(ctx); err != nil {
			t.Fatal(err)
		}
		if want := slices.Concat(discovered, anycast); !slices.Equal(tried, want) {
			t.Errorf("probe order = %v, want %v", tried, want)
		}
		if got := m.activeEndpoint.Load().Endpoint; got != system {
			t.Errorf("selected %v, want %v", got, system)
		}
	})
}

func TestManager_BackgroundTimeoutRearmsRecovery(t *testing.T) {
	for _, trigger := range []string{"query failures", "short interval"} {
		t.Run(trigger, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				initial := &DOHEndpoint{Hostname: "initial"}
				healthy := &DOHEndpoint{Hostname: "healthy", transport: &errTransport{}}
				scans := 0
				m := Manager{
					InitEndpoint:          initial,
					ErrorThreshold:        2,
					BackgroundTestTimeout: time.Second,
					Providers: []Provider{ProviderFunc(func(ctx context.Context) ([]Endpoint, error) {
						scans++
						if scans == 1 {
							<-ctx.Done()
							return nil, ctx.Err()
						}
						return []Endpoint{healthy}, nil
					})},
				}
				fail := func(Endpoint) error { return errors.New("unreachable") }
				_ = m.Do(t.Context(), fail)
				synctest.Wait()
				_ = m.Do(t.Context(), fail)
				time.Sleep(2 * time.Second)
				synctest.Wait()
				if got := m.activeEndpoint.Load().Endpoint; got != initial {
					t.Fatalf("timeout selected %v, want %v", got, initial)
				}
				if trigger == "short interval" {
					time.Sleep(minTestIntervalFailed)
					_ = m.Do(t.Context(), func(Endpoint) error { return nil })
				} else {
					_ = m.Do(t.Context(), fail)
					_ = m.Do(t.Context(), fail)
				}
				synctest.Wait()
				if got := m.activeEndpoint.Load().Endpoint; got != healthy {
					t.Errorf("retry selected %v, want %v", got, healthy)
				}
			})
		})
	}
}

func TestManager_EmptyDiscoveryKeepsInitEndpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := Manager{
			InitEndpoint: &DOHEndpoint{Hostname: "initial"},
			Providers: []Provider{ProviderFunc(func(ctx context.Context) ([]Endpoint, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			})},
		}
		active, err := m.getActiveEndpoint(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), DefaultBackgroundTestTimeout)
		defer cancel()
		if err := m.Test(ctx); err == nil {
			t.Error("expected an error when discovery returned no endpoints")
		}
		if m.activeEndpoint.Load() != active {
			t.Error("failed discovery replaced the initial endpoint")
		}
	})
}

func TestManager_ExpiredDiscoveryKeepsActiveEndpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		active := &DOHEndpoint{Hostname: "primary", transport: &errTransport{}}
		m := Manager{Providers: []Provider{StaticProvider{active}}}
		if err := m.Test(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.Providers = []Provider{
			ProviderFunc(func(ctx context.Context) ([]Endpoint, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}),
			StaticProvider{&DNSEndpoint{Addr: "192.0.2.1:53"}},
		}
		m.EndpointTester = func(Endpoint) Tester {
			t.Error("probed a fallback after the discovery deadline")
			return func(context.Context, string) error { return nil }
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := m.Test(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Test() = %v, want deadline exceeded", err)
		}
		if m.activeEndpoint.Load().Endpoint != active {
			t.Error("expired discovery replaced the active encrypted endpoint")
		}
	})
}

func TestManager_CancelledSuccessfulProbeKeepsActiveEndpoint(t *testing.T) {
	active := &DOHEndpoint{Hostname: "primary", transport: &errTransport{}}
	m := Manager{Providers: []Provider{StaticProvider{active}}}
	if err := m.Test(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m.Providers = []Provider{StaticProvider{&DNSEndpoint{Addr: "192.0.2.1:53"}}}
	m.EndpointTester = func(Endpoint) Tester {
		return func(context.Context, string) error {
			cancel()
			return nil
		}
	}
	if err := m.Test(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Test() = %v, want cancellation", err)
	}
	if m.activeEndpoint.Load().Endpoint != active {
		t.Error("cancelled probe replaced the active encrypted endpoint")
	}
}

func TestManager_ProbesRetainedEndpoint(t *testing.T) {
	for _, custom := range []bool{false, true} {
		name := "default tester"
		if custom {
			name = "custom tester"
		}
		t.Run(name, func(t *testing.T) {
			for _, failed := range []bool{false, true} {
				name := "healthy"
				if failed {
					name = "failed"
				}
				t.Run(name, func(t *testing.T) {
					activeRT := &errTransport{}
					active := &DOHEndpoint{Hostname: "primary", transport: activeRT}
					freshProbes := 0
					fresh := &DOHEndpoint{Hostname: "primary", transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
						freshProbes++
						return (&errTransport{}).RoundTrip(req)
					})}
					fallback := &DOHEndpoint{Hostname: "fallback", transport: &errTransport{}}
					var reported Endpoint
					changes := 0
					m := &Manager{
						Providers: []Provider{StaticProvider{active}},
						OnError:   func(e Endpoint, _ error) { reported = e },
						OnChange:  func(Endpoint) { changes++ },
					}
					if custom {
						m.EndpointTester = func(e Endpoint) Tester {
							if e == fresh {
								t.Error("custom tester received the fresh endpoint")
							}
							return endpointTester(e)
						}
					}
					if err := m.Test(context.Background()); err != nil {
						t.Fatal(err)
					}
					if failed {
						activeRT.errs = []error{errors.New("active transport failed")}
					}
					m.Providers = []Provider{StaticProvider{fresh, fallback}}
					if err := m.Test(context.Background()); err != nil {
						t.Fatal(err)
					}
					if freshProbes != 0 {
						t.Errorf("fresh transport was probed %d times instead of the retained transport", freshProbes)
					}
					want, wantChanges := active, 1
					if failed {
						want, wantChanges = fallback, 2
						if reported != active {
							t.Errorf("reported endpoint = %p, want retained endpoint %p", reported, active)
						}
					} else if reported != nil {
						t.Errorf("unexpected failed endpoint: %v", reported)
					}
					if got := m.activeEndpoint.Load().Endpoint; got != want {
						t.Errorf("active endpoint = %p, want %p", got, want)
					}
					if changes != wantChanges {
						t.Errorf("OnChange calls = %d, want %d", changes, wantChanges)
					}
				})
			}
		})
	}
}

type closeTrackingTransport struct {
	http.RoundTripper
	closes int
}

func (t *closeTrackingTransport) CloseIdleConnections() { t.closes++ }

func TestManager_ClosesFailedProbeTransport(t *testing.T) {
	failedRT := &closeTrackingTransport{RoundTripper: &errTransport{errs: []error{errors.New("probe failed")}}}
	healthyRT := &closeTrackingTransport{RoundTripper: &errTransport{}}
	failed := &DOHEndpoint{Hostname: "failed", transport: failedRT}
	healthy := &DOHEndpoint{Hostname: "healthy", transport: healthyRT}
	m := &Manager{Providers: []Provider{StaticProvider{failed, healthy}}}
	if err := m.Test(context.Background()); err != nil {
		t.Fatal(err)
	}
	if failedRT.closes != 1 {
		t.Errorf("failed probe idle cleanup calls = %d, want 1", failedRT.closes)
	}
	if healthyRT.closes != 0 {
		t.Errorf("healthy transport was closed %d times", healthyRT.closes)
	}
	if m.activeEndpoint.Load().Endpoint != healthy {
		t.Error("healthy endpoint was not selected")
	}
}
