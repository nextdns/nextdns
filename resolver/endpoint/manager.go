package endpoint

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var TestDomain = "probe-test.dns.nextdns.io."

// ErrUpstreamBusy indicates local admission rejection before an endpoint
// request was made. It must not affect endpoint health accounting.
var ErrUpstreamBusy = errors.New("too many inflight upstream requests")

const (
	// DefaultErrorThreshold defines the default value for Manager ErrorThreshold.
	DefaultErrorThreshold = 10

	// DefaultMinTestInterval defines the default value for Manager MinTestInterval.
	DefaultMinTestInterval = 2 * time.Hour

	// minTestIntervalFailed define the test interval to use when all endpoints
	// are failed.
	minTestIntervalFailed = 10 * time.Second

	// DefaultBackgroundTestTimeout bounds async tests launched by activeEnpoint.
	DefaultBackgroundTestTimeout = 30 * time.Second
)

var endpointProbeTimeout = 5 * time.Second

type Manager struct {
	// Providers is a list of Endpoint providers listed in order of preference.
	// The first working provided is selected on each call to Test or internal
	// test performed on error or opportunistically.
	//
	// Calling Test with an empty Providers list will result in a panic.
	Providers []Provider

	// InitEndpoint defines the endpoint to use before Providers returned a
	// working endpoint.
	InitEndpoint Endpoint

	// ErrorThreshold is the number of consecutive errors with a endpoint
	// requires to trigger a test to fallback on another endpoint. If zero,
	// DefaultErrorThreshold is used.
	ErrorThreshold int

	// MinTestInterval is the minimum interval to keep between two opportunistic
	// tests. Opportunistic tests are scheduled only when a DNS request attempt
	// is performed and the last test happened at list TestMinInterval age.
	MinTestInterval time.Duration

	// BackgroundTestTimeout bounds async tests started from activeEnpoint.test.
	// If zero, DefaultBackgroundTestTimeout is used.
	BackgroundTestTimeout time.Duration

	// GetMinTestInterval returns the MinTestInterval to use for e. If
	// GetMinTestInterval returns 0 or is unset, MinTestInterval is used.
	GetMinTestInterval func(e Endpoint) time.Duration

	// TestEndpoint specifies a custom tester for e. If not defined or nil
	// returned, Test is called on e.
	EndpointTester func(e Endpoint) Tester

	// OnChange is called whenever the active endpoint changes.
	OnChange func(e Endpoint)

	// OnConnect is called whenever an endpoint connects (for connected
	// endpoints).
	OnConnect func(*ConnectInfo)

	// OnError is called each time a test on e failed, forcing Manager to
	// fallback to the next endpoint. If e is nil, the error happened on the
	// Provider.
	OnError func(e Endpoint, err error)

	// OnProviderError is called when a provider returns an error.
	OnProviderError func(p Provider, err error)

	// DebugLog is getting verbose logs if set.
	DebugLog func(msg string)

	// mu serializes endpoint tests (the write side). activeEndpoint is read
	// lock-free (atomic.Load) on the query hot path and only ever written under
	// mu, so mu is a plain Mutex. Do NOT reintroduce an RLock to read
	// activeEndpoint: an RLock acquisition queues behind a test-holding Lock()
	// and would reintroduce the query stall this split exists to prevent.
	mu             sync.Mutex
	activeEndpoint atomic.Pointer[activeEnpoint]

	testNewTransport func(e *DOHEndpoint) http.RoundTripper
	testNow          func() time.Time
}

type Tester func(ctx context.Context, testDomain string) error

// Test forces a test of the endpoints returned by the providers and call
// OnChange with the newly selected endpoint if different.
func (m *Manager) Test(ctx context.Context) error {
	if err := m.lockWithContext(ctx); err != nil {
		return err
	}
	defer m.mu.Unlock()
	return m.testLocked(ctx)
}

func (m *Manager) lockWithContext(ctx context.Context) error {
	if ctx == nil {
		m.mu.Lock()
		return nil
	}
	for {
		if m.mu.TryLock() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func (m *Manager) backgroundTestTimeout() time.Duration {
	if m.BackgroundTestTimeout > 0 {
		return m.BackgroundTestTimeout
	}
	return DefaultBackgroundTestTimeout
}

func (m *Manager) testLocked(ctx context.Context) error {
	if len(m.Providers) == 0 {
		panic("Providers is empty")
	}
	ae, err := m.findBestEndpointLocked(ctx)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Only notify if the new best transport is different from current.
	if prev := m.activeEndpoint.Load(); prev == nil || !prev.Endpoint.Equal(ae.Endpoint) {
		m.activeEndpoint.Store(ae)
		if prev != nil {
			if doh, ok := prev.Endpoint.(*DOHEndpoint); ok {
				doh.closeTransport()
			}
		}
		if m.OnChange != nil {
			m.mu.Unlock()
			m.OnChange(ae.Endpoint)
			m.mu.Lock()
		}
	}
	return nil
}

// findBestEndpoint test endpoints in order and return the first healthy one. If
// no endpoint is healthy, the first available endpoint is returned, regardless
// of its health.
func (m *Manager) findBestEndpointLocked(ctx context.Context) (*activeEnpoint, error) {
	m.debug("Finding best endpoint")
	var firstEndpoint Endpoint
	for i, p := range m.Providers {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		m.debugf("Provider %s", p)
		// Leave time to try later providers if discovery stalls.
		discoveryCtx, cancel := context.WithTimeout(ctx, endpointProbeTimeout)
		endpoints, err := p.GetEndpoints(discoveryCtx)
		cancel()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if err != nil {
			m.debugf("Provider error: %s", err)
			if isErrNetUnreachable(err) {
				// Do not report network unreachable errors, bubble them up.
				return nil, err
			}
			if m.OnProviderError != nil {
				m.OnProviderError(p, err)
			}
			continue
		}
		for j, e := range endpoints {
			ae := m.newActiveEndpointLocked(e)
			// Discovery may return a fresh object equal to the active endpoint.
			// Probe the retained transport that queries will actually use.
			e = ae.Endpoint
			m.debugf("Testing endpoint %s", e)
			var tester func(ctx context.Context, testDomain string) error
			if m.EndpointTester != nil {
				if t := m.EndpointTester(e); t != nil {
					tester = t
				}
			}
			if tester == nil {
				tester = endpointTester(e)
			}
			timeout := endpointProbeTimeout
			if firstEndpoint == nil {
				// Give the preferred endpoint a full probe before shortening
				// later attempts to make room for fallback.
				firstEndpoint = e
			} else if deadline, ok := ctx.Deadline(); ok {
				// Share the remaining time among this provider's untested
				// endpoints and the providers we still need to try.
				laterProviders := len(m.Providers) - i - 1
				remaining := len(endpoints) - j + laterProviders
				timeout = min(timeout, time.Until(deadline)/time.Duration(remaining))
			}
			probeCtx, cancel := context.WithTimeout(ctx, timeout)
			err = tester(probeCtx, TestDomain)
			cancel()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			if err != nil {
				// Do not leave failed probe connections idle in the pool. Busy
				// connections remain protected by their HTTP/2 health checks.
				if doh, ok := e.(*DOHEndpoint); ok {
					doh.closeTransport()
				}
				m.debugf("Endpoint err %s", err)
				if isErrNetUnreachable(err) {
					// Do not report network unreachable errors, bubble them up.
					return nil, err
				}
				if m.OnError != nil {
					m.OnError(e, err)
				}
				continue
			}
			m.debugf("Endpoint selected %s", e)
			return ae, nil
		}
	}
	if firstEndpoint == nil {
		return nil, errors.New("no endpoints returned by providers")
	}
	// Fall back to the first endpoint with a short retest interval.
	m.debugf("Falling back to first endpoint %s", firstEndpoint)
	ae := m.newActiveEndpointLocked(firstEndpoint)
	ae.testInterval = minTestIntervalFailed
	return ae, nil
}

func isErrNetUnreachable(err error) bool {
	for ; err != nil; err = errors.Unwrap(err) {
		if sysErr, ok := err.(*os.SyscallError); ok {
			return sysErr.Err == syscall.ENETUNREACH
		}
	}
	return false
}

func (m *Manager) newActiveEndpointLocked(e Endpoint) (ae *activeEnpoint) {
	if cur := m.activeEndpoint.Load(); cur != nil && cur.Endpoint.Equal(e) {
		return cur
	}

	ae = &activeEnpoint{
		Endpoint: e,
		manager:  m,
		lastTest: time.Now(),
	}
	if m.GetMinTestInterval != nil {
		ae.testInterval = m.GetMinTestInterval(e)
	}
	if ae.testInterval == 0 {
		ae.testInterval = m.MinTestInterval
		if ae.testInterval == 0 {
			ae.testInterval = DefaultMinTestInterval
		}
	}
	if m.testNow != nil {
		ae.lastTest = m.testNow()
	}
	if doh, ok := e.(*DOHEndpoint); ok {
		if m.testNewTransport != nil {
			// Used in unit test to provide fake transport.
			doh.transport = m.testNewTransport(doh)
		}
		doh.setOnConnect(m.OnConnect)
	}
	return ae
}

func (m *Manager) getActiveEndpoint(ctx context.Context) (*activeEnpoint, error) {
	// Fast path: load the current endpoint lock-free. A background test holds
	// m.mu across network I/O (endpoint discovery/testing); taking any lock here
	// would block every query for up to BackgroundTestTimeout (30s). Loading
	// atomically lets queries keep using the current endpoint during a test.
	ae := m.activeEndpoint.Load()
	if ae == nil {
		// First-call bootstrap. Acquire the lock and run the initial test under
		// the caller's context so a hung provider on the very first query cannot
		// block queries forever (the InitEndpoint branch below does no I/O).
		if err := m.lockWithContext(ctx); err != nil {
			return nil, err
		}
		ae = m.activeEndpoint.Load()
		if ae == nil {
			if m.InitEndpoint != nil {
				// InitEndpoint provided, use it but zero the lastTest so an
				// async test is triggered on first query.
				ae = m.newActiveEndpointLocked(m.InitEndpoint)
				ae.lastTest = time.Time{}
			} else {
				// Bootstrap the active endpoint by calling a first test.
				if err := m.testLocked(ctx); err != nil {
					m.mu.Unlock()
					return nil, err
				}
				ae = m.activeEndpoint.Load()
			}
			m.activeEndpoint.Store(ae)
		}
		m.mu.Unlock()
	}
	return ae, nil
}

// Do runs action against the current active endpoint. Reads of the active
// endpoint are lock-free and may briefly return the endpoint from just before an
// in-flight background test swaps in a new one (availability over freshness); the
// async test completes within BackgroundTestTimeout.
func (m *Manager) Do(ctx context.Context, action func(e Endpoint) error) error {
	ae, err := m.getActiveEndpoint(ctx)
	if err != nil {
		return err
	}
	if ae == nil {
		return errors.New("no active endpoint")
	}
	return ae.do(action)
}

func (m *Manager) debug(msg string) {
	if m.DebugLog != nil {
		m.DebugLog(msg)
	}
}

func (m *Manager) debugf(format string, a ...any) {
	if m.DebugLog != nil {
		m.DebugLog(fmt.Sprintf(format, a...))
	}
}

// activeEnpoint handles request successes and errors and perform opportunistic
// and recovery tests.
type activeEnpoint struct {
	Endpoint

	manager *Manager

	mu           sync.RWMutex
	lastTest     time.Time
	testInterval time.Duration
	testing      bool

	consecutiveErrors uint32
}

func (e *activeEnpoint) shouldTest() bool {
	e.mu.RLock()
	if !e.testing && e.testTimeExceededLocked() {
		e.mu.RUnlock()
		e.mu.Lock()
		should := false
		if e.testTimeExceededLocked() {
			should = true
			// Unsure only on thread wins.
			e.resetLastTestLocked()
		}
		e.mu.Unlock()
		return should
	}
	e.mu.RUnlock()
	return false
}

func (e *activeEnpoint) testTimeExceededLocked() bool {
	if e.manager.testNow != nil {
		return e.manager.testNow().Sub(e.lastTest) > e.testInterval
	}
	return time.Since(e.lastTest) > e.testInterval
}

func (e *activeEnpoint) resetLastTestLocked() {
	if e.manager.testNow != nil {
		e.lastTest = e.manager.testNow()
		return
	}
	e.lastTest = time.Now()
}

func (e *activeEnpoint) setTesting(testing, resetTimer bool) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.testing == testing {
		// Already in the target state (test in progress already).
		return false
	}
	e.testing = testing
	if resetTimer {
		e.resetLastTestLocked()
	}
	return true
}

func (e *activeEnpoint) test() {
	if e.setTesting(true, false) {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), e.manager.backgroundTestTimeout())
			defer cancel()
			err := e.manager.Test(ctx)
			reset := err == nil // do not reset test timer if test failed.
			e.setTesting(false, reset)
		}()
	}
}

func (e *activeEnpoint) do(action func(e Endpoint) error) error {
	if e.shouldTest() {
		// Perform an opportunistic test.
		e.test()
	}
	if err := action(e.Endpoint); err != nil {
		if errors.Is(err, ErrUpstreamBusy) {
			return err
		}
		errThreshold := e.manager.ErrorThreshold
		if errThreshold == 0 {
			errThreshold = DefaultErrorThreshold
		}
		if atomic.AddUint32(&e.consecutiveErrors, 1) == uint32(errThreshold) {
			// Perform a recovery test.
			e.test()
		}
		return err
	}
	atomic.StoreUint32(&e.consecutiveErrors, 0)
	return nil
}
