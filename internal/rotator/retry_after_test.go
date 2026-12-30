package rotator

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/subarash-ii/warpcode/internal/quota"
)

func TestRetryAfterCooldownRemaining(t *testing.T) {
	h := newTestHarness(t, nil)

	_, err := h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.NoError(t, err)

	h.clock.Advance(3 * time.Minute)
	require.Equal(t, 7*time.Minute, h.rotator.RetryAfter(ErrRateLimited))

	h.clock.Advance(7 * time.Minute)
	require.LessOrEqual(t, h.rotator.RetryAfter(ErrRateLimited), time.Duration(0))
}

func TestRetryAfterHourlyCapReset(t *testing.T) {
	h := newTestHarness(t, func(o *Options) {
		o.MinInterval = 0
		o.MaxPerHour = 2
	})

	_, err := h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.NoError(t, err)
	h.clock.Advance(10 * time.Minute)
	_, err = h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.NoError(t, err)

	h.clock.Advance(5 * time.Minute)
	_, err = h.rotator.Trigger(context.Background(), quota.ReasonManual)
	require.ErrorIs(t, err, ErrHourlyCap)
	require.Equal(t, 45*time.Minute, h.rotator.RetryAfter(ErrHourlyCap))
}

func TestRetryAfterUnknownError(t *testing.T) {
	h := newTestHarness(t, nil)
	require.Equal(t, time.Duration(0), h.rotator.RetryAfter(errors.New("other")))
}
