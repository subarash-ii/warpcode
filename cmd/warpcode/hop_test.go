package main

import (
	"bytes"
	"context"
	"errors"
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

func TestHopCommandSendsSignalToPID(t *testing.T) {
	dir := setRuntimeDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "warpcode.pid"), []byte("4321\n"), 0o600))

	var gotPID int
	cmd := newHopCmd(func(pid int) error {
		gotPID = pid
		return nil
	})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{})

	require.NoError(t, cmd.Execute())
	require.Equal(t, 4321, gotPID)
	require.Contains(t, out.String(), "4321")
}

func TestHopCommandMissingPIDFileFails(t *testing.T) {
	setRuntimeDir(t)

	called := false
	cmd := newHopCmd(func(int) error {
		called = true
		return nil
	})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{})

	err := cmd.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "not running")
	require.False(t, called)
}

func TestHopCommandReportsSignalError(t *testing.T) {
	dir := setRuntimeDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "warpcode.pid"), []byte("99\n"), 0o600))

	signalErr := errors.New("signal denied")
	cmd := newHopCmd(func(int) error {
		return signalErr
	})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{})

	err := cmd.Execute()
	require.ErrorIs(t, err, signalErr)
	require.Contains(t, err.Error(), "99")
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
