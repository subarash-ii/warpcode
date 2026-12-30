package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/subarash-ii/warpcode/internal/quota"
	"github.com/subarash-ii/warpcode/internal/rotator"
	"github.com/subarash-ii/warpcode/internal/warp"
)

var pipeSeq atomic.Uint64

func testSocketPath(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return fmt.Sprintf(`\\.\pipe\warpcode-test-%d-%d`, os.Getpid(), pipeSeq.Add(1))
	}
	// Unix domain socket paths are limited to ~100 bytes, so use a short
	// directory instead of t.TempDir() which can be long on some systems.
	dir, err := os.MkdirTemp("", "wc")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "c.sock")
}

type fakeController struct {
	mu         sync.Mutex
	stats      rotator.Stats
	result     rotator.Result
	err        error
	retryAfter time.Duration
	reasons    []quota.Reason
}

func (f *fakeController) Trigger(_ context.Context, reason quota.Reason) (rotator.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reasons = append(f.reasons, reason)
	return f.result, f.err
}

func (f *fakeController) Stats() rotator.Stats {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stats
}

func (f *fakeController) RetryAfter(error) time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.retryAfter
}

func (f *fakeController) triggers() []quota.Reason {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]quota.Reason, len(f.reasons))
	copy(out, f.reasons)
	return out
}

type fakeManager struct {
	current warp.TunnelInfo
}

func (f *fakeManager) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeManager) Current() warp.TunnelInfo { return f.current }

func (f *fakeManager) Drain(context.Context, string) error { return nil }

func (f *fakeManager) Health(context.Context) error { return nil }

func startTestServer(t *testing.T, mutate func(*Options)) (*Options, *Server, string) {
	t.Helper()
	opts := &Options{
		SocketPath:  testSocketPath(t),
		Controller:  &fakeController{},
		Manager:     &fakeManager{},
		MinInterval: 10 * time.Minute,
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if mutate != nil {
		mutate(opts)
	}
	srv, err := New(*opts)
	require.NoError(t, err)
	ln, err := srv.Listen()
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.Serve(ctx, ln)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-serveDone:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("control server did not stop after context cancellation")
		}
	})
	return opts, srv, opts.SocketPath
}

func rawClient(socketPath string) *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialControl(ctx, socketPath)
			},
		},
	}
}

func TestStatusReturnsStatsTunnelAndWatcherHealth(t *testing.T) {
	rotationAt := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	stats := rotator.Stats{
		RotationsTotal:    7,
		RotationsLastHour: 2,
		Failures:          1,
		LastRotationAt:    rotationAt,
		State:             rotator.StateActive,
	}
	ctrl := &fakeController{stats: stats}
	mgr := &fakeManager{current: warp.TunnelInfo{ID: "raw#9", IP: "2a09:bac5:5929:52d::/64", Healthy: true}}
	opts, _, path := startTestServer(t, func(o *Options) {
		o.Controller = ctrl
		o.Manager = mgr
		o.WatcherHealthy = func() bool { return true }
		o.Now = func() time.Time { return time.Now() }
	})

	req, err := http.NewRequest(http.MethodGet, "http://control/status", nil)
	require.NoError(t, err)
	resp, err := rawClient(path).Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, resp.Header.Get("Content-Type"), "application/json")

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	for _, key := range []string{
		"rotations_total", "rotations_last_hour", "failures",
		"last_rotation_at", "state", "tunnel_id", "ip", "uptime", "watcher_healthy",
	} {
		require.Contains(t, string(body), `"`+key+`"`, "status JSON missing %q: %s", key, body)
	}

	var got Status
	require.NoError(t, json.Unmarshal(body, &got))
	require.Equal(t, uint64(7), got.RotationsTotal)
	require.Equal(t, uint64(2), got.RotationsLastHour)
	require.Equal(t, uint64(1), got.Failures)
	require.True(t, got.LastRotationAt.Equal(rotationAt))
	require.Equal(t, rotator.StateActive, got.State)
	require.Equal(t, "raw#9", got.TunnelID)
	require.Equal(t, "2a09:bac5:5929:52d::/64", got.IP)
	require.NotEmpty(t, got.Uptime)
	require.True(t, got.WatcherHealthy)
	require.NotNil(t, opts)
}

func TestHopInvokesControllerTriggerAndReturnsResult(t *testing.T) {
	ctrl := &fakeController{
		result: rotator.Result{
			OldTunnelID: "raw#1",
			NewTunnelID: "raw#2",
			OldIP:       "2a09:bac1:7500:28::/64",
			NewIP:       "2a09:bac5:5929:52d::/64",
			Verified:    true,
			Duration:    1500 * time.Millisecond,
		},
	}
	_, _, path := startTestServer(t, func(o *Options) {
		o.Controller = ctrl
	})

	client := NewClient(path)
	resp, err := client.Hop(context.Background())
	require.NoError(t, err)
	require.True(t, resp.OK)
	require.NotNil(t, resp.Result)
	require.Equal(t, "raw#1", resp.Result.OldTunnelID)
	require.Equal(t, "raw#2", resp.Result.NewTunnelID)
	require.Equal(t, "2a09:bac1:7500:28::/64", resp.Result.OldIP)
	require.Equal(t, "2a09:bac5:5929:52d::/64", resp.Result.NewIP)
	require.True(t, resp.Result.Verified)
	require.Equal(t, int64(1500), resp.Result.DurationMS)
	require.Equal(t, []quota.Reason{quota.ReasonManual}, ctrl.triggers())
}

func TestHopRateLimitedReturns429WithRetryAfter(t *testing.T) {
	ctrl := &fakeController{
		err:        rotator.ErrRateLimited,
		retryAfter: 3 * time.Minute,
	}
	_, _, path := startTestServer(t, func(o *Options) {
		o.Controller = ctrl
	})

	req, err := http.NewRequest(http.MethodPost, "http://control/hop", nil)
	require.NoError(t, err)
	resp, err := rawClient(path).Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	require.Equal(t, strconv.Itoa(180), resp.Header.Get("Retry-After"))

	var body ErrorResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	require.False(t, body.OK)
	require.Equal(t, "rate_limited", body.Error)
	require.NotEmpty(t, body.Message)
	require.Equal(t, 180, body.RetryAfterSeconds)
}

func TestHopHourlyCapReturns429WithRetryAfter(t *testing.T) {
	ctrl := &fakeController{
		err:        rotator.ErrHourlyCap,
		retryAfter: 20 * time.Minute,
	}
	_, _, path := startTestServer(t, func(o *Options) {
		o.Controller = ctrl
	})

	req, err := http.NewRequest(http.MethodPost, "http://control/hop", nil)
	require.NoError(t, err)
	resp, err := rawClient(path).Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	require.Equal(t, strconv.Itoa(1200), resp.Header.Get("Retry-After"))

	var body ErrorResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	require.False(t, body.OK)
	require.Equal(t, "hourly_cap", body.Error)
	require.Equal(t, 1200, body.RetryAfterSeconds)
}

func TestHopGenericFailureReturns500(t *testing.T) {
	ctrl := &fakeController{err: errors.New("boom")}
	_, _, path := startTestServer(t, func(o *Options) {
		o.Controller = ctrl
	})

	req, err := http.NewRequest(http.MethodPost, "http://control/hop", nil)
	require.NoError(t, err)
	resp, err := rawClient(path).Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

func TestHealthzReflectsWatcherHealth(t *testing.T) {
	var healthy atomic.Bool
	_, _, path := startTestServer(t, func(o *Options) {
		o.WatcherHealthy = healthy.Load
	})
	client := rawClient(path)

	healthy.Store(true)
	req, err := http.NewRequest(http.MethodGet, "http://control/healthz", nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	healthy.Store(false)
	req, err = http.NewRequest(http.MethodGet, "http://control/healthz", nil)
	require.NoError(t, err)
	resp, err = client.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}

func TestRoutesRejectWrongMethod(t *testing.T) {
	_, _, path := startTestServer(t, nil)
	client := rawClient(path)

	for _, tc := range []struct {
		method string
		target string
	}{
		{http.MethodGet, "http://control/hop"},
		{http.MethodPost, "http://control/status"},
		{http.MethodPost, "http://control/healthz"},
	} {
		req, err := http.NewRequest(tc.method, tc.target, nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode, "%s %s", tc.method, tc.target)
	}
}

func TestClientStatusAndHealthz(t *testing.T) {
	ctrl := &fakeController{stats: rotator.Stats{RotationsTotal: 3, State: rotator.StateActive}}
	mgr := &fakeManager{current: warp.TunnelInfo{ID: "raw#4", IP: "203.0.113.7"}}
	_, _, path := startTestServer(t, func(o *Options) {
		o.Controller = ctrl
		o.Manager = mgr
		o.WatcherHealthy = func() bool { return true }
	})

	client := NewClient(path)
	status, err := client.Status(context.Background())
	require.NoError(t, err)
	require.Equal(t, uint64(3), status.RotationsTotal)
	require.Equal(t, "raw#4", status.TunnelID)
	require.Equal(t, "203.0.113.7", status.IP)
	require.True(t, status.WatcherHealthy)
	require.NoError(t, client.Healthz(context.Background()))
}

func TestClientHopReturnsRateLimitErrorWithRetryAfter(t *testing.T) {
	ctrl := &fakeController{err: rotator.ErrRateLimited, retryAfter: 90 * time.Second}
	_, _, path := startTestServer(t, func(o *Options) {
		o.Controller = ctrl
	})

	client := NewClient(path)
	_, err := client.Hop(context.Background())
	require.Error(t, err)
	var rateErr *RateLimitError
	require.ErrorAs(t, err, &rateErr)
	require.Equal(t, "rate_limited", rateErr.Code)
	require.Equal(t, 90*time.Second, rateErr.RetryAfter)
}

func TestClientHopNotRunningWhenNoServer(t *testing.T) {
	client := NewClient(testSocketPath(t))
	_, err := client.Hop(context.Background())
	require.Error(t, err)
	require.ErrorIs(t, err, ErrNotRunning)
}

func TestNewValidatesOptions(t *testing.T) {
	_, err := New(Options{})
	require.Error(t, err)

	_, err = New(Options{SocketPath: "x", Manager: &fakeManager{}})
	require.Error(t, err)

	_, err = New(Options{SocketPath: "x", Controller: &fakeController{}})
	require.Error(t, err)
}

func TestStaleSocketIsUnlinkedAndRebound(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("named pipes are not filesystem sockets")
	}
	path := testSocketPath(t)

	stale, err := net.Listen("unix", path)
	require.NoError(t, err)
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	require.NoError(t, stale.Close())
	old := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(path, old, old))

	_, _, _ = startTestServer(t, func(o *Options) {
		o.SocketPath = path
	})

	fi, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.ModeSocket, fi.Mode()&os.ModeSocket, "expected a rebound unix socket")
}
