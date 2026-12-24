package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/subarash-ii/warpcode/internal/warp"
)

const pidFileName = "warpcode.pid"

type hopDispatcher func(pid int) error

type hopSignalSource func() (<-chan os.Signal, func())

// newHopCmd builds the signal-based hop command used before the control
// socket exists.
func newHopCmd(dispatch hopDispatcher) *cobra.Command {
	if dispatch == nil {
		dispatch = sendHopSignal
	}
	cmd := &cobra.Command{
		Use:   "hop",
		Short: "Trigger a tunnel rotation in the running daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			pidPath := pidFilePath()
			pid, err := readPIDFile(pidPath)
			if err != nil {
				return err
			}
			if err := dispatch(pid); err != nil {
				return fmt.Errorf("hop: signal pid %d: %w", pid, err)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "rotation requested (pid %d)\n", pid)
			return err
		},
	}
	return cmd
}

func pidFilePath() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Join(dir, pidFileName)
	}
	return filepath.Join(os.TempDir(), pidFileName)
}

func writePIDFile(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, pidFileName+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.WriteString(strconv.Itoa(os.Getpid()) + "\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func readPIDFile(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, fmt.Errorf("warpcode daemon is not running (pid file %s not found)", path)
		}
		return 0, fmt.Errorf("read pid file %s: %w", path, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("invalid pid file %s", path)
	}
	return pid, nil
}

func removePIDFile(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	if strings.TrimSpace(string(data)) == strconv.Itoa(os.Getpid()) {
		_ = os.Remove(path)
	}
}

func newHopSignalChannel() (<-chan os.Signal, func()) {
	ch := make(chan os.Signal, 1)
	signals := hopSignalList()
	if len(signals) == 0 {
		return ch, func() {}
	}
	signal.Notify(ch, signals...)
	return ch, func() { signal.Stop(ch) }
}

func runHopSignalLoop(ctx context.Context, signals <-chan os.Signal, manager warp.Manager, logger *slog.Logger) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-signals:
			handleHop(ctx, manager, logger)
		}
	}
}

func handleHop(ctx context.Context, manager warp.Manager, logger *slog.Logger) {
	info := manager.Current()
	if info.ID == "" {
		logger.Warn("hop requested without an active tunnel", "event", "rotation_failed", "cause", "no_tunnel")
		return
	}

	start := time.Now()
	if err := manager.Drain(ctx, info.ID); err != nil {
		logger.Error("manual rotation failed", "event", "rotation_failed", "reason", "manual", "old_ip", info.IP, "err", err)
		return
	}
	next := manager.Current()
	logger.Info("manual rotation complete",
		"event", "rotation",
		"reason", "manual",
		"old_ip", info.IP,
		"new_ip", next.IP,
		"duration_ms", time.Since(start).Milliseconds(),
		"verified", false,
	)
}
