package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/subarash-ii/warpcode/internal/config"
	"github.com/subarash-ii/warpcode/internal/control"
	"github.com/subarash-ii/warpcode/internal/proxy"
	"github.com/subarash-ii/warpcode/internal/rotator"
	"github.com/subarash-ii/warpcode/internal/warp"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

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
	logPath := filepath.Join(t.TempDir(), "opencode.log")
	require.NoError(t, os.WriteFile(logPath, nil, 0o600))
	dbPath := filepath.Join(t.TempDir(), "missing.db")
	cfgPath := writeConfig(t, "[proxy]\nlisten_addr = \""+addr+"\"\ndrain_timeout = \"2s\"\n[opencode]\nlog_path = \""+filepath.ToSlash(logPath)+"\"\ndb_path = \""+filepath.ToSlash(dbPath)+"\"\n")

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

	logPath := filepath.Join(t.TempDir(), "opencode.log")
	require.NoError(t, os.WriteFile(logPath, nil, 0o600))

	cfg := config.Defaults()
	cfg.Proxy.ListenAddr = occupied.Addr().String()
	cfg.Proxy.DrainTimeout = time.Second
	cfg.OpenCode.LogPath = logPath
	cfg.OpenCode.DBPath = filepath.Join(t.TempDir(), "missing.db")

	fake := newFakeWarpManager()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	err = runDaemon(context.Background(), &cfg, proxy.Options{}, logger, func(*config.Config) (tunnelManager, error) {
		return fake, nil
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "listen")
	require.Equal(t, 1, fake.closed())
}

func TestWatcherSignalTriggersVerifiedRotationAndManualHopRetries(t *testing.T) {
	setRuntimeDir(t)
	addr := freeAddr(t)
	logPath := filepath.Join(t.TempDir(), "opencode.log")
	require.NoError(t, os.WriteFile(logPath, nil, 0o600))

	fake := newFakeWarpManager()
	fake.setCurrent(warp.TunnelInfo{ID: "raw#0", IP: "2a09:bac5:592c:52d::84:85", Healthy: true})
	var drains atomic.Int32
	fake.drainFn = func(_ context.Context, _ string) error {
		switch drains.Add(1) {
		case 1:
			fake.setCurrent(warp.TunnelInfo{ID: "raw#1", IP: "2a09:bac1:7500:28::84:a1", Healthy: true})
		case 2:
			// Manual hop first reuses the same identity to exercise retry.
			fake.setCurrent(warp.TunnelInfo{ID: "raw#2", IP: "2a09:bac1:7500:28::84:a1", Healthy: true})
		default:
			fake.setCurrent(warp.TunnelInfo{ID: "raw#3", IP: "2a09:bac9:1111:2222::1", Healthy: true})
		}
		return nil
	}

	trace := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ip="+fake.Current().IP+"\nwarp=on\n")
	}))
	t.Cleanup(trace.Close)

	cfg := config.Defaults()
	cfg.Proxy.ListenAddr = addr
	cfg.Proxy.DrainTimeout = 2 * time.Second
	cfg.Warp.VerifyEgress = true
	cfg.Warp.VerifyURL = trace.URL
	cfg.Rotator.MinInterval = 0
	cfg.Rotator.MaxPerHour = 10
	cfg.Rotator.Backoff = []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond}
	cfg.OpenCode.LogPath = logPath
	cfg.OpenCode.DBPath = filepath.Join(t.TempDir(), "missing.db")

	var logs lockedBuffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(logs.String())
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() {
		done <- runDaemonWithSignals(ctx, &cfg, proxy.Options{}, logger, func(*config.Config) (tunnelManager, error) {
			return fake, nil
		}, func() (<-chan os.Signal, func()) {
			return signals, func() {}
		})
	}()

	require.Eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}, 5*time.Second, 20*time.Millisecond, "proxy did not start listening")

	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString("FreeUsageLimitError\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	require.Eventually(t, func() bool {
		return len(fake.drained()) == 1 && fake.Current().ID == "raw#1"
	}, 5*time.Second, 20*time.Millisecond, "watcher quota signal did not trigger rotation")
	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), `"reason":"log_match"`) &&
			strings.Contains(logs.String(), `"event":"rotation"`) &&
			strings.Contains(logs.String(), `"verified":true`)
	}, 2*time.Second, 20*time.Millisecond, "expected verified rotation log for watcher signal")
	require.Contains(t, logs.String(), "2a09:bac5:592c:52d::/64")
	require.Contains(t, logs.String(), "2a09:bac1:7500:28::/64")

	signals <- os.Interrupt
	require.Eventually(t, func() bool {
		return len(fake.drained()) == 3 && fake.Current().ID == "raw#3"
	}, 5*time.Second, 20*time.Millisecond, "manual hop did not retry until verified")
	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), `"reason":"manual"`) &&
			strings.Contains(logs.String(), "2a09:bac9:1111:2222::/64")
	}, 2*time.Second, 20*time.Millisecond, "expected verified manual rotation log")

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("runDaemon did not stop after context cancellation")
	}
}

func TestRunDaemonFailsWhenWatcherHasNoUsableSource(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = occupied.Close() })

	cfg := config.Defaults()
	cfg.Proxy.ListenAddr = occupied.Addr().String()
	cfg.OpenCode.LogPath = filepath.Join(t.TempDir(), "missing.log")
	cfg.OpenCode.DBPath = filepath.Join(t.TempDir(), "missing.db")

	fake := newFakeWarpManager()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	err = runDaemon(context.Background(), &cfg, proxy.Options{}, logger, func(*config.Config) (tunnelManager, error) {
		return fake, nil
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "watcher")
	require.Equal(t, 1, fake.closed())
}

func TestRunDaemonRegistersHopSignalsBeforePublishingPIDFile(t *testing.T) {
	runtimeDir := setRuntimeDir(t)
	addr := freeAddr(t)
	logPath := filepath.Join(t.TempDir(), "opencode.log")
	require.NoError(t, os.WriteFile(logPath, nil, 0o600))

	cfg := config.Defaults()
	cfg.Proxy.ListenAddr = addr
	cfg.Proxy.DrainTimeout = 2 * time.Second
	cfg.OpenCode.LogPath = logPath
	cfg.OpenCode.DBPath = filepath.Join(t.TempDir(), "missing.db")
	cfg.Control.SocketPath = testControlSocketPath(t)
	cfg.Rotator.MinInterval = 0

	fake := newFakeWarpManager()
	fake.setCurrent(warp.TunnelInfo{ID: "raw#0", IP: "203.0.113.10", Healthy: true})

	pidPath := filepath.Join(runtimeDir, pidFileName)
	var pidExistedAtRegistration atomic.Bool
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runDaemonWithSignals(ctx, &cfg, proxy.Options{}, discardLogger(), func(*config.Config) (tunnelManager, error) {
			return fake, nil
		}, func() (<-chan os.Signal, func()) {
			_, err := os.Stat(pidPath)
			pidExistedAtRegistration.Store(err == nil)
			return make(chan os.Signal, 1), func() {}
		})
	}()

	require.Eventually(t, func() bool {
		_, err := os.Stat(pidPath)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "pid file was not published")
	require.False(t, pidExistedAtRegistration.Load(), "hop signal handler must be registered before the pid file exposes the daemon pid; otherwise an early kill -HUP terminates the daemon")

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("runDaemon did not stop after context cancellation")
	}
}

func TestRunDaemonServesControlStatusAndHop(t *testing.T) {
	setRuntimeDir(t)
	addr := freeAddr(t)
	logPath := filepath.Join(t.TempDir(), "opencode.log")
	require.NoError(t, os.WriteFile(logPath, nil, 0o600))
	socketPath := testControlSocketPath(t)

	cfg := config.Defaults()
	cfg.Proxy.ListenAddr = addr
	cfg.Proxy.DrainTimeout = 2 * time.Second
	cfg.Warp.VerifyEgress = false
	cfg.OpenCode.LogPath = logPath
	cfg.Control.SocketPath = socketPath
	cfg.Rotator.MinInterval = 0

	fake := newFakeWarpManager()
	fake.setCurrent(warp.TunnelInfo{ID: "raw#0", IP: "203.0.113.10", Healthy: true})
	fake.drainFn = func(_ context.Context, _ string) error {
		fake.setCurrent(warp.TunnelInfo{ID: "raw#1", IP: "203.0.113.20", Healthy: true})
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() {
		done <- runDaemonWithSignals(ctx, &cfg, proxy.Options{}, discardLogger(), func(*config.Config) (tunnelManager, error) {
			return fake, nil
		}, func() (<-chan os.Signal, func()) {
			return signals, func() {}
		})
	}()

	require.Eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}, 5*time.Second, 20*time.Millisecond, "proxy did not start listening")

	client := control.NewClient(socketPath)
	var status control.Status
	require.Eventually(t, func() bool {
		var err error
		status, err = client.Status(context.Background())
		return err == nil
	}, 3*time.Second, 20*time.Millisecond, "control server did not start")
	require.Equal(t, "raw#0", status.TunnelID)
	require.Equal(t, "203.0.113.10", status.IP)
	require.True(t, status.WatcherHealthy)
	require.Equal(t, uint64(0), status.RotationsTotal)
	require.Equal(t, rotator.StateIdle, status.State)

	resp, err := client.Hop(context.Background())
	require.NoError(t, err)
	require.True(t, resp.OK)
	require.True(t, resp.Result.Verified)
	require.Equal(t, "raw#0", resp.Result.OldTunnelID)
	require.Equal(t, "raw#1", resp.Result.NewTunnelID)

	status, err = client.Status(context.Background())
	require.NoError(t, err)
	require.Equal(t, uint64(1), status.RotationsTotal)
	require.Equal(t, rotator.StateActive, status.State)
	require.Equal(t, "raw#1", status.TunnelID)

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("runDaemon did not stop after context cancellation")
	}

	_, err = client.Status(context.Background())
	require.ErrorIs(t, err, control.ErrNotRunning)
}

func TestNewWarpManagerRejectsUnsupportedImpl(t *testing.T) {
	cfg := config.Defaults()
	cfg.Warp.Impl = "cloudflare-warp"

	manager, err := newWarpManager(&cfg)
	require.Error(t, err)
	require.Nil(t, manager)
	require.Contains(t, err.Error(), "cloudflare-warp")
}
