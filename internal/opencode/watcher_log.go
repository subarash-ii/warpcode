package opencode

import (
	"context"
	"crypto/sha1" //nolint:gosec // Fingerprints are dedup keys, not security primitives.
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"runtime"
	"time"

	"github.com/nxadm/tail"

	"github.com/subarash-ii/warpcode/internal/quota"
)

// LogWatcherOptions configures a LogWatcher.
type LogWatcherOptions struct {
	// Path is the OpenCode log file to tail.
	Path string
	// Patterns are regular expressions; a line matching any pattern emits a
	// quota signal.
	Patterns []string
	// DedupWindow suppresses repeated matches of the same line within the
	// window.
	DedupWindow time.Duration
	// Logger receives debug diagnostics. Defaults to slog.Default.
	Logger *slog.Logger
}

// LogWatcher tails an OpenCode log file and emits quota signals for lines that
// match configured regular expressions.
type LogWatcher struct {
	path        string
	patterns    []*regexp.Regexp
	dedupWindow time.Duration
	logger      *slog.Logger
	now         func() time.Time
}

// NewLogWatcher validates opts and returns a watcher for the configured log
// file.
func NewLogWatcher(opts LogWatcherOptions) (*LogWatcher, error) {
	if opts.Path == "" {
		return nil, errors.New("log watcher: path is required")
	}
	if len(opts.Patterns) == 0 {
		return nil, errors.New("log watcher: at least one pattern is required")
	}
	if opts.DedupWindow <= 0 {
		return nil, errors.New("log watcher: dedup window must be greater than 0")
	}
	patterns := make([]*regexp.Regexp, 0, len(opts.Patterns))
	for i, raw := range opts.Patterns {
		re, err := regexp.Compile(raw)
		if err != nil {
			return nil, fmt.Errorf("log watcher: invalid pattern %q at index %d: %w", raw, i, err)
		}
		patterns = append(patterns, re)
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &LogWatcher{
		path:        opts.Path,
		patterns:    patterns,
		dedupWindow: opts.DedupWindow,
		logger:      logger,
		now:         time.Now,
	}, nil
}

// Watch starts tailing the log file and returns a channel that emits a quota
// signal for every matching line not deduplicated within the dedup window.
// The channel is closed when ctx is canceled or the tail stops. It returns an
// error if the log file cannot be opened for tailing.
func (w *LogWatcher) Watch(ctx context.Context) (<-chan quota.Signal, error) {
	t, err := tail.TailFile(w.path, tail.Config{
		ReOpen:        true,
		Follow:        true,
		MustExist:     true,
		CompleteLines: true,
		// nxadm/tail watches the file path directly through fsnotify, which
		// on Windows only supports directory watches. Polling is required
		// there; inotify/kqueue are used on other platforms.
		Poll:   runtime.GOOS == "windows",
		Logger: tail.DiscardingLogger,
	})
	if err != nil {
		return nil, fmt.Errorf("tail opencode log %s: %w", w.path, err)
	}

	out := make(chan quota.Signal, 16)
	go func() {
		defer close(out)
		defer func() {
			if stopErr := t.Stop(); stopErr != nil && !errors.Is(stopErr, tail.ErrStop) {
				w.logger.Debug("stop opencode log tail", "path", w.path, "err", stopErr)
			}
		}()

		seen := make(map[[sha1.Size]byte]time.Time)
		for {
			select {
			case <-ctx.Done():
				return
			case line, ok := <-t.Lines:
				if !ok {
					if tailErr := t.Err(); tailErr != nil && !errors.Is(tailErr, tail.ErrStop) {
						w.logger.Warn("opencode log tail stopped", "path", w.path, "err", tailErr)
					}
					return
				}
				if line.Err != nil {
					w.logger.Debug("opencode log tail line error", "path", w.path, "err", line.Err)
					continue
				}
				if !w.matches(line.Text) {
					continue
				}

				now := w.now()
				fingerprint := logFingerprint(line.Text)
				if last, ok := seen[fingerprint]; ok && now.Sub(last) < w.dedupWindow {
					w.logger.Debug("quota signal deduplicated", "source", "log", "raw", line.Text)
					continue
				}
				seen[fingerprint] = now
				pruneSeen(seen, now, w.dedupWindow)

				w.logger.Debug("quota pattern matched", "source", "log", "raw", line.Text)
				sig := quota.Signal{
					Reason: quota.ReasonLogMatch,
					Raw:    line.Text,
					At:     now,
					Source: "log",
				}
				select {
				case out <- sig:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out, nil
}

func (w *LogWatcher) matches(line string) bool {
	for _, re := range w.patterns {
		if re.MatchString(line) {
			return true
		}
	}
	return false
}

func logFingerprint(line string) [sha1.Size]byte {
	return sha1.Sum([]byte(string(quota.ReasonLogMatch) + "|" + line))
}

func pruneSeen(seen map[[sha1.Size]byte]time.Time, now time.Time, window time.Duration) {
	for key, at := range seen {
		if now.Sub(at) >= window {
			delete(seen, key)
		}
	}
}
