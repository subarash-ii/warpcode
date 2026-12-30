// Command warpcode is the CLI entrypoint for the warpcode proxy daemon.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
)

// version is overridden at build time via -ldflags.
var version = "0.0.0-dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	root := newRootCmd(version)
	if err := root.ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "warpcode:", err)
		os.Exit(exitCode(err))
	}
}

func newRootCmd(ver string) *cobra.Command {
	return newRootCmdWithManager(ver, newWarpManager)
}

func newRootCmdWithManager(ver string, newManager managerFactory) *cobra.Command {
	root := &cobra.Command{
		Use:           "warpcode",
		Short:         "Local forward proxy that rotates Cloudflare WARP egress IPs",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(newRunCmd(newManager))
	root.AddCommand(newHopCmd())
	root.AddCommand(newStatusCmd())
	root.AddCommand(newDoctorCmd())
	root.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Print the warpcode version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "warpcode version %s\n", ver)
			return err
		},
	})
	return root
}
