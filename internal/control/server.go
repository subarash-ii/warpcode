// Package control serves the local control API over a Unix socket or named pipe.
package control

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/subarash-ii/warpcode/internal/quota"
	"github.com/subarash-ii/warpcode/internal/rotator"
	"github.com/subarash-ii/warpcode/internal/warp"
)

// Error codes returned in ErrorResponse.Code.
const (
	CodeRateLimited = "rate_limited"
	CodeHourlyCap   = "hourly_cap"
	CodeFailed      = "failed"
	CodeInternal    = "internal"
)

// Status is the JSON snapshot returned by GET /status.
type Status struct {
	RotationsTotal    uint64        `json:"rotations_total"`
	RotationsLastHour uint64        `json:"rotations_last_hour"`
	Failures          uint64        `json:"failures"`
	LastRotationAt    time.Time     `json:"last_rotation_at"`
	State             rotator.State `json:"state"`
	TunnelID          string        `json:"tunnel_id"`
	IP                string        `json:"ip"`
	Uptime            string        `json:"uptime"`
	WatcherHealthy    bool          `json:"watcher_healthy"`
}

// HopResult is the rotation result returned by POST /hop.
type HopResult struct {
	OldTunnelID string `json:"old_tunnel_id"`
	NewTunnelID string `json:"new_tunnel_id"`
	OldIP       string `json:"old_ip"`
	NewIP       string `json:"new_ip"`
	Verified    bool   `json:"verified"`
	DurationMS  int64  `json:"duration_ms"`
}

// HopResponse is the JSON body returned by a successful POST /hop.
type HopResponse struct {
	OK     bool       `json:"ok"`
	Result *HopResult `json:"result,omitempty"`
}

// ErrorResponse is the JSON body returned for non-2xx responses.
type ErrorResponse struct {
	OK                bool   `json:"ok"`
	Error             string `json:"error"`
	Message           string `json:"message"`
	RetryAfterSeconds int    `json:"retry_after_seconds,omitempty"`
}

// Options configures a control Server. SocketPath, Controller, and Manager
// are required. Now defaults to time.Now, WatcherHealthy defaults to true,
// and Logger defaults to slog.Default.
type Options struct {
	SocketPath     string
	Controller     rotator.Controller
	Manager        warp.Manager
	WatcherHealthy func() bool
	MinInterval    time.Duration
	Now            func() time.Time
	Logger         *slog.Logger
}

// Server serves the local control API over a Unix domain socket or Windows
// named pipe.
type Server struct {
	socketPath     string
	controller     rotator.Controller
	manager        warp.Manager
	watcherHealthy func() bool
	minInterval    time.Duration
	now            func() time.Time
	logger         *slog.Logger
	start          time.Time
	mux            *http.ServeMux
}

// New validates opts and constructs a control Server.
func New(opts Options) (*Server, error) {
	if opts.SocketPath == "" {
		return nil, errors.New("control: SocketPath is required")
	}
	if opts.Controller == nil {
		return nil, errors.New("control: Controller is required")
	}
	if opts.Manager == nil {
		return nil, errors.New("control: Manager is required")
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	healthy := opts.WatcherHealthy
	if healthy == nil {
		healthy = func() bool { return true }
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	s := &Server{
		socketPath:     opts.SocketPath,
		controller:     opts.Controller,
		manager:        opts.Manager,
		watcherHealthy: healthy,
		minInterval:    opts.MinInterval,
		now:            now,
		logger:         logger,
		start:          now(),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/status", s.handleStatus)
	mux.HandleFunc("/hop", s.handleHop)
	mux.HandleFunc("/healthz", s.handleHealthz)
	s.mux = mux
	return s, nil
}

// Listen binds the control socket or named pipe, cleaning up a stale Unix
// socket when necessary.
func (s *Server) Listen() (net.Listener, error) {
	return listenControl(s.socketPath)
}

// Serve serves HTTP on ln until ctx is canceled or the listener fails. It
// shuts down gracefully on cancellation and returns nil.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           s.mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Serve(ln)
	}()

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			_ = srv.Close()
		}
		err := <-errCh
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", 0)
		return
	}
	stats := s.controller.Stats()
	info := s.manager.Current()
	status := Status{
		RotationsTotal:    stats.RotationsTotal,
		RotationsLastHour: stats.RotationsLastHour,
		Failures:          stats.Failures,
		LastRotationAt:    stats.LastRotationAt,
		State:             stats.State,
		TunnelID:          info.ID,
		IP:                info.IP,
		Uptime:            s.now().Sub(s.start).Round(time.Second).String(),
		WatcherHealthy:    s.watcherHealthy(),
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleHop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", 0)
		return
	}
	res, err := s.controller.Trigger(r.Context(), quota.ReasonManual)
	if err != nil {
		switch {
		case errors.Is(err, rotator.ErrRateLimited):
			s.writeRateLimited(w, CodeRateLimited, err)
		case errors.Is(err, rotator.ErrHourlyCap):
			s.writeRateLimited(w, CodeHourlyCap, err)
		case errors.Is(err, rotator.ErrFailed):
			writeError(w, http.StatusConflict, CodeFailed, err.Error(), 0)
		default:
			writeError(w, http.StatusInternalServerError, CodeInternal, err.Error(), 0)
		}
		return
	}
	writeJSON(w, http.StatusOK, HopResponse{
		OK: true,
		Result: &HopResult{
			OldTunnelID: res.OldTunnelID,
			NewTunnelID: res.NewTunnelID,
			OldIP:       res.OldIP,
			NewIP:       res.NewIP,
			Verified:    res.Verified,
			DurationMS:  res.Duration.Milliseconds(),
		},
	})
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", 0)
		return
	}
	if !s.watcherHealthy() {
		writeError(w, http.StatusServiceUnavailable, "watcher_unhealthy", "watcher is not running", 0)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) writeRateLimited(w http.ResponseWriter, code string, err error) {
	retryAfter := s.retryAfter(err)
	seconds := int(math.Ceil(retryAfter.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	writeError(w, http.StatusTooManyRequests, code, err.Error(), seconds)
}

func (s *Server) retryAfter(err error) time.Duration {
	type retryAfterer interface {
		RetryAfter(error) time.Duration
	}
	if provider, ok := s.controller.(retryAfterer); ok {
		if d := provider.RetryAfter(err); d > 0 {
			return d
		}
	}
	if errors.Is(err, rotator.ErrRateLimited) && s.minInterval > 0 {
		stats := s.controller.Stats()
		if !stats.LastRotationAt.IsZero() {
			if d := s.minInterval - s.now().Sub(stats.LastRotationAt); d > 0 {
				return d
			}
		}
	}
	if errors.Is(err, rotator.ErrHourlyCap) {
		return time.Hour
	}
	return 0
}

func writeError(w http.ResponseWriter, status int, code, message string, retryAfterSeconds int) {
	writeJSON(w, status, ErrorResponse{
		OK:                false,
		Error:             code,
		Message:           message,
		RetryAfterSeconds: retryAfterSeconds,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// SocketPath returns the resolved control socket path for diagnostics.
func (s *Server) SocketPath() string {
	return s.socketPath
}
