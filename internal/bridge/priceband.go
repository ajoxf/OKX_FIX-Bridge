package bridge

import (
	"context"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

// priceBands holds OKX's price band (highest buy, lowest sell) of the spot
// markets with trading on, read every second off the order path. A market
// buy sent as an IOC is capped at the band so OKX does not refuse it.
type priceBands struct {
	mu sync.RWMutex
	m  map[string]okx.PriceLimit // by instId
	at map[string]time.Time      // when read
}

// bandMaxAge: an older band is not used (the collar alone applies).
const bandMaxAge = 5 * time.Second

func (p *priceBands) buyLimit(instID string) (decimal.Decimal, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	pl, ok := p.m[instID]
	if !ok || !pl.Enabled || time.Since(p.at[instID]) > bandMaxAge {
		return decimal.Zero, false
	}
	return pl.BuyLmt, true
}

func (p *priceBands) set(instID string, pl okx.PriceLimit) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m, p.at = map[string]okx.PriceLimit{}, map[string]time.Time{}
	}
	p.m[instID], p.at[instID] = pl, time.Now()
}

// priceBandLoop reads the band of every spot market with trading on, one
// request per market per second (OKX allows 20 per 2 s per IP; more markets
// stretch the round).
func (b *Bridge) priceBandLoop(ctx context.Context) {
	for {
		syms := b.spotTrading()
		for _, inst := range syms {
			rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			pl, err := b.rest.PriceLimit(rctx, inst)
			cancel()
			if err == nil {
				b.bands.set(inst, pl)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(110 * time.Millisecond):
			}
		}
		wait := time.Second - time.Duration(len(syms))*110*time.Millisecond
		if wait < 0 {
			wait = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// spotTrading lists the OKX instIds of spot markets with trading on.
func (b *Bridge) spotTrading() []string {
	b.mu.Lock()
	cfg := b.liveCfg
	b.mu.Unlock()
	if cfg == nil {
		cfg = b.cfg
	}
	var out []string
	for _, sym := range tradingMarkets(cfg) {
		if e, ok := b.Instruments.ByHub(sym); ok && e.Spec.InstType == "SPOT" {
			out = append(out, e.Config.InstID)
		}
	}
	for _, in := range cfg.Instruments {
		if in.Trading && in.InstType == "SPOT" {
			out = append(out, in.InstID)
		}
	}
	return out
}
