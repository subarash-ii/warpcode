package rotator

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/subarash-ii/warpcode/internal/quota"
)

type traceServer struct {
	server *httptest.Server
	calls  atomic.Int32
	mu     sync.Mutex
	bodies []string
}

func newTraceServer(t *testing.T, bodies ...string) *traceServer {
	t.Helper()
	ts := &traceServer{bodies: bodies}
	ts.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		call := int(ts.calls.Add(1)) - 1
		ts.mu.Lock()
		body := ts.bodies[len(ts.bodies)-1]
		if call < len(ts.bodies) {
			body = ts.bodies[call]
		}
		ts.mu.Unlock()
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(ts.server.Close)
	return ts
}

func (ts *traceServer) URL() string { return ts.server.URL }
func (ts *traceServer) Calls() int  { return int(ts.calls.Load()) }

func directDial(ctx context.Context, network, addr string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, network, addr)
}

func newVerifyHarness(t *testing.T, trace *traceServer, mutate func(*Options)) *testHarness {
	t.Helper()
	h := newTestHarness(t, func(o *Options) {
		o.VerifyEgress = true
		o.VerifyURL = trace.URL()
		if mutate != nil {
			mutate(o)
		}
	})
	h.manager.dialFn = directDial
	return h
}

func TestTriggerVerifiedIPv6PrefixChange(t *testing.T) {
	trace := newTraceServer(t, "ip=2a09:bac1:7500:28::84:a1\nwarp=on\n")
	h := newVerifyHarness(t, trace, nil)
	h.manager.info.IP = "2a09:bac5:592c:52d::84:85"
	h.manager.drainIP = []string{"2a09:bac1:7500:28::84:a1"}

	res, err := h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.NoError(t, err)
	require.True(t, res.Verified)
	require.Equal(t, "2a09:bac5:592c:52d::/64", res.OldIP)
	require.Equal(t, "2a09:bac1:7500:28::/64", res.NewIP)
	require.Equal(t, 1, h.manager.DrainCalls())
	require.Equal(t, 1, trace.Calls())
}

func TestTriggerRetriesUntilVerifiedIPv6Change(t *testing.T) {
	same := "ip=2a09:bac5:592c:52d::84:99\nwarp=on\n"
	changed := "ip=2a09:bac1:7500:28::84:a1\nwarp=on\n"
	trace := newTraceServer(t, same, same, changed)
	h := newVerifyHarness(t, trace, nil)
	h.manager.info.IP = "2a09:bac5:592c:52d::84:85"

	res, err := h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.NoError(t, err)
	require.True(t, res.Verified)
	require.Equal(t, "2a09:bac5:592c:52d::/64", res.OldIP)
	require.Equal(t, "2a09:bac1:7500:28::/64", res.NewIP)
	require.Equal(t, 3, h.manager.DrainCalls())
	require.Equal(t, 3, trace.Calls())
	require.Equal(t, []time.Duration{2 * time.Second, 8 * time.Second}, h.sleeper.Slept())
	require.Equal(t, StateActive, h.rotator.Stats().State)
}

func TestTriggerUnverifiedAfterThreeAttemptsWarnsAndStaysActive(t *testing.T) {
	same := "ip=2a09:bac5:592c:52d::84:99\nwarp=on\n"
	trace := newTraceServer(t, same, same, same)
	h := newVerifyHarness(t, trace, nil)
	h.manager.info.IP = "2a09:bac5:592c:52d::84:85"

	res, err := h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.NoError(t, err)
	require.False(t, res.Verified)
	require.Equal(t, "2a09:bac5:592c:52d::/64", res.OldIP)
	require.Equal(t, "2a09:bac5:592c:52d::/64", res.NewIP)
	require.Equal(t, 3, h.manager.DrainCalls())
	require.Equal(t, 3, trace.Calls())
	require.Equal(t, []time.Duration{2 * time.Second, 8 * time.Second}, h.sleeper.Slept())
	require.Equal(t, StateActive, h.rotator.Stats().State)
	require.Equal(t, uint64(1), h.rotator.Stats().RotationsTotal)

	lines := decodeLogLines(t, h.logs.String())
	var found bool
	for _, line := range lines {
		if line["event"] == "rotation_ip_unchanged" {
			found = true
			require.Equal(t, "WARN", line["level"])
			require.Equal(t, "2a09:bac5:592c:52d::/64", line["old_ip"])
			require.Equal(t, "2a09:bac5:592c:52d::/64", line["new_ip"])
		}
	}
	require.True(t, found, "expected rotation_ip_unchanged warning")
}

func TestTriggerRetriesOnWarpOffAndMissingIP(t *testing.T) {
	changed := "ip=2a09:bac1:7500:28::84:a1\nwarp=on\n"
	trace := newTraceServer(t,
		"ip=2a09:bac1:7500:28::84:a1\nwarp=off\n",
		"warp=on\n",
		changed,
	)
	h := newVerifyHarness(t, trace, nil)
	h.manager.info.IP = "2a09:bac5:592c:52d::84:85"

	res, err := h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.NoError(t, err)
	require.True(t, res.Verified)
	require.Equal(t, "2a09:bac1:7500:28::/64", res.NewIP)
	require.Equal(t, 3, h.manager.DrainCalls())
	require.Equal(t, 3, trace.Calls())
}

func TestTriggerRejectsInvalidIPInTrace(t *testing.T) {
	trace := newTraceServer(t, "ip=not-an-ip\nwarp=on\n")
	h := newVerifyHarness(t, trace, nil)
	h.manager.info.IP = "203.0.113.10"

	res, err := h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.NoError(t, err)
	require.False(t, res.Verified)
	require.Equal(t, 3, h.manager.DrainCalls())
	require.Equal(t, StateActive, h.rotator.Stats().State)
}

func TestTriggerVerifiesIPv4AddressesInFull(t *testing.T) {
	trace := newTraceServer(t, "ip=198.51.100.20\nwarp=on\n")
	h := newVerifyHarness(t, trace, nil)
	h.manager.info.IP = "203.0.113.10"

	res, err := h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.NoError(t, err)
	require.True(t, res.Verified)
	require.Equal(t, "203.0.113.10", res.OldIP)
	require.Equal(t, "198.51.100.20", res.NewIP)
	require.Equal(t, 1, h.manager.DrainCalls())
}

func TestTriggerLogsVerifiedRotation(t *testing.T) {
	trace := newTraceServer(t, "ip=2a09:bac1:7500:28::84:a1\nwarp=on\n")
	h := newVerifyHarness(t, trace, nil)
	h.manager.info.IP = "2a09:bac5:592c:52d::84:85"

	_, err := h.rotator.Trigger(context.Background(), quota.ReasonLogMatch)
	require.NoError(t, err)

	lines := decodeLogLines(t, h.logs.String())
	var sawRotation, sawVerified bool
	for _, line := range lines {
		switch line["event"] {
		case "rotation":
			sawRotation = true
			require.Equal(t, true, line["verified"])
			require.Equal(t, "2a09:bac5:592c:52d::/64", line["old_ip"])
			require.Equal(t, "2a09:bac1:7500:28::/64", line["new_ip"])
		case "rotation_verified":
			sawVerified = true
		}
	}
	require.True(t, sawRotation)
	require.True(t, sawVerified)
}

func TestNewRejectsVerifyEgressWithoutURL(t *testing.T) {
	_, err := New(Options{
		Manager:      newFakeManager(),
		MaxPerHour:   1,
		Backoff:      []time.Duration{time.Second},
		VerifyEgress: true,
	})
	require.Error(t, err)
}

func decodeLogLines(t *testing.T, raw string) []map[string]any {
	t.Helper()
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, "\n")
	out := make([]map[string]any, 0, len(parts))
	for _, part := range parts {
		var line map[string]any
		require.NoError(t, json.Unmarshal([]byte(part), &line))
		out = append(out, line)
	}
	return out
}
