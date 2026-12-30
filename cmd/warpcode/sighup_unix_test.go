//go:build !windows

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/subarash-ii/warpcode/internal/config"
	"github.com/subarash-ii/warpcode/internal/control"
	"github.com/subarash-ii/warpcode/internal/proxy"
	"github.com/subarash-ii/warpcode/internal/rotator"
	"github.com/subarash-ii/warpcode/internal/warp"
)

func TestSIGHUPTriggersRotationLikeManualHop(t *testing.T) {
	runtimeDir := t.TempDir()
	socketPath := testControlSocketPath(t)
	logPath := filepath.Join(t.TempDir(), "opencode.log")
	require.NoError(t, os.WriteFile(logPath, nil, 0o600))
	dbPath := filepath.Join(t.TempDir(), "missing.db")
	addr := freeAddr(t)

	cmd := exec.Command(os.Args[0], "-test.run=^TestSIGHUPHelperProcess$", "-test.v")
	cmd.Env = append(os.Environ(),
		"WARPCODE_SIGHUP_HELPER=1",
		"XDG_RUNTIME_DIR="+runtimeDir,
		"WARPCODE_HELPER_ADDR="+addr,
		"WARPCODE_HELPER_LOG="+logPath,
		"WARPCODE_HELPER_DB="+dbPath,
		"WARPCODE_HELPER_SOCKET="+socketPath,
	)
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	require.NoError(t, cmd.Start())

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})

	client := control.NewClient(socketPath)
	require.Eventually(t, func() bool {
		_, err := client.Status(context.Background())
		return err == nil
	}, 10*time.Second, 20*time.Millisecond, "helper daemon did not start control API; output:\n%s", func() string {
		return output.String()
	})

	pidData, err := os.ReadFile(filepath.Join(runtimeDir, pidFileName))
	require.NoError(t, err, "helper daemon did not write pid file; output:\n%s", output.String())
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidData)))
	require.NoError(t, err)
	require.NotZero(t, pid)

	require.NoError(t, syscall.Kill(pid, syscall.SIGHUP), "kill -HUP failed; output:\n%s", output.String())

	var status control.Status
	require.Eventually(t, func() bool {
		got, err := client.Status(context.Background())
		if err != nil {
			return false
		}
		status = got
		return got.RotationsTotal == 1 && got.State == rotator.StateActive && got.TunnelID == "raw#1"
	}, 10*time.Second, 20*time.Millisecond, "SIGHUP did not trigger a manual rotation; last status: %+v; output:\n%s", status, func() string {
		return output.String()
	})
	require.Equal(t, "203.0.113.20", status.IP)
}

func TestSIGHUPHelperProcess(t *testing.T) {
	if os.Getenv("WARPCODE_SIGHUP_HELPER") != "1" {
		t.Skip("helper process for TestSIGHUPTriggersRotationLikeManualHop")
	}

	cfg := config.Defaults()
	cfg.Proxy.ListenAddr = os.Getenv("WARPCODE_HELPER_ADDR")
	cfg.Proxy.DrainTimeout = 2 * time.Second
	cfg.Warp.VerifyEgress = false
	cfg.OpenCode.LogPath = os.Getenv("WARPCODE_HELPER_LOG")
	cfg.OpenCode.DBPath = os.Getenv("WARPCODE_HELPER_DB")
	cfg.Control.SocketPath = os.Getenv("WARPCODE_HELPER_SOCKET")
	cfg.Rotator.MinInterval = 0
	cfg.Rotator.MaxPerHour = 10
	cfg.Rotator.Backoff = []time.Duration{10 * time.Millisecond}

	fake := newFakeWarpManager()
	fake.setCurrent(warp.TunnelInfo{ID: "raw#0", IP: "203.0.113.10", Healthy: true})
	fake.drainFn = func(_ context.Context, _ string) error {
		fake.setCurrent(warp.TunnelInfo{ID: "raw#1", IP: "203.0.113.20", Healthy: true})
		return nil
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()

	// nil hop signal source uses the real newHopSignalChannel, which must
	// install a SIGHUP handler before the pid file is published.
	err := runDaemonWithSignals(ctx, &cfg, proxy.Options{}, discardLogger(), func(*config.Config) (tunnelManager, error) {
		return fake, nil
	}, nil)
	if err != nil {
		t.Fatalf("daemon failed: %v", err)
	}
}
