// Package opencode watches OpenCode's log and database for quota-exhaustion signals.
package opencode

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/subarash-ii/warpcode/internal/quota"
)

// Watcher returns a channel that emits on every detected quota signal. The
// channel is closed when ctx is canceled. Watch returns an error if neither
// log nor DB source is usable.
type Watcher interface {
	Watch(ctx context.Context) (<-chan quota.Signal, error)
}

// WatcherOptions configures the composite watcher. Empty source paths are
// treated as unavailable sources; invalid options for a configured source
// fail construction.
type WatcherOptions struct {
	// Log configures the OpenCode log tail source.
	Log LogWatcherOptions
	// DB configures the OpenCode SQLite poll source.
	DB DBWatcherOptions
	// Logger receives diagnostics. Defaults to slog.Default and is propagated
	// to sub-watchers that do not set their own logger.
	Logger *slog.Logger
}

// CompositeWatcher merges log and DB watchers into a single quota signal
// stream. It runs on whichever source is available and fails startup only when
// neither source can be started.
type CompositeWatcher struct {
	log    *LogWatcher
	db     *DBWatcher
	logger *slog.Logger
}

var _ Watcher = (*CompositeWatcher)(nil)

// NewWatcher validates configured source options and returns a composite
// watcher. A source with an empty path is left unavailable and reported by
// Watch.
func NewWatcher(opts WatcherOptions) (*CompositeWatcher, error) {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	w := &CompositeWatcher{logger: logger}

	if opts.Log.Path != "" {
		logOpts := opts.Log
		if logOpts.Logger == nil {
			logOpts.Logger = logger
		}
		lw, err := NewLogWatcher(logOpts)
		if err != nil {
			return nil, err
		}
		w.log = lw
	}

	if opts.DB.Path != "" {
		dbOpts := opts.DB
		if dbOpts.Logger == nil {
			dbOpts.Logger = logger
		}
		dw, err := NewDBWatcher(dbOpts)
		if err != nil {
			return nil, err
		}
		w.db = dw
	}

	return w, nil
}

// Watch starts every available source and returns a merged channel of quota
// signals. If one source fails to start, Watch logs one warning and runs on
// the other source. If neither source is usable, Watch returns a clear error.
// The returned channel is closed when ctx is canceled or all started sources
// have stopped.
func (w *CompositeWatcher) Watch(ctx context.Context) (<-chan quota.Signal, error) {
	type failure struct {
		source string
		err    error
	}

	var channels []<-chan quota.Signal
	var failures []failure

	if w.log != nil {
		ch, err := w.log.Watch(ctx)
		if err != nil {
			failures = append(failures, failure{source: "log", err: err})
		} else {
			channels = append(channels, ch)
		}
	} else {
		failures = append(failures, failure{source: "log", err: errors.New("log source is not configured")})
	}

	if w.db != nil {
		ch, err := w.db.Watch(ctx)
		if err != nil {
			failures = append(failures, failure{source: "db", err: err})
		} else {
			channels = append(channels, ch)
		}
	} else {
		failures = append(failures, failure{source: "db", err: errors.New("db source is not configured")})
	}

	if len(channels) == 0 {
		errs := make([]error, 0, len(failures))
		for _, f := range failures {
			errs = append(errs, fmt.Errorf("%s: %w", f.source, f.err))
		}
		return nil, fmt.Errorf("opencode watcher: no usable source: %w", errors.Join(errs...))
	}

	for _, f := range failures {
		w.logger.Warn("opencode watcher source unavailable", "source", f.source, "err", f.err)
	}

	out := make(chan quota.Signal, 16)
	var wg sync.WaitGroup
	for _, source := range channels {
		wg.Add(1)
		go func(ch <-chan quota.Signal) {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case sig, ok := <-ch:
					if !ok {
						return
					}
					select {
					case out <- sig:
					case <-ctx.Done():
						return
					}
				}
			}
		}(source)
	}
	go func() {
		wg.Wait()
		close(out)
	}()

	return out, nil
}
