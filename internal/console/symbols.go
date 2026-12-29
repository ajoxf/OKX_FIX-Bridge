package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/instruments"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

// OverlaySymbols holds the symbol map (Nexus symbol → OKX instrument)
// edited in the console. Like accounts, it is applied when a node starts:
// the price feeds and order routes are set up then.
const OverlaySymbols = "symbols"

// SymbolsOverlay replaces or adds instruments by Nexus symbol; a null entry
// removes one (also one from the config file).
type SymbolsOverlay struct {
	Symbols map[string]*config.Instrument `json:"symbols,omitempty"`
}

// StartSettings are the console settings a node applies only at start.
type StartSettings struct {
	Accounts AccountsOverlay
	Symbols  SymbolsOverlay
}

// OKXInstrument is OKX's rules for one instrument, as the console shows them.
type OKXInstrument struct {
	InstID   string `json:"inst_id"`
	InstType string `json:"inst_type"`
	State    string `json:"state"`
	TickSz   string `json:"tick_sz"`
	LotSz    string `json:"lot_sz"`
	MinSz    string `json:"min_sz"`
	CtVal    string `json:"ct_val,omitempty"`
	CtValCcy string `json:"ct_val_ccy,omitempty"`
	// MinBase / StepBase are the smallest order and the order step in base
	// units (coins, ounces), the unit FIX quantities use.
	MinBase  string `json:"min_base"`
	StepBase string `json:"step_base"`
	Problem  string `json:"problem,omitempty"`
}

// OKXInstrumentOf converts OKX's rules for the console.
func OKXInstrumentOf(sp okx.InstrumentSpec) OKXInstrument {
	o := OKXInstrument{InstID: sp.InstID, InstType: sp.InstType, State: sp.State, TickSz: sp.TickSz.String(),
		LotSz: sp.LotSz.String(), MinSz: sp.MinSz.String(), CtValCcy: sp.CtValCcy, Problem: sp.Problem,
		MinBase: sp.MinSz.String(), StepBase: sp.LotSz.String()}
	if sp.InstType != "SPOT" && sp.CtVal.IsPositive() {
		o.CtVal = sp.CtVal.String()
		o.MinBase, o.StepBase = sp.MinSz.Mul(sp.CtVal).String(), sp.LotSz.Mul(sp.CtVal).String()
	}
	return o
}

// SymbolStatus is one symbol the node runs.
type SymbolStatus struct {
	Config config.Instrument `json:"config"`
	OKX    *OKXInstrument    `json:"okx,omitempty"`
}

// LoadStart reads the settings a node starts with.
func LoadStart(ctx context.Context, st Store) (StartSettings, error) {
	a, err := LoadStartAccounts(ctx, st)
	if err != nil {
		return StartSettings{}, err
	}
	o, err := st.Overlay(ctx, OverlaySymbols)
	if err != nil {
		return StartSettings{}, err
	}
	s, err := decodeOverlay[SymbolsOverlay](o)
	if err != nil {
		return StartSettings{}, fmt.Errorf("symbol settings: %w", err)
	}
	return StartSettings{Accounts: a, Symbols: s}, nil
}

// ApplySymbols applies ov to c. On a live-test node, symbols added or
// changed in the console join the live-test symbol list (they start with
// trading off; the per-order value cap still applies); removed ones leave it.
func ApplySymbols(c *config.Config, ov SymbolsOverlay) {
	names := make([]string, 0, len(ov.Symbols))
	for n := range ov.Symbols {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		in := ov.Symbols[n]
		idx := -1
		for i := range c.Instruments {
			if c.Instruments[i].HubSymbol == n {
				idx = i
			}
		}
		lt := -1
		for i, s := range c.LiveTest.Symbols {
			if s == n {
				lt = i
			}
		}
		if in == nil {
			if idx >= 0 {
				c.Instruments = append(c.Instruments[:idx:idx], c.Instruments[idx+1:]...)
			}
			if lt >= 0 {
				c.LiveTest.Symbols = append(c.LiveTest.Symbols[:lt:lt], c.LiveTest.Symbols[lt+1:]...)
			}
			continue
		}
		x := *in
		x.HubSymbol = n
		if idx >= 0 {
			c.Instruments[idx] = x
		} else {
			c.Instruments = append(c.Instruments, x)
		}
		if c.LiveTest.Enabled && lt < 0 {
			c.LiveTest.Symbols = append(c.LiveTest.Symbols, n)
		}
	}
}

// SymbolRequest is the payload of a "symbol" change.
type SymbolRequest struct {
	Action string            `json:"action"` // add, edit, remove
	Symbol config.Instrument `json:"symbol"`
}

var symbolRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/\-]{0,31}$`)

func (c *Console) symbols(w http.ResponseWriter, r *http.Request, _ *caller) {
	o, err := c.o.Store.Overlay(r.Context(), OverlaySymbols)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	ov, _ := decodeOverlay[SymbolsOverlay](o)
	running := c.o.Backend.Symbols()
	run := map[string]config.Instrument{}
	for _, s := range running {
		run[s.Config.HubSymbol] = s.Config
	}
	// Saved in the console, not yet running on this node.
	type wait struct {
		Symbol  string             `json:"symbol"`
		Removed bool               `json:"removed"`
		Config  *config.Instrument `json:"config,omitempty"`
	}
	waiting := []wait{}
	names := make([]string, 0, len(ov.Symbols))
	for n := range ov.Symbols {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		in := ov.Symbols[n]
		cur, ok := run[n]
		switch {
		case in == nil && ok:
			waiting = append(waiting, wait{Symbol: n, Removed: true})
		case in != nil && (!ok || !sameMapping(cur, *in)):
			x := *in
			x.HubSymbol = n
			waiting = append(waiting, wait{Symbol: n, Config: &x})
		}
	}
	cfg, _ := c.baseConfig()
	var accts []string
	lt := map[string]any{"enabled": false}
	if cfg != nil {
		for _, a := range cfg.Accounts {
			accts = append(accts, a.Name)
		}
		if cfg.LiveTest.Enabled {
			lt = map[string]any{"enabled": true, "max_order_notional": cfg.LiveTest.MaxOrderNotional, "symbols": cfg.LiveTest.Symbols}
		}
	}
	sort.Slice(running, func(i, j int) bool { return running[i].Config.HubSymbol < running[j].Config.HubSymbol })
	writeJSON(w, 200, map[string]any{"symbols": running, "waiting_restart": waiting, "accounts": accts,
		"live_test": lt, "version": o.Version})
}

// sameMapping compares what the Symbols tab edits (limits are edited live
// on Risk & Limits).
func sameMapping(a, b config.Instrument) bool {
	return a.InstID == b.InstID && a.InstType == b.InstType && a.TdMode == b.TdMode && a.Account == b.Account &&
		a.LotMultiplier.Equal(b.LotMultiplier) && a.MarketData == b.MarketData
}

func (c *Console) symbolLookup(w http.ResponseWriter, r *http.Request, _ *caller) {
	var in struct {
		InstID string `json:"inst_id"`
	}
	if err := decode(r, &in); err != nil {
		fail(w, 400, err.Error())
		return
	}
	id := strings.ToUpper(strings.TrimSpace(in.InstID))
	if id == "" {
		fail(w, 400, "type an OKX instrument, e.g. BTC-USDT")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	sp, err := c.o.Backend.LookupInstrument(ctx, id)
	if err != nil {
		fail(w, 422, err.Error())
		return
	}
	writeJSON(w, 200, sp)
}

func (c *Console) symbolRequest(w http.ResponseWriter, r *http.Request, who *caller) {
	var in struct {
		SymbolRequest
		Reason      string
		BaseVersion int64 `json:"base_version"`
	}
	if err := decode(r, &in); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if strings.TrimSpace(in.Reason) == "" {
		fail(w, 400, "give a reason")
		return
	}
	s := &in.Symbol
	s.HubSymbol = strings.TrimSpace(s.HubSymbol)
	s.InstID = strings.ToUpper(strings.TrimSpace(s.InstID))
	if !symbolRe.MatchString(s.HubSymbol) {
		fail(w, 400, "the Nexus symbol must be 1 to 32 letters, digits or . _ / - (e.g. BTCUSD)")
		return
	}
	switch in.Action {
	case "add", "edit", "remove":
	default:
		fail(w, 400, "action must be add, edit or remove")
		return
	}
	payload, _ := json.Marshal(in.SymbolRequest)
	ch, err := c.o.Store.CreateChange(r.Context(), Change{Kind: "symbol", Target: in.Action + " " + s.HubSymbol, Payload: payload,
		BaseVersion: in.BaseVersion, Status: ChangePending, RequestedBy: who.user.Username, RequestedAt: c.o.Now().UTC(), Reason: in.Reason})
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	c.applyNow(w, r, who, ch)
}

// currentSymbols is the config as the next start would build it, with the
// stored symbol overlay.
func (c *Console) currentSymbols(ctx context.Context) (*config.Config, Overlay, SymbolsOverlay, error) {
	o, err := c.o.Store.Overlay(ctx, OverlaySymbols)
	if err != nil {
		return nil, o, SymbolsOverlay{}, err
	}
	ov, err := decodeOverlay[SymbolsOverlay](o)
	if err != nil {
		return nil, o, ov, err
	}
	if ov.Symbols == nil {
		ov.Symbols = map[string]*config.Instrument{}
	}
	base, err := config.Load(c.o.ConfigPath)
	if err != nil {
		return nil, o, ov, err
	}
	acc, err := LoadStartAccounts(ctx, c.o.Store) // the accounts the next start will have
	if err != nil {
		return nil, o, ov, err
	}
	ApplyAccounts(base, acc)
	ApplySymbols(base, ov)
	return base, o, ov, nil
}

func (c *Console) applySymbol(ctx context.Context, ch Change, by string) (string, error) {
	var req SymbolRequest
	if err := json.Unmarshal(ch.Payload, &req); err != nil {
		return "", err
	}
	cfg, o, ov, err := c.currentSymbols(ctx)
	if err != nil {
		return "", err
	}
	if o.Version != ch.BaseVersion {
		return "", errors.New("symbols were changed after this page was opened; open Symbols again")
	}
	sym := req.Symbol.HubSymbol
	var cur *config.Instrument
	for i := range cfg.Instruments {
		if cfg.Instruments[i].HubSymbol == sym {
			cur = &cfg.Instruments[i]
		}
	}
	switch req.Action {
	case "remove":
		if cur == nil {
			return "", fmt.Errorf("there is no symbol %s", sym)
		}
		ov.Symbols[sym] = nil
	case "add", "edit":
		if req.Action == "add" && cur != nil {
			return "", fmt.Errorf("%s exists; use Edit", sym)
		}
		if req.Action == "edit" && cur == nil {
			return "", fmt.Errorf("there is no symbol %s", sym)
		}
		in := req.Symbol
		tctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		sp, err := c.o.Backend.LookupInstrument(tctx, in.InstID)
		cancel()
		if err != nil {
			return "", err
		}
		if sp.Problem != "" {
			return "", fmt.Errorf("%s cannot be traded through Nexus: %s", in.InstID, sp.Problem)
		}
		in.InstType = sp.InstType
		if in.InstType == "SPOT" {
			in.TdMode = "cash"
		} else if in.TdMode != "isolated" {
			in.TdMode = "cross"
		}
		if !in.LotMultiplier.IsPositive() {
			in.LotMultiplier = decimal.NewFromInt(1)
		}
		if cur != nil {
			// Edit changes the mapping only; limits and trading stay as
			// they are (Risk & Limits).
			x := *cur
			x.InstID, x.InstType, x.TdMode, x.Account, x.LotMultiplier, x.MarketData =
				in.InstID, in.InstType, in.TdMode, in.Account, in.LotMultiplier, in.MarketData
			in = x
		} else {
			in.Trading = false // turned on in Risk & Limits after the restart
			if !in.PriceCollarPct.IsPositive() {
				in.PriceCollarPct = decimal.RequireFromString("0.5")
			}
		}
		for _, other := range cfg.Instruments {
			if other.HubSymbol != sym && other.InstID == in.InstID {
				return "", fmt.Errorf("%s is already mapped to %s", in.InstID, other.HubSymbol)
			}
		}
		ov.Symbols[sym] = &in
	}
	// The whole config must stay valid, or the next start would fail.
	check, err := config.Load(c.o.ConfigPath)
	if err != nil {
		return "", err
	}
	acc, _ := LoadStartAccounts(ctx, c.o.Store)
	ApplyAccounts(check, acc)
	ApplySymbols(check, ov)
	if err := check.Validate(); err != nil {
		return "", err
	}
	doc, _ := json.Marshal(ov)
	if _, err := c.o.Store.PutOverlay(ctx, OverlaySymbols, doc, o.Version, by, c.o.Now().UTC()); err != nil {
		return "", err
	}
	msg := "saved; takes effect when Nexus restarts (Restart on Monitor)"
	if req.Action == "add" {
		msg += "; trading starts off: turn it on in Risk & Limits after the restart"
	}
	return msg, nil
}

// LookupWith looks an instrument up through an OKX instruments source.
func LookupWith(ctx context.Context, src instruments.Source, instID string) (OKXInstrument, error) {
	sp, err := instruments.Lookup(ctx, src, instID)
	if err != nil {
		return OKXInstrument{}, err
	}
	return OKXInstrumentOf(sp), nil
}
