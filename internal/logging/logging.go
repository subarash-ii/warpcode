// Package logging configures the structured slog logger for warpcode.
package logging

import (
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/subarash-ii/warpcode/internal/config"
)

// New builds a slog logger from cfg. Logs are written in cfg.Format ("json"
// or "text") at cfg.Level ("debug", "info", "warn", "error"). When cfg.File
// is set it is used as an append-only sink; otherwise, or if the file cannot
// be opened, logs go to stderr.
//
// The file is opened for verification at startup and then reopened on each
// write, so no file handle is kept open for the logger's lifetime (this also
// allows external log rotation and clean removal on Windows).
func New(cfg config.LoggingConfig) *slog.Logger {
	var sink io.Writer = os.Stderr
	if cfg.File != "" {
		f, err := os.OpenFile(cfg.File, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warpcode: cannot open log file %q: %v; using stderr\n", cfg.File, err)
		} else {
			_ = f.Close()
			sink = appendFile(cfg.File)
		}
	}

	opts := &slog.HandlerOptions{Level: parseLevel(cfg.Level)}
	var handler slog.Handler
	if cfg.Format == "json" {
		handler = slog.NewJSONHandler(sink, opts)
	} else {
		handler = slog.NewTextHandler(sink, opts)
	}
	return slog.New(handler)
}

// appendFile writes each record to path in append mode, opening and closing
// the file per write.
type appendFile string

func (p appendFile) Write(b []byte) (int, error) {
	f, err := os.OpenFile(string(p), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return 0, err
	}
	n, writeErr := f.Write(b)
	closeErr := f.Close()
	if writeErr != nil {
		return n, writeErr
	}
	return n, closeErr
}

func parseLevel(level string) slog.Level {
	switch level {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
