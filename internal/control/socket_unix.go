//go:build !windows

package control

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

var processStart = time.Now()

// ResolveSocketPath returns the configured control socket path, or the
// platform default when configured is empty.
func ResolveSocketPath(configured string) string {
	if configured != "" {
		return configured
	}
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Join(dir, "warpcode.sock")
	}
	return fmt.Sprintf("/tmp/warpcode-%d.sock", os.Getuid())
}

func listenControl(path string) (net.Listener, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	ln, err := net.Listen("unix", path)
	if err == nil {
		return ln, nil
	}
	if !errors.Is(err, syscall.EADDRINUSE) {
		return nil, err
	}
	fi, statErr := os.Stat(path)
	if statErr != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSocket == 0 || !fi.ModTime().Before(processStart) {
		return nil, err
	}
	if removeErr := os.Remove(path); removeErr != nil {
		return nil, err
	}
	return net.Listen("unix", path)
}

func dialControl(ctx context.Context, path string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", path)
}
