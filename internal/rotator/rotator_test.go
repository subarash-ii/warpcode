package rotator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/subarash-ii/warpcode/internal/quota"
	"github.com/subarash-ii/warpcode/internal/warp"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type fakeManager struct {
	mu       sync.Mutex
	info     warp.TunnelInfo
	drainErr []error
	drainIP  []string
	calls    int
	onDrain  func(ctx context.Context, id string)
	dialFn   func(ctx context.Context, network, addr string) (net.Conn, error)
}

func newFakeManager() *fakeManager {
	return &fakeManager{
		info: warp.TunnelInfo{
			ID:      "tunnel-0",
			IP:      "203.0.113.10",
			Since:   time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC),
			Healthy: true,
		},
	}
}

func (f *fakeManager) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	f.mu.Lock()
	fn := f.dialFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, network, addr)
	}
	return nil, errors.New("not used")
}

func (f *fakeManager) Current() warp.TunnelInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.info
}

func (f *fakeManager) Drain(ctx context.Context, id string) error {
	f.mu.Lock()
	call := f.calls
	f.calls++
	hook := f.onDrain
	var err error
	if call < len(f.drainErr) {
		err = f.drainErr[call]
	}
	var newIP string
	if call < len(f.drainIP) {
		newIP = f.drainIP[call]
	}
	f.mu.Unlock()

	if hook != nil {
		hook(ctx, id)
	}
	if err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.info.ID = "tunnel-" + strconv.Itoa(f.calls)
	if newIP != "" {
		f.info.IP = newIP
	}
	f.info.Healthy = true
	return nil
}

func (f *fakeManager) Health(context.Context) error { return nil }

func (f *fakeManager) DrainCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type fakeSleeper struct {
	mu    sync.Mutex
	slept []time.Duration
	err   error
	clock *fakeClock
}

func (s *fakeSleeper) Sleep(ctx context.Context, d time.Duration) error {
	s.mu.Lock()
	s.slept = append(s.slept, d)
	err := s.err
	clock := s.clock
	s.mu.Unlock()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if clock != nil {
		clock.Advance(d)
	}
	return err
}

func (s *fakeSleeper) Slept() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]time.Duration, len(s.slept))
	copy(out, s.slept)
	return out
}

type testHarness struct {
	rotator *Rotator
	manager *fakeManager
	clock   *fakeClock
	sleeper *fakeSleeper
	logs    *bytes.Buffer
}

func newTestHarness(t *testing.T, mutate func(*Options)) *testHarness {
	t.Helper()
	clock := newFakeClock()
	sleeper := &fakeSleeper{clock: clock}
	manager := newFakeManager()
	var logs bytes.Buffer
	opts := Options{
		Manager:     manager,
		MinInterval: 10 * time.Minute,
		MaxPerHour:  6,
		Backoff:     []time.Duration{2 * time.Second, 8 * time.Second, 32 * time.Second},
		Now:         clock.Now,
		Sleep:       sleeper.Sleep,
		Logger:      slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	if mutate != nil {
		mutate(&opts)
	}
	r, err := New(opts)
	require.NoError(t, err)
	return &testHarness{rotator: r, manager: manager, clock: clock, sleeper: sleeper, logs: &logs}
}

func TestTriggerWithinCooldownReturnsErrRateLimited(t *testing.T) {
	h := newTestHarness(t, nil)

	_, err := h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.NoError(t, err)

	h.clock.Advance(5 * time.Minute)
	_, err = h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.ErrorIs(t, err, ErrRateLimited)
	require.Equal(t, 1, h.manager.DrainCalls(), "Drain must not be called while cooldown is active")

	stats := h.rotator.Stats()
	require.Equal(t, uint64(1), stats.RotationsTotal)
	require.Equal(t, StateActive, stats.State)
}

func TestTriggerAtCooldownBoundaryIsAllowed(t *testing.T) {
	h := newTestHarness(t, nil)

	_, err := h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.NoError(t, err)

	h.clock.Advance(10 * time.Minute)
	_, err = h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.NoError(t, err)
	require.Equal(t, 2, h.manager.DrainCalls())
}

func TestTriggerAboveHourlyCapReturnsErrHourlyCap(t *testing.T) {
	h := newTestHarness(t, func(o *Options) {
		o.MinInterval = 0
		o.MaxPerHour = 2
	})

	for i := 0; i < 2; i++ {
		_, err := h.rotator.Trigger(context.Background(), quota.ReasonManual)
		require.NoError(t, err)
		h.clock.Advance(time.Minute)
	}

	_, err := h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.ErrorIs(t, err, ErrHourlyCap)
	require.Equal(t, 2, h.manager.DrainCalls(), "Drain must not be called above the hourly cap")

	stats := h.rotator.Stats()
	require.Equal(t, uint64(2), stats.RotationsTotal)
	require.Equal(t, uint64(2), stats.RotationsLastHour)
	require.Equal(t, StateActive, stats.State)
}

func TestHourlyWindowExpires(t *testing.T) {
	h := newTestHarness(t, func(o *Options) {
		o.MinInterval = 0
		o.MaxPerHour = 1
	})

	_, err := h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.NoError(t, err)

	_, err = h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.ErrorIs(t, err, ErrHourlyCap)

	h.clock.Advance(time.Hour + time.Second)
	_, err = h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.NoError(t, err)
	require.Equal(t, 2, h.manager.DrainCalls())
	require.Equal(t, uint64(2), h.rotator.Stats().RotationsTotal)
	require.Equal(t, uint64(1), h.rotator.Stats().RotationsLastHour)
}

func TestDrainFailsTwiceThenSucceedsAfterBackoff(t *testing.T) {
	h := newTestHarness(t, nil)
	h.manager.drainErr = []error{errors.New("first"), errors.New("second"), nil}
	h.manager.drainIP = []string{"", "", "198.51.100.20"}

	res, err := h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.NoError(t, err)
	require.Equal(t, 3, h.manager.DrainCalls())
	require.Equal(t, []time.Duration{2 * time.Second, 8 * time.Second}, h.sleeper.Slept())

	require.Equal(t, "tunnel-0", res.OldTunnelID)
	require.Equal(t, "tunnel-3", res.NewTunnelID)
	require.Equal(t, "203.0.113.10", res.OldIP)
	require.Equal(t, "198.51.100.20", res.NewIP)
	require.True(t, res.Verified)

	stats := h.rotator.Stats()
	require.Equal(t, uint64(2), stats.Failures)
	require.Equal(t, uint64(1), stats.RotationsTotal)
	require.Equal(t, StateActive, stats.State)
	require.Equal(t, h.clock.Now(), stats.LastRotationAt)
}

func TestThirdConsecutiveDrainFailureEntersFailed(t *testing.T) {
	h := newTestHarness(t, nil)
	h.manager.drainErr = []error{errors.New("first"), errors.New("second"), errors.New("third")}

	_, err := h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.Error(t, err)
	require.ErrorContains(t, err, "third")
	require.Equal(t, 3, h.manager.DrainCalls())
	require.Equal(t, []time.Duration{2 * time.Second, 8 * time.Second}, h.sleeper.Slept())

	stats := h.rotator.Stats()
	require.Equal(t, uint64(3), stats.Failures)
	require.Equal(t, uint64(0), stats.RotationsTotal)
	require.Equal(t, StateFailed, stats.State)

	_, err = h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.ErrorIs(t, err, ErrFailed)
	require.Equal(t, 3, h.manager.DrainCalls(), "failed controller must not call Drain again")
}

func TestTriggerReturnsResultWithDuration(t *testing.T) {
	h := newTestHarness(t, nil)
	h.manager.drainIP = []string{"198.51.100.20"}
	h.manager.onDrain = func(context.Context, string) {
		h.clock.Advance(1500 * time.Millisecond)
	}

	res, err := h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.NoError(t, err)
	require.Equal(t, 1500*time.Millisecond, res.Duration)
	require.Equal(t, "tunnel-0", res.OldTunnelID)
	require.Equal(t, "tunnel-1", res.NewTunnelID)
	require.Equal(t, "203.0.113.10", res.OldIP)
	require.Equal(t, "198.51.100.20", res.NewIP)
	require.True(t, res.Verified)
}

func TestUnchangedIPIsNotVerified(t *testing.T) {
	h := newTestHarness(t, nil)
	h.manager.drainIP = []string{"203.0.113.10"}

	res, err := h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.NoError(t, err)
	require.False(t, res.Verified)
}

func TestStatsReportsDrainingDuringDrain(t *testing.T) {
	h := newTestHarness(t, nil)
	var during State
	h.manager.onDrain = func(context.Context, string) {
		during = h.rotator.Stats().State
	}

	_, err := h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.NoError(t, err)
	require.Equal(t, StateDraining, during)
	require.Equal(t, StateActive, h.rotator.Stats().State)
}

func TestInitialStatsAreIdle(t *testing.T) {
	h := newTestHarness(t, nil)
	stats := h.rotator.Stats()
	require.Equal(t, StateIdle, stats.State)
	require.Zero(t, stats.RotationsTotal)
	require.Zero(t, stats.RotationsLastHour)
	require.Zero(t, stats.Failures)
	require.True(t, stats.LastRotationAt.IsZero())
}

func TestRotationAndRefusalAreLogged(t *testing.T) {
	h := newTestHarness(t, nil)
	h.manager.drainIP = []string{"198.51.100.20"}

	_, err := h.rotator.Trigger(context.Background(), quota.ReasonLogMatch)
	require.NoError(t, err)
	_, err = h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.ErrorIs(t, err, ErrRateLimited)

	lines := strings.Split(strings.TrimSpace(h.logs.String()), "\n")
	require.Len(t, lines, 2)

	var rotation map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &rotation))
	require.Equal(t, "rotation", rotation["event"])
	require.Equal(t, "log_match", rotation["reason"])
	require.Equal(t, "203.0.113.10", rotation["old_ip"])
	require.Equal(t, "198.51.100.20", rotation["new_ip"])
	require.Equal(t, true, rotation["verified"])
	require.Contains(t, rotation, "duration_ms")

	var refused map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &refused))
	require.Equal(t, "rotation_refused", refused["event"])
	require.Equal(t, "cooldown", refused["cause"])
}

func TestConcurrentTriggersSerialize(t *testing.T) {
	h := newTestHarness(t, func(o *Options) {
		o.MinInterval = 0
		o.MaxPerHour = 10
	})

	const n = 5
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := h.rotator.Trigger(context.Background(), quota.ReasonManual)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	require.Equal(t, n, h.manager.DrainCalls())
	stats := h.rotator.Stats()
	require.Equal(t, uint64(n), stats.RotationsTotal)
	require.Equal(t, StateActive, stats.State)
}

func TestTriggerReturnsContextErrorDuringBackoff(t *testing.T) {
	h := newTestHarness(t, nil)
	h.manager.drainErr = []error{errors.New("first"), errors.New("second"), errors.New("third")}
	h.sleeper.err = context.Canceled

	_, err := h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, h.manager.DrainCalls())
	require.NotEqual(t, StateFailed, h.rotator.Stats().State)
}

func TestNewRejectsInvalidOptions(t *testing.T) {
	_, err := New(Options{})
	require.Error(t, err)

	_, err = New(Options{Manager: newFakeManager(), MaxPerHour: 0})
	require.Error(t, err)
}
