package main

import (
	"context"
	"log/slog"

	"github.com/spf13/cobra"

	"github.com/subarash-ii/warpcode/internal/config"
	"github.com/subarash-ii/warpcode/internal/logging"
	"github.com/subarash-ii/warpcode/internal/proxy"
)

type runOptions struct {
	configPath       string
	allowNonLoopback bool
	logLevel         string
}

func newRunCmd() *cobra.Command {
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
			}, logger)
		},
	}
	cmd.Flags().StringVar(&opts.configPath, "config", "", "path to the TOML config file")
	cmd.Flags().BoolVar(&opts.allowNonLoopback, "allow-non-loopback", false, "allow binding the proxy to a non-loopback address")
	cmd.Flags().StringVar(&opts.logLevel, "log-level", "", "override logging level (debug, info, warn, error)")
	return cmd
}

func runDaemon(ctx context.Context, cfg *config.Config, proxyOpts proxy.Options, logger *slog.Logger) error {
	srv := proxy.New(cfg.Proxy, proxyOpts)
	ln, err := srv.Listen()
	if err != nil {
		return err
	}
	logger.Info("proxy listening", "addr", ln.Addr().String())

	if err := srv.Serve(ctx, ln); err != nil {
		logger.Error("proxy stopped with error", "err", err)
		return err
	}
	logger.Info("proxy stopped")
	return nil
}
