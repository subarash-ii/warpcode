// Package rotator orchestrates WARP tunnel rotations and their safety rails.
package rotator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/subarash-ii/warpcode/internal/quota"
	"github.com/subarash-ii/warpcode/internal/warp"
)

// State describes the rotator lifecycle state.
type State string

const (
	// StateIdle is the initial state before any rotation.
	StateIdle State = "idle"
	// StateDraining is the state while a tunnel rotation is in progress.
	StateDraining State = "draining"
	// StateActive is the state after at least one rotation completed.
	StateActive State = "active"
	// StateFailed is the terminal state after exhausting drain retries.
	StateFailed State = "failed"
)

// Result describes a completed rotation attempt.
type Result struct {
	OldTunnelID string
	NewTunnelID string
	OldIP       string // normalized quota-relevant egress identity before rotation
	NewIP       string // normalized quota-relevant egress identity after rotation
	Verified    bool   // true iff OldIP and NewIP are non-empty and normalized OldIP != NewIP
	Duration    time.Duration
}

// Stats is a point-in-time snapshot of rotator counters and state.
type Stats struct {
	RotationsTotal    uint64
	RotationsLastHour uint64
	Failures          uint64
	LastRotationAt    time.Time
	State             State // "idle" | "draining" | "active" | "failed"
}

var (
	// ErrRateLimited is returned when a rotation is refused because the
	// cooldown interval has not elapsed.
	ErrRateLimited = errors.New("rotation refused: cooldown active")
	// ErrHourlyCap is returned when a rotation is refused because the
	// per-hour rotation cap has been reached.
	ErrHourlyCap = errors.New("rotation refused: hourly cap reached")
	// ErrFailed is returned after the rotator has entered the failed state.
	ErrFailed = errors.New("rotator in failed state; manual intervention required")
)

// Controller initiates rotations and exposes rotator statistics.
type Controller interface {
	// Trigger initiates a rotation. Returns ErrRateLimited / ErrHourlyCap /
	// ErrFailed for the corresponding states, or a wrapped drain error.
	Trigger(ctx context.Context, reason quota.Reason) (Result, error)
	// Stats returns a snapshot. Never blocks.
	Stats() Stats
}

// Options configures a Rotator. Manager, MaxPerHour, and Backoff are
// required. When VerifyEgress is true, VerifyURL is required. Now, Sleep,
// and Logger default to wall-clock time, a context-aware timer sleep, and
// slog.Default().
type Options struct {
	Manager      warp.Manager
	MinInterval  time.Duration
	MaxPerHour   int
	Backoff      []time.Duration
	VerifyEgress bool
	VerifyURL    string
	Now          func() time.Time
	Sleep        func(ctx context.Context, d time.Duration) error
	Logger       *slog.Logger
}

// Rotator is the single-owner rotation state machine. It serializes
// concurrent Trigger calls and enforces cooldown, hourly cap, and drain
// retry backoff safety rails.
type Rotator struct {
	manager      warp.Manager
	minInterval  time.Duration
	maxPerHour   int
	backoff      []time.Duration
	verifyEgress bool
	verifyURL    string
	now          func() time.Time
	sleep        func(ctx context.Context, d time.Duration) error
	logger       *slog.Logger

	// sem serializes Trigger calls. Internal mutable state below is only
	// accessed by the goroutine holding the token.
	sem chan struct{}

	state         State
	rotations     []time.Time
	lastRotation  time.Time
	total         uint64
	failures      uint64
	statsSnapshot atomic.Pointer[Stats]
}

var _ Controller = (*Rotator)(nil)

// New validates opts and constructs a Rotator in the idle state.
func New(opts Options) (*Rotator, error) {
	if opts.Manager == nil {
		return nil, errors.New("rotator: Manager is required")
	}
	if opts.MinInterval < 0 {
		return nil, errors.New("rotator: MinInterval must not be negative")
	}
	if opts.MaxPerHour < 1 {
		return nil, errors.New("rotator: MaxPerHour must be at least 1")
	}
	if len(opts.Backoff) == 0 {
		return nil, errors.New("rotator: Backoff must not be empty")
	}
	if opts.VerifyEgress && opts.VerifyURL == "" {
		return nil, errors.New("rotator: VerifyURL is required when VerifyEgress is enabled")
	}
	backoff := make([]time.Duration, len(opts.Backoff))
	for i, d := range opts.Backoff {
		if d <= 0 {
			return nil, fmt.Errorf("rotator: Backoff[%d] must be greater than 0", i)
		}
		backoff[i] = d
	}

	now := opts.Now
	if now == nil {
		now = time.Now
	}
	sleep := opts.Sleep
	if sleep == nil {
		sleep = sleepWithContext
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	r := &Rotator{
		manager:      opts.Manager,
		minInterval:  opts.MinInterval,
		maxPerHour:   opts.MaxPerHour,
		backoff:      backoff,
		verifyEgress: opts.VerifyEgress,
		verifyURL:    opts.VerifyURL,
		now:          now,
		sleep:        sleep,
		logger:       logger,
		sem:          make(chan struct{}, 1),
		state:        StateIdle,
	}
	r.storeStats()
	return r, nil
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Stats returns the latest published snapshot without blocking.
func (r *Rotator) Stats() Stats {
	snapshot := r.statsSnapshot.Load()
	if snapshot == nil {
		return Stats{State: StateIdle}
	}
	return *snapshot
}

func (r *Rotator) storeStats() {
	lastHour := 0
	for _, at := range r.rotations {
		if r.now().Sub(at) < time.Hour {
			lastHour++
		}
	}
	snapshot := Stats{
		RotationsTotal:    r.total,
		RotationsLastHour: uint64(lastHour),
		Failures:          r.failures,
		LastRotationAt:    r.lastRotation,
		State:             r.state,
	}
	r.statsSnapshot.Store(&snapshot)
}

func (r *Rotator) pruneRotations() {
	cutoff := r.now().Add(-time.Hour)
	kept := r.rotations[:0]
	for _, at := range r.rotations {
		if !at.Before(cutoff) {
			kept = append(kept, at)
		}
	}
	r.rotations = kept
}

// Trigger initiates a rotation, enforcing safety rails and retrying failed
// Drain calls with the configured backoff.
func (r *Rotator) Trigger(ctx context.Context, reason quota.Reason) (Result, error) {
	select {
	case r.sem <- struct{}{}:
		defer func() { <-r.sem }()
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}

	if r.state == StateFailed {
		r.logRefused("failed")
		return Result{}, ErrFailed
	}

	r.pruneRotations()
	if r.minInterval > 0 && !r.lastRotation.IsZero() && r.now().Sub(r.lastRotation) < r.minInterval {
		r.logRefused("cooldown")
		return Result{}, ErrRateLimited
	}
	if len(r.rotations) >= r.maxPerHour {
		r.logRefused("hourly_cap")
		return Result{}, ErrHourlyCap
	}

	old := r.manager.Current()
	oldIP := normalizeIdentity(old.IP)
	start := r.now()
	previousState := r.state
	r.state = StateDraining
	r.storeStats()

	maxAttempts := len(r.backoff)
	var lastErr error
	lastObserved := oldIP
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			r.state = previousState
			r.storeStats()
			return Result{}, err
		}

		current := r.manager.Current()
		if err := r.manager.Drain(ctx, current.ID); err != nil {
			lastErr = err
			r.failures++
			r.storeStats()
			r.logger.Warn("rotation drain failed",
				"event", "rotation_failed",
				"tunnel_id", current.ID,
				"attempt", attempt,
				"err", err,
			)
			if attempt == maxAttempts {
				r.state = StateFailed
				r.storeStats()
				return Result{}, fmt.Errorf("drain tunnel %s: %w", current.ID, err)
			}
			if sleepErr := r.sleep(ctx, r.backoff[attempt-1]); sleepErr != nil {
				r.state = previousState
				r.storeStats()
				return Result{}, sleepErr
			}
			continue
		}

		newInfo := r.manager.Current()
		observed := normalizeIdentity(newInfo.IP)
		verified := oldIP != "" && observed != "" && oldIP != observed
		if r.verifyEgress {
			identity, err := r.fetchIdentity(ctx)
			if ctxErr := ctx.Err(); ctxErr != nil {
				r.state = previousState
				r.storeStats()
				return Result{}, ctxErr
			}
			if err != nil {
				verified = false
			} else {
				observed = identity
				verified = oldIP != "" && identity != "" && oldIP != identity
			}
		}
		if observed != "" {
			lastObserved = observed
		}

		result := Result{
			OldTunnelID: old.ID,
			NewTunnelID: newInfo.ID,
			OldIP:       oldIP,
			NewIP:       lastObserved,
			Verified:    verified,
			Duration:    r.now().Sub(start),
		}

		if r.verifyEgress && !verified {
			if attempt < maxAttempts {
				if sleepErr := r.sleep(ctx, r.backoff[attempt-1]); sleepErr != nil {
					r.state = previousState
					r.storeStats()
					return Result{}, sleepErr
				}
				continue
			}
			return r.completeRotation(reason, result), nil
		}
		return r.completeRotation(reason, result), nil
	}

	return Result{}, fmt.Errorf("drain failed: %w", lastErr)
}

func (r *Rotator) completeRotation(reason quota.Reason, result Result) Result {
	finished := r.now()
	r.total++
	r.lastRotation = finished
	r.rotations = append(r.rotations, finished)
	r.state = StateActive
	r.storeStats()
	r.logger.Info("rotation",
		"event", "rotation",
		"reason", string(reason),
		"old_ip", result.OldIP,
		"new_ip", result.NewIP,
		"duration_ms", result.Duration.Milliseconds(),
		"verified", result.Verified,
	)
	if r.verifyEgress {
		if result.Verified {
			r.logger.Info("rotation verified",
				"event", "rotation_verified",
				"reason", string(reason),
				"old_ip", result.OldIP,
				"new_ip", result.NewIP,
			)
		} else {
			r.logger.Warn("rotation egress identity unchanged",
				"event", "rotation_ip_unchanged",
				"reason", string(reason),
				"old_ip", result.OldIP,
				"new_ip", result.NewIP,
			)
		}
	}
	return result
}

func (r *Rotator) logRefused(cause string) {
	r.logger.Warn("rotation refused", "event", "rotation_refused", "cause", cause)
}

// RetryAfter reports how long a caller should wait before retrying a Trigger
// that failed with ErrRateLimited or ErrHourlyCap. It returns zero for other
// errors or when no wait is required. It is used by the control server to
// populate the Retry-After header.
func (r *Rotator) RetryAfter(err error) time.Duration {
	switch {
	case errors.Is(err, ErrRateLimited):
		r.sem <- struct{}{}
		defer func() { <-r.sem }()
		if r.minInterval <= 0 || r.lastRotation.IsZero() {
			return 0
		}
		remaining := r.minInterval - r.now().Sub(r.lastRotation)
		if remaining < 0 {
			return 0
		}
		return remaining
	case errors.Is(err, ErrHourlyCap):
		r.sem <- struct{}{}
		defer func() { <-r.sem }()
		now := r.now()
		cutoff := now.Add(-time.Hour)
		var oldest time.Time
		for _, at := range r.rotations {
			if at.Before(cutoff) {
				continue
			}
			if oldest.IsZero() || at.Before(oldest) {
				oldest = at
			}
		}
		if oldest.IsZero() {
			return 0
		}
		remaining := oldest.Add(time.Hour).Sub(now)
		if remaining < 0 {
			return 0
		}
		return remaining
	default:
		return 0
	}
}
