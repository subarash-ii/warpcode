package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/subarash-ii/warpcode/internal/config"
	"github.com/subarash-ii/warpcode/internal/control"
	"github.com/subarash-ii/warpcode/internal/quota"
	"github.com/subarash-ii/warpcode/internal/rotator"
	"github.com/subarash-ii/warpcode/internal/warp"
)

const pidFileName = "warpcode.pid"

type hopSignalSource func() (<-chan os.Signal, func())

type hopOptions struct {
	configPath string
}

// newHopCmd builds the hop command, which asks the running daemon to perform
// a manual rotation over the control socket.
func newHopCmd() *cobra.Command {
	opts := &hopOptions{}
	cmd := &cobra.Command{
		Use:   "hop",
		Short: "Trigger a tunnel rotation in the running daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runHop(cmd.Context(), cmd.OutOrStdout(), opts.configPath)
		},
	}
	cmd.Flags().StringVar(&opts.configPath, "config", "", "path to the TOML config file")
	return cmd
}

func runHop(ctx context.Context, out io.Writer, configPath string) error {
	cfg, err := config.Load(config.Flags{ConfigPath: configPath})
	if err != nil {
		return err
	}
	client := control.NewClient(control.ResolveSocketPath(cfg.Control.SocketPath))
	resp, err := client.Hop(ctx)
	if err != nil {
		return mapControlError("hop", err)
	}
	if resp.Result == nil {
		_, err = fmt.Fprintln(out, "rotation complete")
		return err
	}
	_, err = fmt.Fprintf(out, "rotation complete: old_ip=%s new_ip=%s verified=%t duration=%s\n",
		resp.Result.OldIP,
		resp.Result.NewIP,
		resp.Result.Verified,
		time.Duration(resp.Result.DurationMS)*time.Millisecond,
	)
	return err
}

func mapControlError(action string, err error) error {
	if errors.Is(err, control.ErrNotRunning) {
		return &exitError{code: 2, err: fmt.Errorf("%s: %w", action, err)}
	}
	var rateErr *control.RateLimitError
	if errors.As(err, &rateErr) {
		return &exitError{code: 3, err: fmt.Errorf("%s: %w", action, err)}
	}
	return fmt.Errorf("%s: %w", action, err)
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

func runHopSignalLoop(ctx context.Context, signals <-chan os.Signal, controller rotator.Controller, manager warp.Manager, logger *slog.Logger) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-signals:
			handleHop(ctx, controller, manager, logger)
		}
	}
}

func handleHop(ctx context.Context, controller rotator.Controller, manager warp.Manager, logger *slog.Logger) {
	info := manager.Current()
	if info.ID == "" {
		logger.Warn("hop requested without an active tunnel", "event", "rotation_failed", "cause", "no_tunnel")
		return
	}
	if _, err := controller.Trigger(ctx, quota.ReasonManual); err != nil && ctx.Err() == nil {
		logger.Debug("manual rotation did not complete", "err", err)
	}
}
