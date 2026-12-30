package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newTestController(t *testing.T, manager warp.Manager) rotator.Controller {
	t.Helper()
	ctrl, err := rotator.New(rotator.Options{
		Manager:    manager,
		MaxPerHour: 10,
		Backoff:    []time.Duration{time.Millisecond},
	})
	require.NoError(t, err)
	return ctrl
}

func TestHandleHopDrainsCurrentTunnel(t *testing.T) {
	fake := newFakeWarpManager()
	fake.setCurrent(warp.TunnelInfo{ID: "raw#0", IP: "1.2.3.4", Healthy: true})
	fake.drainFn = func(_ context.Context, _ string) error {
		fake.setCurrent(warp.TunnelInfo{ID: "raw#1", IP: "5.6.7.8", Healthy: true})
		return nil
	}

	handleHop(context.Background(), newTestController(t, fake), fake, discardLogger())

	require.Equal(t, []string{"raw#0"}, fake.drained())
}

func TestHandleHopWithoutActiveTunnelSkipsDrain(t *testing.T) {
	fake := newFakeWarpManager()

	handleHop(context.Background(), newTestController(t, fake), fake, discardLogger())

	require.Empty(t, fake.drained())
}

func TestRunHopSignalLoopDrainsOnSignalAndStopsOnCancel(t *testing.T) {
	fake := newFakeWarpManager()
	fake.setCurrent(warp.TunnelInfo{ID: "raw#0", Healthy: true})

	signals := make(chan os.Signal, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runHopSignalLoop(ctx, signals, newTestController(t, fake), fake, discardLogger())
	}()

	signals <- os.Interrupt
	require.Eventually(t, func() bool {
		return len(fake.drained()) == 1
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, "raw#0", fake.drained()[0])

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("hop signal loop did not stop after context cancellation")
	}
}

func startControlTestDaemon(t *testing.T, minInterval time.Duration, maxPerHour int) (*config.Config, string, *fakeWarpManager, func()) {
	t.Helper()
	setRuntimeDir(t)
	addr := freeAddr(t)
	logPath := filepath.Join(t.TempDir(), "opencode.log")
	require.NoError(t, os.WriteFile(logPath, nil, 0o600))
	dbPath := filepath.Join(t.TempDir(), "missing.db")
	socketPath := testControlSocketPath(t)

	cfgPath := writeConfig(t, fmt.Sprintf(
		"[proxy]\nlisten_addr = %q\ndrain_timeout = \"2s\"\n[opencode]\nlog_path = %q\ndb_path = %q\n[control]\nsocket_path = %q\n[warp]\nverify_egress = false\n[rotator]\nmin_interval = %q\nmax_per_hour = %d\n",
		addr, filepath.ToSlash(logPath), filepath.ToSlash(dbPath), socketPath, minInterval.String(), maxPerHour,
	))
	cfg, err := config.Load(config.Flags{ConfigPath: cfgPath})
	require.NoError(t, err)

	fake := newFakeWarpManager()
	fake.setCurrent(warp.TunnelInfo{ID: "raw#0", IP: "203.0.113.10", Healthy: true})
	var drains atomic.Int32
	fake.drainFn = func(_ context.Context, _ string) error {
		n := drains.Add(1)
		fake.setCurrent(warp.TunnelInfo{
			ID:      fmt.Sprintf("raw#%d", n),
			IP:      fmt.Sprintf("203.0.113.%d", 10+n),
			Healthy: true,
		})
		return nil
	}

	signals := make(chan os.Signal, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runDaemonWithSignals(ctx, cfg, proxy.Options{}, discardLogger(), func(*config.Config) (tunnelManager, error) {
			return fake, nil
		}, func() (<-chan os.Signal, func()) {
			return signals, func() {}
		})
	}()

	client := control.NewClient(socketPath)
	require.Eventually(t, func() bool {
		_, err := client.Status(context.Background())
		return err == nil
	}, 5*time.Second, 20*time.Millisecond, "daemon control socket did not start")

	stop := func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("daemon did not stop after context cancellation")
		}
	}
	return cfg, cfgPath, fake, stop
}

func runCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := newRootCmd("test")
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(args)
	err := root.ExecuteContext(context.Background())
	return out.String(), err
}

func TestHopAndStatusOverControlSocketRespectCooldownAndDaemonState(t *testing.T) {
	_, cfgPath, fake, stop := startControlTestDaemon(t, 10*time.Minute, 6)

	out, err := runCLI(t, "status", "--config", cfgPath)
	require.NoError(t, err)
	var status control.Status
	require.NoError(t, json.Unmarshal([]byte(out), &status), "status output should be JSON: %s", out)
	require.Equal(t, "raw#0", status.TunnelID)
	require.Equal(t, "203.0.113.10", status.IP)
	require.Equal(t, uint64(0), status.RotationsTotal)
	require.Equal(t, rotator.StateIdle, status.State)
	require.True(t, status.WatcherHealthy)

	out, err = runCLI(t, "hop", "--config", cfgPath)
	require.NoError(t, err)
	require.Contains(t, out, "203.0.113.10")
	require.Contains(t, out, "203.0.113.11")
	require.Contains(t, out, "verified=true")
	require.Len(t, fake.drained(), 1)

	out, err = runCLI(t, "status", "--config", cfgPath)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &status))
	require.Equal(t, "raw#1", status.TunnelID)
	require.Equal(t, "203.0.113.11", status.IP)
	require.Equal(t, uint64(1), status.RotationsTotal)
	require.Equal(t, rotator.StateActive, status.State)

	_, err = runCLI(t, "hop", "--config", cfgPath)
	require.Error(t, err)
	require.Equal(t, 3, exitCode(err))
	require.Contains(t, err.Error(), "cooldown")
	require.Contains(t, err.Error(), "retry after")
	require.Len(t, fake.drained(), 1, "cooldown must prevent a second drain")

	stop()

	_, err = runCLI(t, "hop", "--config", cfgPath)
	require.Error(t, err)
	require.Equal(t, 2, exitCode(err))
	require.Contains(t, err.Error(), "not running")

	_, err = runCLI(t, "status", "--config", cfgPath)
	require.Error(t, err)
	require.Equal(t, 2, exitCode(err))
	require.Contains(t, err.Error(), "not running")
}

func TestHopHourlyCapExitsThreeAndPrintsReset(t *testing.T) {
	_, cfgPath, fake, stop := startControlTestDaemon(t, 0, 1)
	defer stop()

	_, err := runCLI(t, "hop", "--config", cfgPath)
	require.NoError(t, err)
	require.Len(t, fake.drained(), 1)

	_, err = runCLI(t, "hop", "--config", cfgPath)
	require.Error(t, err)
	require.Equal(t, 3, exitCode(err))
	require.Contains(t, err.Error(), "hourly cap")
	require.Contains(t, err.Error(), "retry after")
	require.Len(t, fake.drained(), 1, "hourly cap must prevent a second drain")
}

func TestExitCodeMapping(t *testing.T) {
	require.Equal(t, 0, exitCode(nil))
	require.Equal(t, 1, exitCode(errors.New("plain")))
	require.Equal(t, 2, exitCode(&exitError{code: 2, err: errors.New("not running")}))
	require.Equal(t, 3, exitCode(fmt.Errorf("wrapped: %w", &exitError{code: 3, err: errors.New("limited")})))
}

func TestRootRegistersHopCommand(t *testing.T) {
	root := newRootCmd("test")
	cmd, _, err := root.Find([]string{"hop"})
	require.NoError(t, err)
	require.Equal(t, "hop", cmd.Name())
}

func TestRunDaemonDrainsOnHopSignalAndCleansPIDFile(t *testing.T) {
	dir := setRuntimeDir(t)
	addr := freeAddr(t)
	logPath := filepath.Join(t.TempDir(), "opencode.log")
	require.NoError(t, os.WriteFile(logPath, nil, 0o600))

	cfg := config.Defaults()
	cfg.Proxy.ListenAddr = addr
	cfg.Proxy.DrainTimeout = 2 * time.Second
	cfg.Warp.VerifyEgress = false
	cfg.OpenCode.LogPath = logPath
	cfg.OpenCode.DBPath = filepath.Join(t.TempDir(), "missing.db")

	fake := newFakeWarpManager()
	fake.setCurrent(warp.TunnelInfo{ID: "raw#0", IP: "1.2.3.4", Healthy: true})
	fake.drainFn = func(_ context.Context, _ string) error {
		fake.setCurrent(warp.TunnelInfo{ID: "raw#1", IP: "5.6.7.8", Healthy: true})
		return nil
	}

	signals := make(chan os.Signal, 1)
	var stopCalls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runDaemonWithSignals(ctx, &cfg, proxy.Options{}, discardLogger(), func(*config.Config) (tunnelManager, error) {
			return fake, nil
		}, func() (<-chan os.Signal, func()) {
			return signals, func() { stopCalls.Add(1) }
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

	pidPath := filepath.Join(dir, "warpcode.pid")
	var pidData string
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(pidPath)
		if err != nil {
			return false
		}
		pidData = strings.TrimSpace(string(data))
		return pidData != ""
	}, 2*time.Second, 10*time.Millisecond, "pid file was not written")
	require.Equal(t, strconv.Itoa(os.Getpid()), pidData)

	signals <- os.Interrupt
	require.Eventually(t, func() bool {
		return len(fake.drained()) == 1
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, "raw#0", fake.drained()[0])
	require.Equal(t, "raw#1", fake.Current().ID)

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("runDaemon did not stop after context cancellation")
	}
	require.Equal(t, int32(1), stopCalls.Load())
	require.Equal(t, 1, fake.closed())

	_, statErr := os.Stat(pidPath)
	require.True(t, errors.Is(statErr, os.ErrNotExist), "pid file must be removed on shutdown, stat err: %v", statErr)
}
