//go:build windows

package control

import (
	"context"
	"net"
	"strings"

	"github.com/Microsoft/go-winio"
)

const defaultPipePath = `\\.\pipe\warpcode`

// ResolveSocketPath returns the configured named pipe path, or the platform
// default when configured is empty.
func ResolveSocketPath(configured string) string {
	if configured != "" {
		if strings.HasPrefix(configured, `\\.\pipe\`) {
			return configured
		}
		return `\\.\pipe\` + configured
	}
	return defaultPipePath
}

func listenControl(path string) (net.Listener, error) {
	return winio.ListenPipe(path, nil)
}

func dialControl(ctx context.Context, path string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, path)
}
