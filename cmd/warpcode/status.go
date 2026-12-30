package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/subarash-ii/warpcode/internal/config"
	"github.com/subarash-ii/warpcode/internal/control"
)

type statusOptions struct {
	configPath string
}

// newStatusCmd builds the status command, which prints the daemon's control
// API status snapshot as pretty-printed JSON.
func newStatusCmd() *cobra.Command {
	opts := &statusOptions{}
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Print current tunnel, IP, counters and watcher health",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runStatus(cmd.Context(), cmd.OutOrStdout(), opts.configPath)
		},
	}
	cmd.Flags().StringVar(&opts.configPath, "config", "", "path to the TOML config file")
	return cmd
}

func runStatus(ctx context.Context, out io.Writer, configPath string) error {
	cfg, err := config.Load(config.Flags{ConfigPath: configPath})
	if err != nil {
		return err
	}
	client := control.NewClient(control.ResolveSocketPath(cfg.Control.SocketPath))
	status, err := client.Status(ctx)
	if err != nil {
		return mapControlError("status", err)
	}
	data, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(data))
	return err
}
