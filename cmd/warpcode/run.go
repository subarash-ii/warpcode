package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"

	"github.com/spf13/cobra"

	"github.com/subarash-ii/warpcode/internal/config"
	"github.com/subarash-ii/warpcode/internal/logging"
	"github.com/subarash-ii/warpcode/internal/proxy"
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

	proxyOpts.DialContext = manager.DialContext
	srv := proxy.New(cfg.Proxy, proxyOpts)
	ln, err := srv.Listen()
	if err != nil {
		return err
	}

	pidPath := pidFilePath()
	if err := writePIDFile(pidPath); err != nil {
		_ = ln.Close()
		return fmt.Errorf("write pid file: %w", err)
	}
	defer removePIDFile(pidPath)

	logger.Info("proxy listening", "addr", ln.Addr().String())

	signals, stopSignals := hopSignals()
	defer stopSignals()
	hopCtx, cancelHop := context.WithCancel(ctx)
	hopDone := make(chan struct{})
	go func() {
		defer close(hopDone)
		runHopSignalLoop(hopCtx, signals, manager, logger)
	}()
	defer func() {
		cancelHop()
		<-hopDone
	}()

	if err := srv.Serve(ctx, ln); err != nil {
		logger.Error("proxy stopped with error", "err", err)
		return err
	}
	logger.Info("proxy stopped")
	return nil
}
