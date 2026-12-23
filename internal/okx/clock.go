package okx

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"
)

// Clock is local time corrected to OKX server time. OKX rejects REST
// requests and WS logins whose timestamp is more than 30 s off (50102), and
// expTime is judged by OKX's clock, so every signature and deadline the
// bridge sends uses this clock. A nil *Clock is the local clock.
type Clock struct {
	offset atomic.Int64 // server - local, ns
	synced atomic.Int64 // unix ns of the last successful sync, 0 = never
}

// Now returns the estimated OKX server time.
func (c *Clock) Now() time.Time {
	if c == nil {
		return time.Now()
	}
	return time.Now().Add(time.Duration(c.offset.Load()))
}

// Offset is server time minus local time at the last sync.
func (c *Clock) Offset() time.Duration { return time.Duration(c.offset.Load()) }

// LastSync is when the clock was last synced (zero if never).
func (c *Clock) LastSync() time.Time {
	if n := c.synced.Load(); n != 0 {
		return time.Unix(0, n)
	}
	return time.Time{}
}

// Set sets the offset directly (tests).
func (c *Clock) Set(off time.Duration) {
	c.offset.Store(int64(off))
	c.synced.Store(time.Now().UnixNano())
}

// Sync measures the offset with GET /api/v5/public/time, taking the server
// time as of the middle of the round trip. A round trip slower than 5 s is
// not used (the error bound would be too wide).
func (c *Clock) Sync(ctx context.Context, rc *RESTClient) (time.Duration, error) {
	t0 := time.Now()
	server, err := rc.ServerTime(ctx)
	t1 := time.Now()
	if err != nil {
		return 0, err
	}
	rtt := t1.Sub(t0)
	if rtt > 5*time.Second {
		return 0, fmt.Errorf("okx server time: round trip %s too slow to sync", rtt)
	}
	off := server.Sub(t0.Add(rtt / 2))
	c.Set(off)
	return off, nil
}

// ServerTime returns OKX's clock (GET /api/v5/public/time).
func (c *RESTClient) ServerTime(ctx context.Context) (time.Time, error) {
	raw, err := c.getPublic(ctx, "/api/v5/public/time", nil)
	if err != nil {
		return time.Time{}, err
	}
	var rows []struct {
		Ts string `json:"ts"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil || len(rows) == 0 {
		return time.Time{}, fmt.Errorf("okx server time: bad response %s", raw)
	}
	ms, err := strconv.ParseInt(rows[0].Ts, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("okx server time: %v", err)
	}
	return time.UnixMilli(ms), nil
}
