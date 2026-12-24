package opencode

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/subarash-ii/warpcode/internal/quota"
)

func watchComposite(t *testing.T, w Watcher) <-chan quota.Signal {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ch, err := w.Watch(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		cancel()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case _, ok := <-ch:
				if !ok {
					return
				}
			case <-deadline:
				t.Error("composite watcher channel did not close after context cancellation")
				return
			}
		}
	})
	return ch
}

func TestCompositeWatcherOnlyLogPresent(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "opencode.log")
	require.NoError(t, os.WriteFile(logPath, nil, 0o600))
	missingDB := filepath.Join(dir, "missing.db")

	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	w, err := NewWatcher(WatcherOptions{
		Log: LogWatcherOptions{
			Path:        logPath,
			Patterns:    testLogPatterns,
			DedupWindow: time.Minute,
			Logger:      logger,
		},
		DB: DBWatcherOptions{
			Path:         missingDB,
			PollInterval: 50 * time.Millisecond,
			DedupWindow:  time.Minute,
			Logger:       logger,
		},
		Logger: logger,
	})
	require.NoError(t, err)

	ch := watchComposite(t, w)

	appendLogLine(t, logPath, "FreeUsageLimitError: free usage limit reached")
	sig := waitSignal(t, ch, 5*time.Second)
	require.Equal(t, quota.ReasonLogMatch, sig.Reason)
	require.Equal(t, "log", sig.Source)
	require.Contains(t, sig.Raw, "FreeUsageLimitError")

	require.Contains(t, logs.String(), "level=WARN")
	require.Contains(t, logs.String(), "source=db")
	require.Equal(t, 1, strings.Count(logs.String(), "level=WARN"), "missing source must warn only once")
}

func TestCompositeWatcherOnlyDBPresent(t *testing.T) {
	dir := t.TempDir()
	missingLog := filepath.Join(dir, "missing.log")
	dbPath := createDBFixture(t, sessionMessageSchema, insertFreeLimitSessionMessage)

	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	w, err := NewWatcher(WatcherOptions{
		Log: LogWatcherOptions{
			Path:        missingLog,
			Patterns:    testLogPatterns,
			DedupWindow: time.Minute,
			Logger:      logger,
		},
		DB: DBWatcherOptions{
			Path:         dbPath,
			PollInterval: 50 * time.Millisecond,
			DedupWindow:  time.Minute,
			Logger:       logger,
		},
		Logger: logger,
	})
	require.NoError(t, err)

	ch := watchComposite(t, w)

	sig := waitSignal(t, ch, 5*time.Second)
	require.Equal(t, quota.ReasonDBMatch, sig.Reason)
	require.Equal(t, "db", sig.Source)
	require.Contains(t, sig.Raw, "provider.free-limit")

	require.Contains(t, logs.String(), "level=WARN")
	require.Contains(t, logs.String(), "source=log")
	require.Equal(t, 1, strings.Count(logs.String(), "level=WARN"), "missing source must warn only once")
}

func TestCompositeWatcherNeitherPresentFailsStartup(t *testing.T) {
	tests := []struct {
		name string
		opts WatcherOptions
	}{
		{
			name: "both paths missing",
			opts: WatcherOptions{
				Log: LogWatcherOptions{
					Path:        filepath.Join(t.TempDir(), "missing.log"),
					Patterns:    testLogPatterns,
					DedupWindow: time.Minute,
				},
				DB: DBWatcherOptions{
					Path:         filepath.Join(t.TempDir(), "missing.db"),
					PollInterval: time.Second,
					DedupWindow:  time.Minute,
				},
			},
		},
		{
			name: "both paths empty",
			opts: WatcherOptions{
				Log: LogWatcherOptions{
					Patterns:    testLogPatterns,
					DedupWindow: time.Minute,
				},
				DB: DBWatcherOptions{
					PollInterval: time.Second,
					DedupWindow:  time.Minute,
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w, err := NewWatcher(tc.opts)
			require.NoError(t, err)

			ch, err := w.Watch(context.Background())
			require.Error(t, err)
			require.Nil(t, ch)
			require.Contains(t, err.Error(), "no usable source")
			require.Contains(t, err.Error(), "log")
			require.Contains(t, err.Error(), "db")
		})
	}
}

func TestCompositeWatcherMergesLogAndDBSignals(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "opencode.log")
	require.NoError(t, os.WriteFile(logPath, nil, 0o600))
	dbPath := createDBFixture(t, sessionMessageSchema, insertFreeLimitSessionMessage)

	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	w, err := NewWatcher(WatcherOptions{
		Log: LogWatcherOptions{
			Path:        logPath,
			Patterns:    testLogPatterns,
			DedupWindow: time.Minute,
			Logger:      logger,
		},
		DB: DBWatcherOptions{
			Path:         dbPath,
			PollInterval: 50 * time.Millisecond,
			DedupWindow:  time.Minute,
			Logger:       logger,
		},
		Logger: logger,
	})
	require.NoError(t, err)

	ch := watchComposite(t, w)
	appendLogLine(t, logPath, "QuotaExceeded while handling request")

	sources := make(map[string]quota.Reason)
	deadline := time.After(5 * time.Second)
	for len(sources) < 2 {
		select {
		case sig, ok := <-ch:
			require.True(t, ok, "signal channel closed before both sources emitted")
			sources[sig.Source] = sig.Reason
		case <-deadline:
			t.Fatalf("timed out waiting for signals from both sources; got %v", sources)
		}
	}
	require.Len(t, sources, 2)
	require.Equal(t, quota.ReasonLogMatch, sources["log"])
	require.Equal(t, quota.ReasonDBMatch, sources["db"])
	require.NotContains(t, logs.String(), "level=WARN")
}
