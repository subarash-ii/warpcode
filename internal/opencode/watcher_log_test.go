package opencode

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/subarash-ii/warpcode/internal/quota"
)

var testLogPatterns = []string{
	"FreeUsageLimitError",
	"Free usage limit reached",
	"QuotaExceeded",
	"rate_limit_exceeded",
}

func newTestLogWatcher(t *testing.T, opts LogWatcherOptions) *LogWatcher {
	t.Helper()
	if opts.Patterns == nil {
		opts.Patterns = testLogPatterns
	}
	if opts.DedupWindow == 0 {
		opts.DedupWindow = time.Minute
	}
	w, err := NewLogWatcher(opts)
	require.NoError(t, err)
	return w
}

func watchLog(t *testing.T, w *LogWatcher) <-chan quota.Signal {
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
				t.Error("log watcher channel did not close after context cancellation")
				return
			}
		}
	})
	return ch
}

func appendLogLine(t *testing.T, path, line string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(line + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

func waitSignal(t *testing.T, ch <-chan quota.Signal, timeout time.Duration) quota.Signal {
	t.Helper()
	select {
	case sig, ok := <-ch:
		require.True(t, ok, "signal channel closed unexpectedly")
		return sig
	case <-time.After(timeout):
		t.Fatal("timed out waiting for quota signal")
		return quota.Signal{}
	}
}

func expectNoSignal(t *testing.T, ch <-chan quota.Signal, wait time.Duration) {
	t.Helper()
	select {
	case sig, ok := <-ch:
		if !ok {
			t.Fatal("signal channel closed unexpectedly")
		}
		t.Fatalf("unexpected quota signal: %+v", sig)
	case <-time.After(wait):
	}
}

func TestLogWatcherEmitsSignalPerMatchingLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.log")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	w := newTestLogWatcher(t, LogWatcherOptions{Path: path})
	ch := watchLog(t, w)

	lines := []struct {
		text    string
		matches bool
	}{
		{text: "INFO starting opencode"},
		{text: "ERROR FreeUsageLimitError: try again later", matches: true},
		{text: "INFO request ok"},
		{text: "WARN rate_limit_exceeded for model", matches: true},
		{text: "ERROR QuotaExceeded", matches: true},
	}
	for _, line := range lines {
		appendLogLine(t, path, line.text)
	}

	for _, line := range lines {
		if !line.matches {
			continue
		}
		sig := waitSignal(t, ch, 5*time.Second)
		require.Equal(t, quota.ReasonLogMatch, sig.Reason)
		require.Equal(t, line.text, sig.Raw)
		require.Equal(t, "log", sig.Source)
		require.False(t, sig.At.IsZero())
	}
	expectNoSignal(t, ch, 200*time.Millisecond)
}

func TestLogWatcherDeduplicatesDuplicateLineWithinWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.log")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(base.UnixNano())

	w := newTestLogWatcher(t, LogWatcherOptions{Path: path, DedupWindow: time.Minute})
	w.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	ch := watchLog(t, w)

	duplicate := "ERROR FreeUsageLimitError: quota exhausted"
	appendLogLine(t, path, duplicate)
	sig := waitSignal(t, ch, 5*time.Second)
	require.Equal(t, duplicate, sig.Raw)
	require.Equal(t, base, sig.At)

	// The same line inside the dedup window is suppressed.
	clock.Store(base.Add(30 * time.Second).UnixNano())
	appendLogLine(t, path, duplicate)
	expectNoSignal(t, ch, 200*time.Millisecond)

	// A different matching line is not suppressed by the duplicate entry.
	other := "WARN QuotaExceeded: model quota"
	appendLogLine(t, path, other)
	sig = waitSignal(t, ch, 5*time.Second)
	require.Equal(t, other, sig.Raw)
	require.Equal(t, base.Add(30*time.Second), sig.At)

	// Once the window has elapsed the original line emits again.
	clock.Store(base.Add(61 * time.Second).UnixNano())
	appendLogLine(t, path, duplicate)
	sig = waitSignal(t, ch, 5*time.Second)
	require.Equal(t, duplicate, sig.Raw)
	require.Equal(t, base.Add(61*time.Second), sig.At)
}

func TestLogWatcherHandlesLogRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode.log")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	w := newTestLogWatcher(t, LogWatcherOptions{Path: path})
	ch := watchLog(t, w)

	appendLogLine(t, path, "FreeUsageLimitError before rotation")
	sig := waitSignal(t, ch, 5*time.Second)
	require.Equal(t, "FreeUsageLimitError before rotation", sig.Raw)

	require.NoError(t, os.Rename(path, filepath.Join(dir, "opencode.log.1")))
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	appendLogLine(t, path, "QuotaExceeded after rotation")
	sig = waitSignal(t, ch, 5*time.Second)
	require.Equal(t, "QuotaExceeded after rotation", sig.Raw)

	appendLogLine(t, path, "rate_limit_exceeded still tailing recreated file")
	sig = waitSignal(t, ch, 5*time.Second)
	require.Equal(t, "rate_limit_exceeded still tailing recreated file", sig.Raw)
}

func TestNewLogWatcherRejectsInvalidOptions(t *testing.T) {
	tests := []struct {
		name string
		opts LogWatcherOptions
	}{
		{
			name: "missing path",
			opts: LogWatcherOptions{Patterns: testLogPatterns, DedupWindow: time.Minute},
		},
		{
			name: "no patterns",
			opts: LogWatcherOptions{Path: "opencode.log", DedupWindow: time.Minute},
		},
		{
			name: "invalid pattern",
			opts: LogWatcherOptions{Path: "opencode.log", Patterns: []string{"("}, DedupWindow: time.Minute},
		},
		{
			name: "non-positive dedup window",
			opts: LogWatcherOptions{Path: "opencode.log", Patterns: testLogPatterns},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewLogWatcher(tc.opts)
			require.Error(t, err)
		})
	}
}

func TestLogWatcherWatchMissingFileFails(t *testing.T) {
	w := newTestLogWatcher(t, LogWatcherOptions{
		Path: filepath.Join(t.TempDir(), "missing.log"),
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, err := w.Watch(ctx)
	require.Error(t, err)
}
