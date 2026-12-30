package console

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

// OverlayMarkets holds the trading switch and limits of OKX markets
// offered under their OKX name (okx_markets), set on the Symbols tab. It is
// applied at start, on every risk reload and at takeover, like the risk
// overlay.
const OverlayMarkets = "markets"

// MarketsOverlay replaces markets' limits by symbol (the OKX instId); a
// null entry removes one (back to prices only).
type MarketsOverlay struct {
	Markets map[string]*config.MarketLimits `json:"markets,omitempty"`
	// LiveTestMaxNotional replaces live_test.max_order_notional (per-order
	// value cap of a live-test node), set on the Symbols tab.
	LiveTestMaxNotional *decimal.Decimal `json:"live_test_max_order_notional,omitempty"`
}

// StartSettings are the console settings a node applies only at start.
type StartSettings struct {
	Accounts AccountsOverlay
}

// LoadStart reads the settings a node starts with.
func LoadStart(ctx context.Context, st Store) (StartSettings, error) {
	a, err := LoadStartAccounts(ctx, st)
	return StartSettings{Accounts: a}, err
}

// ApplyMarkets applies ov to c: limits of a symbol configured in the
// instruments list go to that instrument, the others to risk.markets.
// Nothing applies when okx_markets is off.
func ApplyMarkets(c *config.Config, ov MarketsOverlay) {
	if c.LiveTest.Enabled && ov.LiveTestMaxNotional != nil && ov.LiveTestMaxNotional.IsPositive() {
		c.LiveTest.MaxOrderNotional = *ov.LiveTestMaxNotional
	}
	if !c.OKXMarkets.Enabled || len(ov.Markets) == 0 {
		return
	}
	m := map[string]config.MarketLimits{}
	for k, v := range c.Risk.Markets {
		m[k] = v
	}
	for sym, l := range ov.Markets {
		own := false
		for i := range c.Instruments {
			in := &c.Instruments[i]
			if in.HubSymbol == sym && l != nil {
				own = true
				in.Trading, in.PriceCollarPct, in.MaxOrderQty = l.Trading, l.PriceCollarPct, l.MaxOrderQty
				in.MaxNetPosition, in.MaxOrderNotional = l.MaxNetPosition, l.MaxOrderNotional
			}
		}
		switch {
		case own:
		case l == nil:
			delete(m, sym)
		default:
			m[sym] = *l
		}
	}
	c.Risk.Markets = m
}

func loadMarkets(ctx context.Context, st Store) (Overlay, MarketsOverlay, error) {
	o, err := st.Overlay(ctx, OverlayMarkets)
	if err != nil {
		return o, MarketsOverlay{}, err
	}
	ov, err := decodeOverlay[MarketsOverlay](o)
	if err != nil {
		return o, ov, fmt.Errorf("market settings: %w", err)
	}
	return o, ov, nil
}

// OKXInstrument is OKX's rules for one market, as the console shows them.
type OKXInstrument struct {
	InstID   string `json:"inst_id"`
	InstType string `json:"inst_type"`
	State    string `json:"state"`
	TickSz   string `json:"tick_sz"`
	CtVal    string `json:"ct_val,omitempty"`
	CtValCcy string `json:"ct_val_ccy,omitempty"`
	// MinBase / StepBase are the smallest order and the order step in base
	// units (coins, ounces), the unit FIX quantities use.
	MinBase  string `json:"min_base"`
	StepBase string `json:"step_base"`
}

// OKXInstrumentOf converts OKX's rules for the console.
func OKXInstrumentOf(sp okx.InstrumentSpec) OKXInstrument {
	o := OKXInstrument{InstID: sp.InstID, InstType: sp.InstType, State: sp.State, TickSz: sp.TickSz.String(),
		CtValCcy: sp.CtValCcy, MinBase: sp.MinSz.String(), StepBase: sp.LotSz.String()}
	if sp.InstType != "SPOT" && sp.CtVal.IsPositive() {
		o.CtVal = sp.CtVal.String()
		o.MinBase, o.StepBase = sp.MinSz.Mul(sp.CtVal).String(), sp.LotSz.Mul(sp.CtVal).String()
	}
	return o
}

// SymbolStatus is one market the node offers over FIX.
type SymbolStatus struct {
	Config config.Instrument `json:"config"`
	OKX    *OKXInstrument    `json:"okx,omitempty"`
}

// symbolRow is one row of the Symbols tab.
type symbolRow struct {
	Symbol  string              `json:"symbol"`
	Account string              `json:"account"`
	Prices  bool                `json:"prices"`
	Limits  config.MarketLimits `json:"limits"`
	OKX     *OKXInstrument      `json:"okx,omitempty"`
}

func (c *Console) symbols(w http.ResponseWriter, r *http.Request, _ *caller) {
	cfg, err := c.effectiveConfig(r.Context())
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	o, _, err := loadMarkets(r.Context(), c.o.Store)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	rows := []symbolRow{}
	for _, s := range c.o.Backend.Symbols() {
		rows = append(rows, symbolRow{Symbol: s.Config.HubSymbol, Account: s.Config.Account, Prices: s.Config.MarketData,
			Limits: limitsOf(cfg, s.Config.HubSymbol), OKX: s.OKX})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Symbol < rows[j].Symbol })
	lt := map[string]any{"enabled": false}
	if cfg.LiveTest.Enabled {
		lt = map[string]any{"enabled": true, "max_order_notional": cfg.LiveTest.MaxOrderNotional}
	}
	writeJSON(w, 200, map[string]any{"symbols": rows, "okx_markets": cfg.OKXMarkets, "live_test": lt, "version": o.Version})
}

// effectiveConfig is the config file with the console's settings, as the
// node runs it.
func (c *Console) effectiveConfig(ctx context.Context) (*config.Config, error) {
	cfg, err := c.baseConfig()
	if err != nil {
		return nil, err
	}
	o, err := c.o.Store.Overlay(ctx, OverlayRisk)
	if err != nil {
		return nil, err
	}
	rov, err := decodeOverlay[RiskOverlay](o)
	if err != nil {
		return nil, err
	}
	ApplyRisk(cfg, rov)
	_, mov, err := loadMarkets(ctx, c.o.Store)
	if err != nil {
		return nil, err
	}
	ApplyMarkets(cfg, mov)
	return cfg, nil
}

// limitsOf is a symbol's trading switch and limits in cfg.
func limitsOf(cfg *config.Config, sym string) config.MarketLimits {
	for _, in := range cfg.Instruments {
		if in.HubSymbol == sym {
			return config.MarketLimits{Trading: in.Trading, PriceCollarPct: in.PriceCollarPct, MaxOrderQty: in.MaxOrderQty,
				MaxNetPosition: in.MaxNetPosition, MaxOrderNotional: in.MaxOrderNotional}
		}
	}
	return cfg.Risk.Markets[sym]
}

// MarketRequest is the payload of a "market" change.
type MarketRequest struct {
	Symbol string              `json:"symbol"`
	Limits config.MarketLimits `json:"limits"`
}

func (c *Console) marketRequest(w http.ResponseWriter, r *http.Request, who *caller) {
	var in struct {
		MarketRequest
		Reason      string
		BaseVersion int64 `json:"base_version"`
	}
	if err := decode(r, &in); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if strings.TrimSpace(in.Reason) == "" {
		fail(w, 400, "Enter a reason for the change")
		return
	}
	known := false
	for _, s := range c.o.Backend.Symbols() {
		if s.Config.HubSymbol == in.Symbol {
			known = true
		}
	}
	if !known {
		fail(w, 404, "OKX market not found: "+in.Symbol)
		return
	}
	l := in.Limits
	if l.Trading && (!l.MaxOrderQty.IsPositive() || !l.MaxNetPosition.IsPositive() || !l.PriceCollarPct.IsPositive()) {
		fail(w, 400, "To enable trading, enter a max order, a max net position and a price collar, each greater than 0")
		return
	}
	payload, _ := json.Marshal(in.MarketRequest)
	what := "trading off"
	if l.Trading {
		what = "trading on"
	}
	ch, err := c.o.Store.CreateChange(r.Context(), Change{Kind: "market", Target: in.Symbol + " " + what, Payload: payload,
		BaseVersion: in.BaseVersion, Status: ChangePending, RequestedBy: who.user.Username, RequestedAt: c.o.Now().UTC(), Reason: in.Reason})
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	c.applyNow(w, r, who, ch)
}

func (c *Console) applyMarket(ctx context.Context, ch Change, by string) (string, error) {
	var req MarketRequest
	if err := json.Unmarshal(ch.Payload, &req); err != nil {
		return "", err
	}
	old, ov, err := loadMarkets(ctx, c.o.Store)
	if err != nil {
		return "", err
	}
	if old.Version != ch.BaseVersion {
		return "", errors.New("Symbols were changed by another user. Reload and try again")
	}
	if ov.Markets == nil {
		ov.Markets = map[string]*config.MarketLimits{}
	}
	l := req.Limits
	if !l.Trading && l.MaxOrderQty.IsZero() && l.MaxNetPosition.IsZero() {
		ov.Markets[req.Symbol] = nil // back to prices only
	} else {
		ov.Markets[req.Symbol] = &l
	}
	// The whole config must stay valid.
	check, err := c.effectiveConfig(ctx)
	if err != nil {
		return "", err
	}
	if !check.OKXMarkets.Enabled {
		return "", errors.New("okx_markets is off in the config file")
	}
	ApplyMarkets(check, ov)
	if err := check.Validate(); err != nil {
		return "", err
	}
	doc, _ := json.Marshal(ov)
	if _, err := c.o.Store.PutOverlay(ctx, OverlayMarkets, doc, old.Version, by, c.o.Now().UTC()); err != nil {
		return "", err
	}
	if err := c.o.Backend.ReloadRisk(fmt.Sprintf("console change #%d by %s", ch.ID, by)); err != nil {
		if _, rerr := c.o.Store.PutOverlay(ctx, OverlayMarkets, old.Doc, old.Version+1, by+" (rollback)", c.o.Now().UTC()); rerr != nil {
			c.o.Log.Error("rollback of market settings failed", "err", rerr)
		}
		return "", fmt.Errorf("the node refused the change: %w", err)
	}
	if l.Trading {
		return fmt.Sprintf("%s: trading on now (max order %s, max net position %s, collar %s%%)", req.Symbol,
			l.MaxOrderQty, l.MaxNetPosition, l.PriceCollarPct), nil
	}
	return req.Symbol + ": trading off now, prices only", nil
}

// LiveTestRequest is the payload of a "live_test" change: the per-order
// value cap of a live-test node.
type LiveTestRequest struct {
	MaxOrderNotional decimal.Decimal `json:"max_order_notional"`
}

func (c *Console) liveTestRequest(w http.ResponseWriter, r *http.Request, who *caller) {
	var in struct {
		LiveTestRequest
		Reason      string
		BaseVersion int64 `json:"base_version"`
	}
	if err := decode(r, &in); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if strings.TrimSpace(in.Reason) == "" {
		fail(w, 400, "Enter a reason for the change")
		return
	}
	if !in.MaxOrderNotional.IsPositive() {
		fail(w, 400, "Enter a maximum order value greater than 0")
		return
	}
	payload, _ := json.Marshal(in.LiveTestRequest)
	ch, err := c.o.Store.CreateChange(r.Context(), Change{Kind: "live_test", Target: "live-test cap " + in.MaxOrderNotional.String(), Payload: payload,
		BaseVersion: in.BaseVersion, Status: ChangePending, RequestedBy: who.user.Username, RequestedAt: c.o.Now().UTC(), Reason: in.Reason})
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	c.applyNow(w, r, who, ch)
}

func (c *Console) applyLiveTest(ctx context.Context, ch Change, by string) (string, error) {
	var req LiveTestRequest
	if err := json.Unmarshal(ch.Payload, &req); err != nil {
		return "", err
	}
	if !req.MaxOrderNotional.IsPositive() {
		return "", errors.New("the maximum order value must be greater than 0")
	}
	old, ov, err := loadMarkets(ctx, c.o.Store)
	if err != nil {
		return "", err
	}
	if old.Version != ch.BaseVersion {
		return "", errors.New("Symbols were changed by another user. Reload and try again")
	}
	check, err := c.effectiveConfig(ctx)
	if err != nil {
		return "", err
	}
	if !check.LiveTest.Enabled {
		return "", errors.New("live-test mode is off on this node; there is no cap to change")
	}
	v := req.MaxOrderNotional
	ov.LiveTestMaxNotional = &v
	ApplyMarkets(check, ov)
	if err := check.Validate(); err != nil {
		return "", err
	}
	doc, _ := json.Marshal(ov)
	if _, err := c.o.Store.PutOverlay(ctx, OverlayMarkets, doc, old.Version, by, c.o.Now().UTC()); err != nil {
		return "", err
	}
	if err := c.o.Backend.ReloadRisk(fmt.Sprintf("console change #%d by %s", ch.ID, by)); err != nil {
		if _, rerr := c.o.Store.PutOverlay(ctx, OverlayMarkets, old.Doc, old.Version+1, by+" (rollback)", c.o.Now().UTC()); rerr != nil {
			c.o.Log.Error("rollback of market settings failed", "err", rerr)
		}
		return "", fmt.Errorf("the node refused the change: %w", err)
	}
	return fmt.Sprintf("Live-test cap now %s per order", v), nil
}

// symbolsCSV lists every market with OKX's rules and the trading limits.
func (c *Console) symbolsCSV(w http.ResponseWriter, r *http.Request, _ *caller) {
	cfg, err := c.effectiveConfig(r.Context())
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	syms := c.o.Backend.Symbols()
	sort.Slice(syms, func(i, j int) bool { return syms[i].Config.HubSymbol < syms[j].Config.HubSymbol })
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="nexus-symbols.csv"`)
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"symbol", "type", "quote", "quantity_unit", "contract_value", "min_order", "step", "price_tick", "okx_state",
		"trading", "max_order_qty", "max_net_position", "price_collar_pct", "max_order_value", "account"})
	for _, s := range syms {
		o := s.OKX
		if o == nil {
			o = &OKXInstrument{}
		}
		parts := strings.Split(s.Config.HubSymbol, "-")
		quote, unit := "", parts[0]
		if len(parts) > 1 {
			quote = parts[1]
		}
		if o.CtValCcy != "" {
			unit = o.CtValCcy
		}
		l := limitsOf(cfg, s.Config.HubSymbol)
		_ = cw.Write([]string{s.Config.HubSymbol, o.InstType, quote, unit, o.CtVal, o.MinBase, o.StepBase, o.TickSz, o.State,
			fmt.Sprint(l.Trading), l.MaxOrderQty.String(), l.MaxNetPosition.String(), l.PriceCollarPct.String(), l.MaxOrderNotional.String(), s.Config.Account})
	}
	cw.Flush()
}
