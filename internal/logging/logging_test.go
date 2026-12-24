package logging

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/subarash-ii/warpcode/internal/config"
)

func logFile(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "warpcode.log")
}

func readLogFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

func TestNewJSONFormat(t *testing.T) {
	path := logFile(t)
	logger := New(config.LoggingConfig{Level: "info", Format: "json", File: path})
	logger.Info("hello", "key", "value")

	var entry map[string]any
	require.NoError(t, json.Unmarshal([]byte(readLogFile(t, path)), &entry))
	require.Equal(t, "INFO", entry["level"])
	require.Equal(t, "hello", entry["msg"])
	require.NotEmpty(t, entry["time"])
	require.Equal(t, "value", entry["key"])
}

func TestNewTextFormat(t *testing.T) {
	path := logFile(t)
	logger := New(config.LoggingConfig{Level: "info", Format: "text", File: path})
	logger.Info("hello")

	require.Contains(t, readLogFile(t, path), "level=INFO msg=hello")
}

func TestNewLevelFiltering(t *testing.T) {
	path := logFile(t)
	logger := New(config.LoggingConfig{Level: "warn", Format: "text", File: path})
	logger.Info("hidden")
	logger.Warn("shown")

	content := readLogFile(t, path)
	require.NotContains(t, content, "hidden")
	require.Contains(t, content, "level=WARN msg=shown")
}

func TestNewWritesToStderrWhenFileEmpty(t *testing.T) {
	old := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stderr = w
	t.Cleanup(func() { os.Stderr = old })

	logger := New(config.LoggingConfig{Level: "info", Format: "text", File: ""})
	logger.Info("to-stderr")

	require.NoError(t, w.Close())
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	require.Contains(t, string(data), "msg=to-stderr")
}

func TestNewFallsBackToStderrWhenFileCannotOpen(t *testing.T) {
	old := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stderr = w
	t.Cleanup(func() { os.Stderr = old })

	path := filepath.Join(t.TempDir(), "missing-dir", "warpcode.log")
	logger := New(config.LoggingConfig{Level: "info", Format: "text", File: path})
	logger.Info("fallback")

	require.NoError(t, w.Close())
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	require.Contains(t, string(data), "msg=fallback")
}
