package bridge

import (
	"context"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

// spotFees holds each account's OKX spot fee rates, read at start and every
// hour; the order path only reads this cache (no REST call per order).
type spotFees struct {
	mu sync.RWMutex
	m  map[string]okx.SpotFees
}

func (f *spotFees) get(acct string, spec okx.InstrumentSpec) (decimal.Decimal, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	v, ok := f.m[acct]
	if !ok {
		return decimal.Zero, false
	}
	return v.Taker(spec.FeeGroup), true
}

func (f *spotFees) set(acct string, v okx.SpotFees) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.m == nil {
		f.m = map[string]okx.SpotFees{}
	}
	f.m[acct] = v
}

// refreshSpotFees reads one account's spot fee rates; on failure the last
// known rates are kept (or spot buys wait until the first read succeeds).
func (b *Bridge) refreshSpotFees(ctx context.Context, acct string) error {
	cr, ok := b.creds[acct]
	if !ok {
		return nil
	}
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	v, err := b.rest.SpotFees(rctx, cr)
	if err != nil {
		b.log.Warn("okx spot fee rates not read; spot buys wait for them", "account", acct, "err", err)
		return err
	}
	b.fees.set(acct, v)
	b.log.Info("okx spot fee rates", "account", acct, "max_taker", v.Max.String(), "groups", len(v.ByGroup))
	return nil
}

// spotFeeLoop refreshes an account's spot fee rates every hour (every
// minute until the first read succeeds).
func (b *Bridge) spotFeeLoop(ctx context.Context, acct string) {
	for {
		wait := time.Hour
		if b.refreshSpotFees(ctx, acct) != nil {
			if _, ok := b.fees.get(acct, okx.InstrumentSpec{}); !ok {
				wait = time.Minute
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
