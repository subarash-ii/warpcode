package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"
)

// ErrNotRunning is returned by Client methods when the daemon's control
// socket cannot be reached.
var ErrNotRunning = errors.New("warpcode daemon is not running")

// RateLimitError is returned by Client.Hop when the daemon refuses a rotation
// due to cooldown or the hourly cap.
type RateLimitError struct {
	Code       string
	Message    string
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("%s (retry after %s)", e.Message, e.RetryAfter.Round(time.Second))
	}
	return e.Message
}

// APIError is returned by Client methods for non-2xx responses other than
// rate limiting.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("control API error: HTTP %d (%s)", e.StatusCode, e.Code)
}

// Client talks to a control Server over a Unix socket or Windows named pipe.
type Client struct {
	socketPath string
	httpClient *http.Client
}

// NewClient returns a control Client for the given socket or pipe path.
func NewClient(socketPath string) *Client {
	return &Client{
		socketPath: socketPath,
		httpClient: &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return dialControl(ctx, socketPath)
				},
			},
		},
	}
}

// Status fetches the current daemon status snapshot.
func (c *Client) Status(ctx context.Context) (Status, error) {
	var status Status
	if err := c.do(ctx, http.MethodGet, "/status", &status); err != nil {
		return Status{}, err
	}
	return status, nil
}

// Hop asks the daemon to perform a manual rotation and waits for its result.
func (c *Client) Hop(ctx context.Context) (HopResponse, error) {
	var resp HopResponse
	if err := c.do(ctx, http.MethodPost, "/hop", &resp); err != nil {
		return HopResponse{}, err
	}
	if !resp.OK {
		return HopResponse{}, errors.New("control: hop response was not ok")
	}
	return resp, nil
}

// Healthz checks whether the daemon and its watcher are healthy.
func (c *Client) Healthz(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, "/healthz", nil)
}

func (c *Client) do(ctx context.Context, method, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, "http://warpcode"+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("%w (control socket %s: %v)", ErrNotRunning, c.socketPath, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read control response: %w", err)
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		return rateLimitError(resp.Header.Get("Retry-After"), body)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errResp ErrorResponse
		if json.Unmarshal(body, &errResp) == nil && errResp.Message != "" {
			return &APIError{StatusCode: resp.StatusCode, Code: errResp.Error, Message: errResp.Message}
		}
		return &APIError{StatusCode: resp.StatusCode}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode control response: %w", err)
	}
	return nil
}

func rateLimitError(retryAfterHeader string, body []byte) error {
	var errResp ErrorResponse
	_ = json.Unmarshal(body, &errResp)
	message := errResp.Message
	if message == "" {
		message = "rotation refused: rate limited"
	}
	var retryAfter time.Duration
	if seconds, err := strconv.Atoi(retryAfterHeader); err == nil && seconds > 0 {
		retryAfter = time.Duration(seconds) * time.Second
	} else if errResp.RetryAfterSeconds > 0 {
		retryAfter = time.Duration(errResp.RetryAfterSeconds) * time.Second
	}
	code := errResp.Error
	if code == "" {
		code = CodeRateLimited
	}
	return &RateLimitError{Code: code, Message: message, RetryAfter: retryAfter}
}
