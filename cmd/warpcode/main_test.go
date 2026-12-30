package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/subarash-ii/warpcode/internal/config"
	"github.com/subarash-ii/warpcode/internal/proxy"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

func writeConfig(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
	return path
}

func setRuntimeDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	return dir
}

var controlSocketSeq atomic.Uint64

func testControlSocketPath(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return fmt.Sprintf(`\\.\pipe\warpcode-test-%d-%d`, os.Getpid(), controlSocketSeq.Add(1))
	}
	dir, err := os.MkdirTemp("", "wc")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "c.sock")
}

func TestVersionCommand(t *testing.T) {
	root := newRootCmd("1.2.3-test")
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"version"})

	require.NoError(t, root.ExecuteContext(context.Background()))
	require.Equal(t, "warpcode version 1.2.3-test\n", out.String())
}

func TestRunRejectsMissingConfig(t *testing.T) {
	root := newRootCmd("test")
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"run", "--config", filepath.Join(t.TempDir(), "missing.toml")})

	err := root.ExecuteContext(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "does not exist")
}

func TestRunRejectsNonLoopbackListenAddr(t *testing.T) {
	cfgPath := writeConfig(t, "[proxy]\nlisten_addr = \"0.0.0.0:41987\"\n")

	root := newRootCmd("test")
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"run", "--config", cfgPath})

	err := root.ExecuteContext(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "loopback")
}

func TestRunStartsProxyAndStopsOnContextCancel(t *testing.T) {
	setRuntimeDir(t)
	addr := freeAddr(t)
	logPath := filepath.Join(t.TempDir(), "opencode.log")
	require.NoError(t, os.WriteFile(logPath, nil, 0o600))
	dbPath := filepath.Join(t.TempDir(), "missing.db")
	cfgPath := writeConfig(t, "[proxy]\nlisten_addr = \""+addr+"\"\n[opencode]\nlog_path = \""+filepath.ToSlash(logPath)+"\"\ndb_path = \""+filepath.ToSlash(dbPath)+"\"\n")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	root := newRootCmdWithManager("test", func(*config.Config) (tunnelManager, error) {
		return newFakeWarpManager(), nil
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

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("run command did not stop after context cancellation")
	}

	_, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
	require.Error(t, err, "proxy listener still open after shutdown")
}

func TestRunDaemonReturnsListenError(t *testing.T) {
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

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	err = runDaemon(context.Background(), &cfg, proxy.Options{}, logger, func(*config.Config) (tunnelManager, error) {
		return newFakeWarpManager(), nil
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "listen")
}
