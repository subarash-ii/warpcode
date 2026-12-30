package warp

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"
	"time"

	warppool "github.com/mzzsfy/warp-pool"
	"github.com/stretchr/testify/require"
)

type setStatusCall struct {
	id     string
	status tunnelStatus
}

type fakeBackend struct {
	mu        sync.Mutex
	instances []backendInstance
	dialFn    func(ctx context.Context, network, addr string) (net.Conn, error)
	dialCalls []string

	setStatusErr  error
	setStatusErrs int
	onSetStatus   func(id string, status tunnelStatus)
	setStatusCh   chan setStatusCall
	closeCalls    int
}

func newFakeBackend(instances ...backendInstance) *fakeBackend {
	return &fakeBackend{
		instances:   instances,
		setStatusCh: make(chan setStatusCall, 16),
	}
}

func (f *fakeBackend) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	f.mu.Lock()
	f.dialCalls = append(f.dialCalls, network+" "+addr)
	fn := f.dialFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, network, addr)
	}
	return nil, errors.New("dial not configured")
}

func (f *fakeBackend) Instances() []backendInstance {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]backendInstance, len(f.instances))
	copy(out, f.instances)
	return out
}

func (f *fakeBackend) SetStatus(id string, status tunnelStatus) error {
	f.mu.Lock()
	f.setStatusErrs++
	err := f.setStatusErr
	hook := f.onSetStatus
	f.mu.Unlock()
	if hook != nil {
		hook(id, status)
	}
	select {
	case f.setStatusCh <- setStatusCall{id: id, status: status}:
	default:
	}
	return err
}

func (f *fakeBackend) Close() error {
	f.mu.Lock()
	f.closeCalls++
	f.mu.Unlock()
	return nil
}

func (f *fakeBackend) setInstance(inst backendInstance) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.instances {
		if f.instances[i].ID == inst.ID {
			f.instances[i] = inst
			return
		}
	}
	f.instances = append(f.instances, inst)
}

func (f *fakeBackend) setStatusCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.setStatusErrs
}

func newTestPool(backend backend, verifyURL string) *Pool {
	return newPoolWithBackend(backend, verifyURL, 5*time.Millisecond, 5*time.Second)
}

func TestCurrentStableBeforeRotation(t *testing.T) {
	backend := newFakeBackend(backendInstance{ID: "0", Status: statusNormal, IP: "203.0.113.10"})
	p := newTestPool(backend, "")

	first := p.Current()
	require.NotEmpty(t, first.ID)
	require.Equal(t, "203.0.113.10", first.IP)
	require.True(t, first.Healthy)
	require.False(t, first.Since.IsZero())

	second := p.Current()
	require.Equal(t, first.ID, second.ID)
	require.Equal(t, first.Since, second.Since)
}

func TestCurrentWithoutInstancesReturnsZeroInfo(t *testing.T) {
	p := newTestPool(newFakeBackend(), "")
	info := p.Current()
	require.Empty(t, info.ID)
	require.False(t, info.Healthy)
}

func TestDrainReturnsNewIDAfterFreshTunnel(t *testing.T) {
	backend := newFakeBackend(backendInstance{ID: "0", Status: statusNormal, IP: "203.0.113.10"})
	p := newTestPool(backend, "")
	old := p.Current()

	backend.mu.Lock()
	backend.onSetStatus = func(id string, status tunnelStatus) {
		backend.mu.Lock()
		for i := range backend.instances {
			if backend.instances[i].ID == id {
				backend.instances[i].Status = status
			}
		}
		backend.mu.Unlock()
	}
	backend.mu.Unlock()

	done := make(chan error, 1)
	go func() { done <- p.Drain(context.Background(), old.ID) }()

	select {
	case call := <-backend.setStatusCh:
		require.Equal(t, "0", call.id)
		require.Equal(t, statusDraining, call.status)
	case <-time.After(2 * time.Second):
		t.Fatal("SetStatus was not called")
	}

	// Drain cycle completes: the same raw instance becomes Normal again with a new IP.
	backend.setInstance(backendInstance{ID: "0", Status: statusNormal, IP: "198.51.100.20"})

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Drain did not return")
	}

	cur := p.Current()
	require.NotEqual(t, old.ID, cur.ID)
	require.Equal(t, "198.51.100.20", cur.IP)
	require.True(t, cur.Healthy)
}

func TestDrainSucceedsWhenRawIDChanges(t *testing.T) {
	backend := newFakeBackend(backendInstance{ID: "0", Status: statusNormal, IP: "203.0.113.10"})
	p := newTestPool(backend, "")
	old := p.Current()

	done := make(chan error, 1)
	go func() { done <- p.Drain(context.Background(), old.ID) }()

	select {
	case <-backend.setStatusCh:
	case <-time.After(2 * time.Second):
		t.Fatal("SetStatus was not called")
	}

	backend.setInstance(backendInstance{ID: "1", Status: statusNormal, IP: "198.51.100.30"})
	backend.mu.Lock()
	backend.instances = []backendInstance{{ID: "1", Status: statusNormal, IP: "198.51.100.30"}}
	backend.mu.Unlock()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Drain did not return")
	}
	require.NotEqual(t, old.ID, p.Current().ID)
}

func TestDrainWithCanceledContextReturnsError(t *testing.T) {
	backend := newFakeBackend(backendInstance{ID: "0", Status: statusNormal, IP: "203.0.113.10"})
	p := newTestPool(backend, "")
	old := p.Current()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := p.Drain(ctx, old.ID)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, backend.setStatusCalls(), "SetStatus must not be called for an already-canceled context")
}

func TestDrainCanceledWhileWaitingReturnsError(t *testing.T) {
	backend := newFakeBackend(backendInstance{ID: "0", Status: statusNormal, IP: "203.0.113.10"})
	backend.onSetStatus = func(id string, status tunnelStatus) {
		backend.setInstance(backendInstance{ID: id, Status: status})
	}
	p := newTestPool(backend, "")
	old := p.Current()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Drain(ctx, old.ID) }()

	select {
	case <-backend.setStatusCh:
	case <-time.After(2 * time.Second):
		t.Fatal("SetStatus was not called")
	}
	cancel()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("Drain did not return after cancellation")
	}
}

func TestDrainSetStatusErrorIsReturned(t *testing.T) {
	backend := newFakeBackend(backendInstance{ID: "0", Status: statusNormal, IP: "203.0.113.10"})
	backend.setStatusErr = errors.New("boom")
	p := newTestPool(backend, "")
	old := p.Current()

	err := p.Drain(context.Background(), old.ID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "boom")
}

func TestDrainUnknownTunnelReturnsError(t *testing.T) {
	backend := newFakeBackend(backendInstance{ID: "0", Status: statusNormal, IP: "203.0.113.10"})
	p := newTestPool(backend, "")

	err := p.Drain(context.Background(), "no-such-tunnel")
	require.Error(t, err)
	require.Zero(t, backend.setStatusCalls())
}

func TestDialContextDelegatesLiteralTargetToBackend(t *testing.T) {
	backend := newFakeBackend(backendInstance{ID: "0", Status: statusNormal, IP: "203.0.113.10"})
	want := errors.New("dial failed")
	backend.dialFn = func(_ context.Context, network, addr string) (net.Conn, error) {
		require.Equal(t, "tcp", network)
		require.Equal(t, "203.0.113.5:443", addr)
		return nil, want
	}
	p := newTestPool(backend, "")

	_, err := p.DialContext(context.Background(), "tcp", "203.0.113.5:443")
	require.ErrorIs(t, err, want)
}

func TestEgressIPPrefersIPv6AndMasksTo64(t *testing.T) {
	e := warppool.Egress{
		V4: netip.MustParseAddr("104.28.201.202"),
		V6: netip.MustParseAddr("2a09:bac5:592c:52d::84:85"),
	}
	require.Equal(t, "2a09:bac5:592c:52d::/64", egressIP(e))
}

func TestEgressIPFallsBackToIPv4(t *testing.T) {
	e := warppool.Egress{V4: netip.MustParseAddr("104.28.201.202")}
	require.Equal(t, "104.28.201.202", egressIP(e))
}

func TestCurrentNormalizesIPv6Identity(t *testing.T) {
	backend := newFakeBackend(backendInstance{
		ID:     "0",
		Status: statusNormal,
		IP:     "2a09:bac5:592c:52d::84:85",
	})
	p := newTestPool(backend, "")

	require.Equal(t, "2a09:bac5:592c:52d::/64", p.Current().IP)
}

func TestCurrentKeepsFullIPv4Identity(t *testing.T) {
	backend := newFakeBackend(backendInstance{
		ID:     "0",
		Status: statusNormal,
		IP:     "104.28.201.202",
	})
	p := newTestPool(backend, "")

	require.Equal(t, "104.28.201.202", p.Current().IP)
}

func TestHealthUsesPoolDialer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)

	var dialer net.Dialer
	backend := newFakeBackend(backendInstance{ID: "0", Status: statusNormal, IP: "203.0.113.10"})
	backend.dialFn = dialer.DialContext
	p := newTestPool(backend, srv.URL)

	require.NoError(t, p.Health(context.Background()))

	backend.mu.Lock()
	require.NotEmpty(t, backend.dialCalls)
	backend.mu.Unlock()
}

func TestHealthReturnsErrorOnBadStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)

	var dialer net.Dialer
	backend := newFakeBackend(backendInstance{ID: "0", Status: statusNormal, IP: "203.0.113.10"})
	backend.dialFn = dialer.DialContext
	p := newTestPool(backend, srv.URL)

	err := p.Health(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "502")
}

func TestHealthReturnsDialError(t *testing.T) {
	backend := newFakeBackend(backendInstance{ID: "0", Status: statusNormal, IP: "203.0.113.10"})
	backend.dialFn = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("network down")
	}
	p := newTestPool(backend, "http://example.invalid/cdn-cgi/trace")

	err := p.Health(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "network down")
}

func TestCloseDelegatesToBackend(t *testing.T) {
	backend := newFakeBackend()
	p := newTestPool(backend, "")
	require.NoError(t, p.Close())
	backend.mu.Lock()
	require.Equal(t, 1, backend.closeCalls)
	backend.mu.Unlock()
}

func TestNewPoolRejectsInvalidPoolSize(t *testing.T) {
	p, err := NewPool(Options{PoolSize: 0, StateDir: t.TempDir()})
	require.Error(t, err)
	require.Nil(t, p)
}

func TestWarpPoolOptionsRotateEndpoints(t *testing.T) {
	opts := warpPoolOptions(Options{
		PoolSize:   1,
		StateDir:   t.TempDir(),
		ListenBase: "127.0.0.1:51367",
	})
	require.Equal(t, []string{"162.159.198.1:500", "162.159.198.2:500"}, opts.Endpoints)
}
