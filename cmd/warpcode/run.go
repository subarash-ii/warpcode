package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"sync/atomic"

	"github.com/spf13/cobra"

	"github.com/subarash-ii/warpcode/internal/config"
	"github.com/subarash-ii/warpcode/internal/control"
	"github.com/subarash-ii/warpcode/internal/logging"
	"github.com/subarash-ii/warpcode/internal/opencode"
	"github.com/subarash-ii/warpcode/internal/proxy"
	"github.com/subarash-ii/warpcode/internal/quota"
	"github.com/subarash-ii/warpcode/internal/rotator"
	"github.com/subarash-ii/warpcode/internal/warp"
)

// tunnelManager combines the frozen warp.Manager contract with shutdown.
type tunnelManager interface {
	warp.Manager
	io.Closer
}

// managerFactory constructs the tunnel manager for a resolved config.
type managerFactory func(*config.Config) (tunnelManager, error)

type runOptions struct {
	configPath       string
	allowNonLoopback bool
	logLevel         string
}

func newWarpManager(cfg *config.Config) (tunnelManager, error) {
	switch cfg.Warp.Impl {
	case "warp-pool":
		pool, err := warp.NewPool(warp.Options{
			PoolSize:  cfg.Warp.PoolSize,
			VerifyURL: cfg.Warp.VerifyURL,
		})
		if err != nil {
			return nil, err
		}
		return pool, nil
	case "cloudflare-warp":
		return nil, fmt.Errorf("warp.impl %q is not supported yet; use \"warp-pool\"", cfg.Warp.Impl)
	default:
		return nil, fmt.Errorf("warp.impl: unsupported implementation %q", cfg.Warp.Impl)
	}
}

func newRunCmd(newManager managerFactory) *cobra.Command {
	opts := &runOptions{}
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Start the proxy daemon and block until interrupted",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			overrides := map[string]string{}
			if cmd.Flags().Changed("log-level") {
				overrides["logging.level"] = opts.logLevel
			}
			cfg, err := config.Load(config.Flags{
				ConfigPath: opts.configPath,
				Overrides:  overrides,
			})
			if err != nil {
				return err
			}
			logger := logging.New(cfg.Logging)
			return runDaemon(cmd.Context(), cfg, proxy.Options{
				AllowNonLoopback: opts.allowNonLoopback,
			}, logger, newManager)
		},
	}
	cmd.Flags().StringVar(&opts.configPath, "config", "", "path to the TOML config file")
	cmd.Flags().BoolVar(&opts.allowNonLoopback, "allow-non-loopback", false, "allow binding the proxy to a non-loopback address")
	cmd.Flags().StringVar(&opts.logLevel, "log-level", "", "override logging level (debug, info, warn, error)")
	return cmd
}

func runDaemon(ctx context.Context, cfg *config.Config, proxyOpts proxy.Options, logger *slog.Logger, newManager managerFactory) error {
	return runDaemonWithSignals(ctx, cfg, proxyOpts, logger, newManager, newHopSignalChannel)
}

func runDaemonWithSignals(ctx context.Context, cfg *config.Config, proxyOpts proxy.Options, logger *slog.Logger, newManager managerFactory, hopSignals hopSignalSource) error {
	if newManager == nil {
		newManager = newWarpManager
	}
	if hopSignals == nil {
		hopSignals = newHopSignalChannel
	}
	manager, err := newManager(cfg)
	if err != nil {
		return fmt.Errorf("create warp manager: %w", err)
	}
	defer func() {
		if closeErr := manager.Close(); closeErr != nil {
			logger.Warn("warp manager close failed", "err", closeErr)
		}
	}()

	ctrl, err := rotator.New(rotator.Options{
		Manager:      manager,
		MinInterval:  cfg.Rotator.MinInterval,
		MaxPerHour:   cfg.Rotator.MaxPerHour,
		Backoff:      cfg.Rotator.Backoff,
		VerifyEgress: cfg.Warp.VerifyEgress,
		VerifyURL:    cfg.Warp.VerifyURL,
		Logger:       logger,
	})
	if err != nil {
		return fmt.Errorf("create rotator: %w", err)
	}

	watcher, err := newOpenCodeWatcher(cfg, logger)
	if err != nil {
		return fmt.Errorf("create watcher: %w", err)
	}
	watchCtx, cancelWatch := context.WithCancel(ctx)
	quotaSignals, err := watcher.Watch(watchCtx)
	if err != nil {
		cancelWatch()
		return fmt.Errorf("start watcher: %w", err)
	}
	var watcherHealthy atomic.Bool
	watcherHealthy.Store(true)
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		defer watcherHealthy.Store(false)
		runQuotaSignalLoop(watchCtx, quotaSignals, ctrl, logger)
	}()
	defer func() {
		cancelWatch()
		<-watcherDone
	}()

	controlSrv, err := control.New(control.Options{
		SocketPath:     control.ResolveSocketPath(cfg.Control.SocketPath),
		Controller:     ctrl,
		Manager:        manager,
		WatcherHealthy: watcherHealthy.Load,
		MinInterval:    cfg.Rotator.MinInterval,
		Logger:         logger,
	})
	if err != nil {
		return fmt.Errorf("create control server: %w", err)
	}
	controlLn, err := controlSrv.Listen()
	if err != nil {
		return fmt.Errorf("listen control socket %s: %w", controlSrv.SocketPath(), err)
	}
	controlCtx, cancelControl := context.WithCancel(ctx)
	controlDone := make(chan error, 1)
	go func() {
		controlDone <- controlSrv.Serve(controlCtx, controlLn)
	}()
	defer func() {
		cancelControl()
		if err := <-controlDone; err != nil {
			logger.Warn("control server stopped with error", "err", err)
		}
	}()
	logger.Info("control listening", "path", controlSrv.SocketPath())

	proxyOpts.DialContext = manager.DialContext
	srv := proxy.New(cfg.Proxy, proxyOpts)
	ln, err := srv.Listen()
	if err != nil {
		return err
	}

	// Register SIGHUP handling before publishing the pid file so a script
	// that reads the pid immediately can never hit the default SIGHUP action.
	signals, stopSignals := hopSignals()
	defer stopSignals()
	hopCtx, cancelHop := context.WithCancel(ctx)
	hopDone := make(chan struct{})
	go func() {
		defer close(hopDone)
		runHopSignalLoop(hopCtx, signals, ctrl, manager, logger)
	}()
	defer func() {
		cancelHop()
		<-hopDone
	}()

	pidPath := pidFilePath()
	if err := writePIDFile(pidPath); err != nil {
		_ = ln.Close()
		return fmt.Errorf("write pid file: %w", err)
	}
	defer removePIDFile(pidPath)

	logger.Info("proxy listening", "addr", ln.Addr().String())

	if err := srv.Serve(ctx, ln); err != nil {
		logger.Error("proxy stopped with error", "err", err)
		return err
	}
	logger.Info("proxy stopped")
	return nil
}

func newOpenCodeWatcher(cfg *config.Config, logger *slog.Logger) (opencode.Watcher, error) {
	logPath := cfg.OpenCode.LogPath
	dbPath := cfg.OpenCode.DBPath
	if logPath == "" || dbPath == "" {
		candidates := opencodeCandidateDirs()
		if logPath == "" {
			logPath = findOpenCodeFile(candidates, filepath.Join("log", "opencode.log"))
		}
		if dbPath == "" {
			dbPath = findOpenCodeFile(candidates, "opencode.db")
		}
	}
	return opencode.NewWatcher(opencode.WatcherOptions{
		Log: opencode.LogWatcherOptions{
			Path:        logPath,
			Patterns:    cfg.OpenCode.LogPatterns,
			DedupWindow: cfg.Watcher.DedupWindow,
			Logger:      logger,
		},
		DB: opencode.DBWatcherOptions{
			Path:         dbPath,
			PollInterval: cfg.OpenCode.DBPollInterval,
			DedupWindow:  cfg.Watcher.DedupWindow,
			Logger:       logger,
		},
		Logger: logger,
	})
}

func runQuotaSignalLoop(ctx context.Context, signals <-chan quota.Signal, controller rotator.Controller, logger *slog.Logger) {
	for {
		select {
		case <-ctx.Done():
			return
		case sig, ok := <-signals:
			if !ok {
				return
			}
			if _, err := controller.Trigger(ctx, sig.Reason); err != nil && ctx.Err() == nil {
				logger.Debug("quota-triggered rotation did not complete", "reason", sig.Reason, "err", err)
			}
		}
	}
}
