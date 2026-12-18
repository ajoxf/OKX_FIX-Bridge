package okx

import (
	"context"
	"errors"
	"time"

	"golang.org/x/time/rate"
)

// WindowLimiter returns a token bucket that never lets more than n events
// through in any window of length w: a burst of n/2 plus a refill of the
// rest per w (burst + rate*w = n). A plain bucket with burst n and rate n/w
// would allow up to 2n in one window.
func WindowLimiter(n int, w time.Duration) *rate.Limiter {
	if n < 2 {
		n = 2
	}
	burst := n / 2
	return rate.NewLimiter(rate.Limit(float64(n-burst)/w.Seconds()), burst)
}

// connectLimiter enforces OKX's 3 new WebSocket connections per second per
// IP across every feed and order link of this process.
var connectLimiter = WindowLimiter(3, time.Second)

func waitConnect(ctx context.Context) error {
	if err := connectLimiter.Wait(ctx); err != nil {
		return err
	}
	return nil
}

// ErrSubscribeRate is returned when a connection would exceed OKX's limit of
// 480 subscribe/unsubscribe/login operations per hour.
var ErrSubscribeRate = errors.New("okx: subscribe rate limit (480 ops/hour/connection) reached")

func newSubscribeLimiter() *rate.Limiter { return WindowLimiter(480, time.Hour) }
