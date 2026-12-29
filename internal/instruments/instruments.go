// Package instruments keeps OKX instrument rules (tick, lot, min size,
// contract value) for every configured Hub symbol, refreshed periodically.
// The order and market data paths read from this cache only; they never
// call OKX REST themselves.
package instruments

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

// Source fetches instrument specs for one instType.
type Source interface {
	Instruments(ctx context.Context, instType string) ([]okx.InstrumentSpec, error)
}

// Entry joins a Hub symbol's config with OKX's rules.
type Entry struct {
	Config config.Instrument
	Spec   okx.InstrumentSpec
}

// Service is a concurrency-safe instrument cache.
type Service struct {
	src     Source
	cfg     []config.Instrument
	markets config.OKXMarkets
	log     *slog.Logger

	mu       sync.RWMutex
	byHub    map[string]Entry
	byInst   map[string]Entry
	loadedAt time.Time
}

// New creates the service; call Load before use.
func New(src Source, cfg []config.Instrument, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{src: src, cfg: cfg, log: log}
}

// SetMarkets offers every OKX market of m.Types under its OKX name (call
// before Load). Such markets get prices; trading is decided by the risk
// limits (risk.markets).
func (s *Service) SetMarkets(m config.OKXMarkets) { s.markets = m }

// MarketConfig is the instrument config an OKX market gets under its OKX
// name: its own instId as symbol, the markets account, trading off.
func MarketConfig(sp okx.InstrumentSpec, m config.OKXMarkets) config.Instrument {
	td := "cash"
	if sp.InstType != "SPOT" {
		td = m.TdMode
		if td == "" {
			td = "cross"
		}
	}
	return config.Instrument{HubSymbol: sp.InstID, InstID: sp.InstID, InstType: sp.InstType, TdMode: td, Account: m.Account,
		LotMultiplier: decimal.NewFromInt(1), MarketData: true}
}

// Load fetches every instType in use and rebuilds the cache. It fails if any
// configured instrument is missing on OKX, so a typo never goes live. On a
// failed refresh the previous cache stays in place.
func (s *Service) Load(ctx context.Context) error {
	types := map[string]bool{}
	for _, in := range s.cfg {
		types[in.InstType] = true
	}
	if s.markets.Enabled {
		for _, t := range s.markets.Types {
			types[t] = true
		}
	}
	specs := map[string]okx.InstrumentSpec{}
	for t := range types {
		list, err := s.src.Instruments(ctx, t)
		if err != nil {
			return fmt.Errorf("load %s instruments: %w", t, err)
		}
		for _, sp := range list {
			specs[sp.InstID] = sp
		}
	}
	byHub := map[string]Entry{}
	byInst := map[string]Entry{}
	for _, in := range s.cfg {
		sp, ok := specs[in.InstID]
		if !ok {
			return fmt.Errorf("instrument %s (%s) not found on OKX", in.InstID, in.HubSymbol)
		}
		if sp.InstType != in.InstType {
			return fmt.Errorf("instrument %s is %s on OKX, config says %s", in.InstID, sp.InstType, in.InstType)
		}
		if sp.Problem != "" {
			return fmt.Errorf("instrument %s (%s) cannot be traded through Nexus: %s", in.InstID, in.HubSymbol, sp.Problem)
		}
		e := Entry{Config: in, Spec: sp}
		byHub[in.HubSymbol] = e
		byInst[in.InstID] = e
		if sp.State != "live" {
			s.log.Warn("okx instrument not live", "inst", sp.InstID, "state", sp.State)
		}
	}
	if s.markets.Enabled {
		want := map[string]bool{}
		for _, t := range s.markets.Types {
			want[t] = true
		}
		for _, sp := range specs {
			if !want[sp.InstType] || sp.Problem != "" {
				continue
			}
			if _, ok := byInst[sp.InstID]; ok {
				continue // configured under its own symbol
			}
			if _, ok := byHub[sp.InstID]; ok {
				continue
			}
			e := Entry{Config: MarketConfig(sp, s.markets), Spec: sp}
			byHub[sp.InstID] = e
			byInst[sp.InstID] = e
		}
	}
	s.mu.Lock()
	s.byHub, s.byInst, s.loadedAt = byHub, byInst, time.Now()
	s.mu.Unlock()
	s.log.Info("instruments loaded", "count", len(byHub))
	return nil
}

// Refresh reloads every interval until ctx ends. Failures are logged and the
// last good cache is kept.
func (s *Service) Refresh(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.Load(ctx); err != nil {
				s.log.Error("instrument refresh failed; keeping previous rules", "err", err)
			}
		}
	}
}

// ByHub looks up a Hub symbol.
func (s *Service) ByHub(sym string) (Entry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.byHub[sym]
	return e, ok
}

// ByInst looks up an OKX instId.
func (s *Service) ByInst(id string) (Entry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.byInst[id]
	return e, ok
}

// All returns every entry.
func (s *Service) All() []Entry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Entry, 0, len(s.byHub))
	for _, e := range s.byHub {
		out = append(out, e)
	}
	return out
}

// TypeOf guesses an instrument's type from its OKX instId: BTC-USDT is
// SPOT, BTC-USDT-SWAP is SWAP, BTC-USDT-250627 is FUTURES.
func TypeOf(instID string) string {
	parts := strings.Split(instID, "-")
	switch {
	case len(parts) == 3 && parts[2] == "SWAP":
		return "SWAP"
	case len(parts) == 3:
		return "FUTURES"
	default:
		return "SPOT"
	}
}

// Lookup fetches one instrument's rules from OKX (not from the cache), to
// check an instId before it is configured.
func (s *Service) Lookup(ctx context.Context, instID string) (okx.InstrumentSpec, error) {
	return Lookup(ctx, s.src, instID)
}

// Lookup fetches one instrument's rules from src.
func Lookup(ctx context.Context, src Source, instID string) (okx.InstrumentSpec, error) {
	list, err := src.Instruments(ctx, TypeOf(instID))
	if err != nil {
		return okx.InstrumentSpec{}, fmt.Errorf("asking OKX: %w", err)
	}
	for _, sp := range list {
		if sp.InstID == instID {
			return sp, nil
		}
	}
	return okx.InstrumentSpec{}, fmt.Errorf("OKX has no instrument %s (check spelling: e.g. BTC-USDT for spot, BTC-USDT-SWAP for the perpetual)", instID)
}
