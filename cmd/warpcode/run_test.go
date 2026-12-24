package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/subarash-ii/warpcode/internal/config"
	"github.com/subarash-ii/warpcode/internal/proxy"
	"github.com/subarash-ii/warpcode/internal/warp"
)

type fakeWarpManager struct {
	mu         sync.Mutex
	dialCalls  []string
	closeCalls int
	closeErr   error
	dialFn     func(ctx context.Context, network, addr string) (net.Conn, error)

	current    warp.TunnelInfo
	drainCalls []string
	drainErr   error
	drainFn    func(ctx context.Context, id string) error
}

func newFakeWarpManager() *fakeWarpManager {
	return &fakeWarpManager{}
}

func (f *fakeWarpManager) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	f.mu.Lock()
	f.dialCalls = append(f.dialCalls, network+" "+addr)
	fn := f.dialFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, network, addr)
	}
	return (&net.Dialer{}).DialContext(ctx, network, addr)
}

func (f *fakeWarpManager) Current() warp.TunnelInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.current
}

func (f *fakeWarpManager) setCurrent(info warp.TunnelInfo) {
	f.mu.Lock()
	f.current = info
	f.mu.Unlock()
}

func (f *fakeWarpManager) Drain(ctx context.Context, id string) error {
	f.mu.Lock()
	f.drainCalls = append(f.drainCalls, id)
	fn := f.drainFn
	err := f.drainErr
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, id)
	}
	return err
}

func (f *fakeWarpManager) drained() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.drainCalls))
	copy(out, f.drainCalls)
	return out
}

func (f *fakeWarpManager) Health(context.Context) error {
	return nil
}

func (f *fakeWarpManager) Close() error {
	f.mu.Lock()
	f.closeCalls++
	err := f.closeErr
	f.mu.Unlock()
	return err
}

func (f *fakeWarpManager) dialed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.dialCalls))
	copy(out, f.dialCalls)
	return out
}

func (f *fakeWarpManager) closed() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closeCalls
}

func TestRunCommandRoutesProxyThroughManagerAndClosesIt(t *testing.T) {
	setRuntimeDir(t)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "through-manager")
	}))
	t.Cleanup(upstream.Close)

	fake := newFakeWarpManager()
	addr := freeAddr(t)
	cfgPath := writeConfig(t, "[proxy]\nlisten_addr = \""+addr+"\"\ndrain_timeout = \"2s\"\n")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	root := newRootCmdWithManager("test", func(*config.Config) (tunnelManager, error) {
		return fake, nil
	})
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"run", "--config", cfgPath, "--log-level", "error"})

	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()

	require.Eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}, 5*time.Second, 20*time.Millisecond, "proxy did not start listening")

	transport := upstream.Client().Transport.(*http.Transport).Clone()
	proxyURL, err := url.Parse("http://" + addr)
	require.NoError(t, err)
	transport.Proxy = http.ProxyURL(proxyURL)
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport}

	resp, err := client.Get(upstream.URL)
	require.NoError(t, err)
	body, readErr := io.ReadAll(resp.Body)
	require.NoError(t, readErr)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "through-manager", string(body))

	upstreamURL, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	require.Contains(t, fake.dialed(), "tcp "+upstreamURL.Host)

	transport.CloseIdleConnections()
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("run command did not stop after context cancellation")
	}
	require.Equal(t, 1, fake.closed())
}

func TestRunDaemonManagerFactoryErrorAbortsBeforeListen(t *testing.T) {
	addr := freeAddr(t)
	cfg := config.Defaults()
	cfg.Proxy.ListenAddr = addr

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	factoryErr := errors.New("manager factory failed")
	err := runDaemon(context.Background(), &cfg, proxy.Options{}, logger, func(*config.Config) (tunnelManager, error) {
		return nil, factoryErr
	})
	require.ErrorIs(t, err, factoryErr)

	ln, listenErr := net.Listen("tcp", addr)
	require.NoError(t, listenErr, "proxy listener must not be opened when manager creation fails")
	require.NoError(t, ln.Close())
}

func TestRunDaemonClosesManagerOnListenError(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = occupied.Close() })

	cfg := config.Defaults()
	cfg.Proxy.ListenAddr = occupied.Addr().String()
	cfg.Proxy.DrainTimeout = time.Second

	fake := newFakeWarpManager()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	err = runDaemon(context.Background(), &cfg, proxy.Options{}, logger, func(*config.Config) (tunnelManager, error) {
		return fake, nil
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "listen")
	require.Equal(t, 1, fake.closed())
}

func TestNewWarpManagerRejectsUnsupportedImpl(t *testing.T) {
	cfg := config.Defaults()
	cfg.Warp.Impl = "cloudflare-warp"

	manager, err := newWarpManager(&cfg)
	require.Error(t, err)
	require.Nil(t, manager)
	require.Contains(t, err.Error(), "cloudflare-warp")
}
