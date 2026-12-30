package console

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
)

// marketsConfig writes the example config with okx_markets on.
func marketsConfig(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["okx_markets"] = map[string]any{"enabled": true, "types": []string{"SPOT", "SWAP", "FUTURES"}, "account": "OKX-UAT"}
	// Relative paths in the example stay valid from the temp dir.
	b, _ := json.MarshalIndent(m, "", " ")
	p := filepath.Join(t.TempDir(), "bridge.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(p); err != nil {
		t.Fatalf("markets config: %v", err)
	}
	return p
}

func TestSymbolsTradingSwitch(t *testing.T) {
	path := marketsConfig(t)
	e := newEnvOpts(t, func(o *Options) { o.ConfigPath = path })
	e.be.cfgPath = path
	_, as := e.onboard("ann", RoleAdmin)
	_, ds := e.onboard("dan", RoleDealer)
	admin, dealer := e.login("ann", as), e.login("dan", ds)

	st, v := dealer.do("GET", "/api/symbols", nil)
	if st != 200 {
		t.Fatalf("list: %d %v", st, v)
	}
	rows := map[string]map[string]any{}
	for _, r := range v["symbols"].([]any) {
		m := r.(map[string]any)
		rows[m["symbol"].(string)] = m
	}
	eth := rows["SOL-USDT"]
	if eth == nil || eth["limits"].(map[string]any)["trading"] != false || eth["prices"] != true {
		t.Fatalf("SOL-USDT: %v", eth)
	}
	if sw := rows["XAU-USDT-SWAP"]["okx"].(map[string]any); sw["min_base"] != "0.01" || sw["ct_val"] != "0.01" {
		t.Fatalf("swap rules in base units: %v", sw)
	}

	on := map[string]any{"symbol": "SOL-USDT", "reason": "go", "base_version": 0,
		"limits": map[string]any{"trading": true, "max_order_qty": "2", "max_net_position": "5", "price_collar_pct": "0.5", "max_order_notional": "0"}}
	if st, _ := dealer.do("POST", "/api/symbols/trading", on); st != 403 {
		t.Fatalf("dealer switched trading: %d", st)
	}
	for i, bad := range []map[string]any{
		{"symbol": "SOL-USDT", "reason": "", "limits": on["limits"]},
		{"symbol": "NOPE-USDT", "reason": "x", "limits": on["limits"]},
		{"symbol": "SOL-USDT", "reason": "x", "limits": map[string]any{"trading": true, "max_order_qty": "2"}},
	} {
		if st, out := admin.do("POST", "/api/symbols/trading", bad); st < 400 || st == 422 {
			t.Errorf("bad %d accepted: %d %v", i, st, out)
		}
	}
	st, out := admin.do("POST", "/api/symbols/trading", on)
	if st != 200 || out["status"] != "applied" || !strings.Contains(out["result"].(string), "trading on now") {
		t.Fatalf("on: %d %v", st, out)
	}
	// Applied live on the node: risk.markets carries it.
	if len(e.be.reloads) != 1 || !e.be.applied.Risk.Markets["SOL-USDT"].Trading ||
		!e.be.applied.Risk.Markets["SOL-USDT"].MaxOrderQty.Equal(decimal.NewFromInt(2)) {
		t.Fatalf("not applied: %v %+v", e.be.reloads, e.be.applied.Risk.Markets)
	}
	_, v = admin.do("GET", "/api/symbols", nil)
	for _, r := range v["symbols"].([]any) {
		m := r.(map[string]any)
		if m["symbol"] == "SOL-USDT" && m["limits"].(map[string]any)["max_net_position"] != "5" {
			t.Fatalf("shown limits: %v", m)
		}
	}
	// A stale page is refused; switching off returns to prices only.
	if st, _ := admin.do("POST", "/api/symbols/trading", on); st != 422 {
		t.Fatalf("stale version accepted: %d", st)
	}
	off := map[string]any{"symbol": "SOL-USDT", "reason": "done", "base_version": 1, "limits": map[string]any{"trading": false}}
	if st, out := admin.do("POST", "/api/symbols/trading", off); st != 200 || !strings.Contains(out["result"].(string), "prices only") {
		t.Fatalf("off: %d %v", st, out)
	}
	if _, ok := e.be.applied.Risk.Markets["SOL-USDT"]; ok {
		t.Fatalf("still set: %+v", e.be.applied.Risk.Markets)
	}
	if a := e.audits("change.apply"); len(a) != 3 || a[1].Outcome != "failed" {
		t.Fatalf("audit: %+v", a)
	}
}

func TestSymbolsNeedMarketsOn(t *testing.T) {
	e := newEnv(t)
	_, as := e.onboard("ann", RoleAdmin)
	admin := e.login("ann", as)
	on := map[string]any{"symbol": "BTCUSD", "reason": "x", "base_version": 0,
		"limits": map[string]any{"trading": true, "max_order_qty": "1", "max_net_position": "1", "price_collar_pct": "0.5"}}
	if st, out := admin.do("POST", "/api/symbols/trading", on); st != 422 || !strings.Contains(out["error"].(string), "okx_markets") {
		t.Fatalf("without okx_markets: %d %v", st, out)
	}
}

func TestApplyMarkets(t *testing.T) {
	l := config.MarketLimits{Trading: true, MaxOrderQty: decimal.NewFromInt(1)}
	cfg := &config.Config{OKXMarkets: config.OKXMarkets{Enabled: true},
		Instruments: []config.Instrument{{HubSymbol: "OWN"}},
		Risk:        config.Risk{Markets: map[string]config.MarketLimits{"OLD-USDT": l}}}
	ApplyMarkets(cfg, MarketsOverlay{Markets: map[string]*config.MarketLimits{"OLD-USDT": nil, "NEW-USDT": &l, "OWN": &l}})
	if _, ok := cfg.Risk.Markets["OLD-USDT"]; ok || !cfg.Risk.Markets["NEW-USDT"].Trading || !cfg.Instruments[0].Trading {
		t.Fatalf("%+v %+v", cfg.Risk.Markets, cfg.Instruments)
	}
	cfg = &config.Config{}
	ApplyMarkets(cfg, MarketsOverlay{Markets: map[string]*config.MarketLimits{"NEW-USDT": &l}})
	if len(cfg.Risk.Markets) != 0 {
		t.Fatal("applied with okx_markets off")
	}
}

func TestSymbolsCSV(t *testing.T) {
	path := marketsConfig(t)
	e := newEnvOpts(t, func(o *Options) { o.ConfigPath = path })
	e.be.cfgPath = path
	_, vs := e.onboard("vic", RoleViewer)
	viewer := e.login("vic", vs)
	req, _ := http.NewRequest("GET", viewer.e.srv.URL+"/api/symbols.csv", nil)
	resp, err := viewer.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	out := string(b)
	if resp.StatusCode != 200 || !strings.HasPrefix(out, "symbol,type,quote") || !strings.Contains(out, "XAU-USDT-SWAP,SWAP,USDT,BTC,0.01,0.01,0.01,0.1,live,false") {
		t.Fatalf("csv %d:\n%s", resp.StatusCode, out)
	}
}

// TestLiveTestCap: an admin changes the live-test per-order value cap on
// the Symbols tab; it is stored, shown and applied on the node at once.
func TestLiveTestCap(t *testing.T) {
	path := marketsConfig(t)
	raw, _ := os.ReadFile(path)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	m["okx"].(map[string]any)["demo"] = false
	m["live_test"] = map[string]any{"enabled": true, "max_order_notional": "100", "symbols": []string{}}
	b, _ := json.Marshal(m)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(path); err != nil {
		t.Fatalf("live-test config: %v", err)
	}
	e := newEnvOpts(t, func(o *Options) { o.ConfigPath = path })
	e.be.cfgPath = path
	_, as := e.onboard("ann", RoleAdmin)
	_, ds := e.onboard("dan", RoleDealer)
	admin, dealer := e.login("ann", as), e.login("dan", ds)

	req := map[string]any{"max_order_notional": "5000", "reason": "gold 1 oz", "base_version": 0}
	if st, _ := dealer.do("POST", "/api/symbols/live-test", req); st != 403 {
		t.Fatalf("dealer changed the cap: %d", st)
	}
	for i, bad := range []map[string]any{
		{"max_order_notional": "5000", "reason": ""},
		{"max_order_notional": "0", "reason": "x"},
		{"max_order_notional": "-1", "reason": "x"},
	} {
		if st, out := admin.do("POST", "/api/symbols/live-test", bad); st != 400 {
			t.Errorf("bad %d accepted: %d %v", i, st, out)
		}
	}
	st, out := admin.do("POST", "/api/symbols/live-test", req)
	if st != 200 || out["status"] != "applied" || !strings.Contains(out["result"].(string), "5000") {
		t.Fatalf("change: %d %v", st, out)
	}
	if len(e.be.reloads) != 1 || !e.be.applied.LiveTest.MaxOrderNotional.Equal(decimal.NewFromInt(5000)) {
		t.Fatalf("not applied: %v %+v", e.be.reloads, e.be.applied.LiveTest)
	}
	_, v := admin.do("GET", "/api/symbols", nil)
	if lt := v["live_test"].(map[string]any); lt["max_order_notional"] != "5000" {
		t.Fatalf("shown: %v", lt)
	}
	// Market changes keep the cap (same stored settings).
	on := map[string]any{"symbol": "SOL-USDT", "reason": "go", "base_version": 1,
		"limits": map[string]any{"trading": true, "max_order_qty": "2", "max_net_position": "5", "price_collar_pct": "0.5"}}
	if st, out := admin.do("POST", "/api/symbols/trading", on); st != 200 {
		t.Fatalf("market: %d %v", st, out)
	}
	if !e.be.applied.LiveTest.MaxOrderNotional.Equal(decimal.NewFromInt(5000)) {
		t.Fatalf("cap lost: %+v", e.be.applied.LiveTest)
	}
}
