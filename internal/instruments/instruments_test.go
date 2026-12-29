package instruments

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

type src struct {
	specs []okx.InstrumentSpec
	err   error
}

func (s *src) Instruments(_ context.Context, t string) ([]okx.InstrumentSpec, error) {
	if s.err != nil {
		return nil, s.err
	}
	var out []okx.InstrumentSpec
	for _, sp := range s.specs {
		if sp.InstType == t {
			out = append(out, sp)
		}
	}
	return out, nil
}

var (
	one  = decimal.NewFromInt(1)
	spot = okx.InstrumentSpec{InstID: "BTC-USDT", InstType: "SPOT", State: "live", TickSz: one, LotSz: one, MinSz: one}
	cfg  = []config.Instrument{{HubSymbol: "BTCUSD", InstID: "BTC-USDT", InstType: "SPOT"}}
	q    = slog.New(slog.NewTextHandler(io.Discard, nil))
)

func TestLoadAndLookup(t *testing.T) {
	s := New(&src{specs: []okx.InstrumentSpec{spot}}, cfg, q)
	if err := s.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e, ok := s.ByHub("BTCUSD"); !ok || e.Spec.InstID != "BTC-USDT" {
		t.Fatalf("ByHub = %+v %v", e, ok)
	}
	if _, ok := s.ByInst("BTC-USDT"); !ok {
		t.Fatal("ByInst missing")
	}
}

func TestMissingInstrumentFailsLoad(t *testing.T) {
	s := New(&src{}, cfg, q)
	if err := s.Load(context.Background()); err == nil || !strings.Contains(err.Error(), "not found on OKX") {
		t.Fatalf("expected not-found error, got %v", err)
	}
}

func TestWrongTypeFailsLoad(t *testing.T) {
	c := []config.Instrument{{HubSymbol: "BTCUSD", InstID: "BTC-USDT", InstType: "SWAP"}}
	s := New(&src{specs: []okx.InstrumentSpec{spot}}, c, q)
	// SWAP is requested but OKX lists BTC-USDT only as SPOT: not found for SWAP.
	if err := s.Load(context.Background()); err == nil {
		t.Fatal("expected error for wrong instrument type")
	}
}

func TestFailedRefreshKeepsCache(t *testing.T) {
	source := &src{specs: []okx.InstrumentSpec{spot}}
	s := New(source, cfg, q)
	if err := s.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	source.err = errors.New("okx down")
	if err := s.Load(context.Background()); err == nil {
		t.Fatal("expected refresh error")
	}
	if _, ok := s.ByHub("BTCUSD"); !ok {
		t.Fatal("cache lost after failed refresh")
	}
}

// An unusable instrument elsewhere in OKX's list does not matter; a
// configured one that is unusable stops the load with the reason.
func TestUnusableInstruments(t *testing.T) {
	inverse := okx.InstrumentSpec{InstID: "BTC-USD-SWAP", InstType: "SPOT", Problem: "BTC-USD-SWAP: inverse contracts are not supported"}
	s := New(&src{specs: []okx.InstrumentSpec{inverse, spot}}, cfg, q)
	if err := s.Load(context.Background()); err != nil {
		t.Fatalf("an unconfigured unusable instrument stopped the load: %v", err)
	}
	c := []config.Instrument{{HubSymbol: "BTCUSD", InstID: "BTC-USD-SWAP", InstType: "SPOT"}}
	s = New(&src{specs: []okx.InstrumentSpec{inverse}}, c, q)
	if err := s.Load(context.Background()); err == nil || !strings.Contains(err.Error(), "inverse") {
		t.Fatalf("configured inverse contract: %v", err)
	}
}
