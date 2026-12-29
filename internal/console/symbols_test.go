package console

import (
	"context"
	"strings"
	"testing"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
)

func TestSymbolsTab(t *testing.T) {
	e := newEnv(t)
	_, as := e.onboard("ann", RoleAdmin)
	_, ds := e.onboard("dan", RoleDealer)
	admin, dealer := e.login("ann", as), e.login("dan", ds)

	st, v := dealer.do("GET", "/api/symbols", nil)
	if st != 200 || len(v["symbols"].([]any)) != 3 || v["accounts"].([]any)[0] != "OKX-UAT" {
		t.Fatalf("list: %d %v", st, v)
	}
	if st, sp := dealer.do("POST", "/api/symbols/lookup", map[string]string{"inst_id": " eth-usdt-swap "}); st != 200 ||
		sp["inst_type"] != "SWAP" || sp["min_base"] != "0.01" || sp["ct_val"] != "0.01" {
		t.Fatalf("lookup: %d %v", st, sp)
	}
	if st, _ := dealer.do("POST", "/api/symbols/lookup", map[string]string{"inst_id": "NOPE-USDT"}); st != 422 {
		t.Fatalf("unknown lookup: %d", st)
	}

	add := map[string]any{"action": "add", "reason": "gold", "base_version": 0, "symbol": map[string]any{
		"hub_symbol": "ETHUSD.perp", "inst_id": "ETH-USDT-SWAP", "account": "OKX-UAT", "lot_multiplier": "1",
		"market_data": true, "trading": true, "max_order_qty": "5", "max_net_position": "10"}}
	if st, _ := dealer.do("POST", "/api/symbols/changes", add); st != 403 {
		t.Fatalf("dealer changed symbols: %d", st)
	}
	st, out := admin.do("POST", "/api/symbols/changes", add)
	if st != 200 || out["status"] != "applied" || !strings.Contains(out["result"].(string), "restart") {
		t.Fatalf("add: %d %v", st, out)
	}
	_, v = admin.do("GET", "/api/symbols", nil)
	w := v["waiting_restart"].([]any)
	if len(w) != 1 {
		t.Fatalf("waiting: %v", w)
	}
	cw := w[0].(map[string]any)["config"].(map[string]any)
	if cw["inst_type"] != "SWAP" || cw["td_mode"] != "cross" || cw["trading"] != false || cw["price_collar_pct"] != "0.5" {
		t.Fatalf("saved: %v", cw)
	}

	// Refused: same OKX instrument twice, an unusable instrument, bad
	// symbol, missing limits, unknown account, stale version.
	bad := []map[string]any{
		{"action": "add", "reason": "x", "base_version": 1, "symbol": map[string]any{"hub_symbol": "ETH2", "inst_id": "ETH-USDT", "account": "OKX-UAT", "max_order_qty": "1", "max_net_position": "1"}},
		{"action": "add", "reason": "x", "base_version": 1, "symbol": map[string]any{"hub_symbol": "INV", "inst_id": "BTC-USD-SWAP", "account": "OKX-UAT", "max_order_qty": "1", "max_net_position": "1"}},
		{"action": "add", "reason": "x", "base_version": 1, "symbol": map[string]any{"hub_symbol": "SOLUSD", "inst_id": "SOL-USDT", "account": "OKX-UAT"}},
		{"action": "add", "reason": "x", "base_version": 1, "symbol": map[string]any{"hub_symbol": "SOLUSD", "inst_id": "SOL-USDT", "account": "NOPE", "max_order_qty": "1", "max_net_position": "1"}},
		{"action": "add", "reason": "x", "base_version": 0, "symbol": map[string]any{"hub_symbol": "SOLUSD", "inst_id": "SOL-USDT", "account": "OKX-UAT", "max_order_qty": "1", "max_net_position": "1"}},
		{"action": "edit", "reason": "x", "base_version": 1, "symbol": map[string]any{"hub_symbol": "NOPE", "inst_id": "SOL-USDT", "account": "OKX-UAT"}},
	}
	for i, b := range bad {
		if st, out := admin.do("POST", "/api/symbols/changes", b); st != 422 {
			t.Errorf("bad %d accepted: %d %v", i, st, out)
		}
	}
	if st, _ := admin.do("POST", "/api/symbols/changes", map[string]any{"action": "add", "reason": "x", "symbol": map[string]any{"hub_symbol": "bad sym"}}); st != 400 {
		t.Fatalf("bad symbol name: %d", st)
	}

	// Edit keeps the limits; remove a file symbol.
	edit := map[string]any{"action": "edit", "reason": "rename", "base_version": 1, "symbol": map[string]any{
		"hub_symbol": "BTCUSD", "inst_id": "BTC-USDC", "account": "OKX-UAT", "lot_multiplier": "1", "market_data": false}}
	if st, out := admin.do("POST", "/api/symbols/changes", edit); st != 200 {
		t.Fatalf("edit: %d %v", st, out)
	}
	if st, out := admin.do("POST", "/api/symbols/changes", map[string]any{"action": "remove", "reason": "unused", "base_version": 2,
		"symbol": map[string]any{"hub_symbol": "ETHUSD"}}); st != 200 {
		t.Fatalf("remove: %d %v", st, out)
	}

	// The next start runs the new map.
	start, err := LoadStart(context.Background(), e.st)
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := config.Load(examplePath)
	if err := ApplyConsoleSettings(e.st, start, cfg, nil); err != nil {
		t.Fatal(err)
	}
	got := map[string]config.Instrument{}
	for _, in := range cfg.Instruments {
		got[in.HubSymbol] = in
	}
	if _, ok := got["ETHUSD"]; ok || len(got) != 3 {
		t.Fatalf("instruments: %+v", got)
	}
	if b := got["BTCUSD"]; b.InstID != "BTC-USDC" || b.MarketData || !b.Trading || b.MaxOrderQty.IsZero() {
		t.Fatalf("edited BTCUSD: %+v", b)
	}
	if a := e.audits("change.apply"); len(a) < 3 {
		t.Fatalf("audit: %+v", a)
	}
}

func TestApplySymbolsLiveTest(t *testing.T) {
	cfg := &config.Config{LiveTest: config.LiveTest{Enabled: true, Symbols: []string{"BTCUSD", "OLD"}},
		Instruments: []config.Instrument{{HubSymbol: "BTCUSD"}, {HubSymbol: "OLD"}}}
	ApplySymbols(cfg, SymbolsOverlay{Symbols: map[string]*config.Instrument{"OLD": nil, "XAUUSD": {InstID: "XAU-USDT-SWAP"}}})
	if len(cfg.Instruments) != 2 || cfg.Instruments[1].HubSymbol != "XAUUSD" || strings.Join(cfg.LiveTest.Symbols, ",") != "BTCUSD,XAUUSD" {
		t.Fatalf("%+v %v", cfg.Instruments, cfg.LiveTest.Symbols)
	}
}
