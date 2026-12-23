package console

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
)

// Overlay names.
const (
	OverlayRisk     = "risk"
	OverlayAccounts = "accounts"
)

// RiskOverlay holds pre-trade limits edited in the console. It is applied
// on top of the config file at start, on every risk reload and on takeover;
// every node reads it from the shared store. Only limits the router
// applies live are here.
type RiskOverlay struct {
	// Defaults replaces risk.defaults when set.
	Defaults *config.ClientLimits `json:"defaults,omitempty"`
	// Clients / Groups replace or add entries; a null entry removes one.
	Clients map[string]*config.ClientLimits `json:"clients,omitempty"`
	Groups  map[string]*config.ClientLimits `json:"groups,omitempty"`
	// Instruments replace the limits of a Hub symbol.
	Instruments map[string]InstrumentLimits `json:"instruments,omitempty"`
	// FreeMarginFloors replace an account's free-margin floor (USD).
	FreeMarginFloors map[string]decimal.Decimal `json:"free_margin_floors,omitempty"`
}

// InstrumentLimits are the live-editable limits of one instrument.
type InstrumentLimits struct {
	Trading          bool            `json:"trading"`
	PriceCollarPct   decimal.Decimal `json:"price_collar_pct"`
	MaxOrderQty      decimal.Decimal `json:"max_order_qty"`
	MaxNetPosition   decimal.Decimal `json:"max_net_position"`
	MaxOrderNotional decimal.Decimal `json:"max_order_notional"`
}

// AccountsOverlay holds OKX accounts added or changed in the console.
// Accounts are structural: they take effect when a node starts.
type AccountsOverlay struct {
	Accounts map[string]config.Account `json:"accounts,omitempty"`
}

// ApplyRisk applies ov to c. Entries for symbols or accounts that c does
// not have are skipped and returned (e.g. an account added in the console
// that waits for a restart).
func ApplyRisk(c *config.Config, ov RiskOverlay) (skipped []string) {
	if ov.Defaults != nil {
		c.Risk.Defaults = *ov.Defaults
	}
	apply := func(dst *map[string]config.ClientLimits, src map[string]*config.ClientLimits) {
		if len(src) == 0 {
			return
		}
		m := map[string]config.ClientLimits{}
		for k, v := range *dst {
			m[k] = v
		}
		for k, v := range src {
			if v == nil {
				delete(m, k)
			} else {
				m[k] = *v
			}
		}
		*dst = m
	}
	apply(&c.Risk.Clients, ov.Clients)
	apply(&c.Risk.Groups, ov.Groups)
	for sym, l := range ov.Instruments {
		found := false
		for i := range c.Instruments {
			in := &c.Instruments[i]
			if in.HubSymbol != sym {
				continue
			}
			found = true
			in.Trading, in.PriceCollarPct, in.MaxOrderQty = l.Trading, l.PriceCollarPct, l.MaxOrderQty
			in.MaxNetPosition, in.MaxOrderNotional = l.MaxNetPosition, l.MaxOrderNotional
		}
		if !found {
			skipped = append(skipped, "instrument "+sym)
		}
	}
	for name, f := range ov.FreeMarginFloors {
		found := false
		for i := range c.Accounts {
			if c.Accounts[i].Name == name {
				c.Accounts[i].FreeMarginFloor, found = f, true
			}
		}
		if !found {
			skipped = append(skipped, "account "+name)
		}
	}
	sort.Strings(skipped)
	return skipped
}

// ApplyAccounts replaces or adds the overlay's accounts in c.
func ApplyAccounts(c *config.Config, ov AccountsOverlay) {
	names := make([]string, 0, len(ov.Accounts))
	for n := range ov.Accounts {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		a := ov.Accounts[n]
		a.Name = n
		replaced := false
		for i := range c.Accounts {
			if c.Accounts[i].Name == n {
				c.Accounts[i], replaced = a, true
			}
		}
		if !replaced {
			c.Accounts = append(c.Accounts, a)
		}
	}
}

// RiskView is the effective limits (file + overlay), as the console shows
// and edits them.
type RiskView struct {
	Defaults         config.ClientLimits            `json:"defaults"`
	Clients          map[string]config.ClientLimits `json:"clients"`
	Groups           map[string]config.ClientLimits `json:"groups"`
	Instruments      map[string]InstrumentLimits    `json:"instruments"`
	FreeMarginFloors map[string]decimal.Decimal     `json:"free_margin_floors"`
}

// ViewRisk returns the limits of c.
func ViewRisk(c *config.Config) RiskView {
	v := RiskView{Defaults: c.Risk.Defaults, Clients: map[string]config.ClientLimits{}, Groups: map[string]config.ClientLimits{},
		Instruments: map[string]InstrumentLimits{}, FreeMarginFloors: map[string]decimal.Decimal{}}
	for k, l := range c.Risk.Clients {
		v.Clients[k] = l
	}
	for k, l := range c.Risk.Groups {
		v.Groups[k] = l
	}
	for _, in := range c.Instruments {
		v.Instruments[in.HubSymbol] = InstrumentLimits{Trading: in.Trading, PriceCollarPct: in.PriceCollarPct,
			MaxOrderQty: in.MaxOrderQty, MaxNetPosition: in.MaxNetPosition, MaxOrderNotional: in.MaxOrderNotional}
	}
	for _, a := range c.Accounts {
		v.FreeMarginFloors[a.Name] = a.FreeMarginFloor
	}
	return v
}

// OverlayFromView turns a full edited view into the overlay that produces
// it on top of base (the config file): only differences are kept.
func OverlayFromView(base *config.Config, v RiskView) RiskOverlay {
	b := ViewRisk(base)
	var ov RiskOverlay
	if !sameLimits(b.Defaults, v.Defaults) {
		d := v.Defaults
		ov.Defaults = &d
	}
	diff := func(old, nw map[string]config.ClientLimits) map[string]*config.ClientLimits {
		out := map[string]*config.ClientLimits{}
		for k, l := range nw {
			if o, ok := old[k]; !ok || !sameLimits(o, l) {
				l := l
				out[k] = &l
			}
		}
		for k := range old {
			if _, ok := nw[k]; !ok {
				out[k] = nil
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	ov.Clients = diff(b.Clients, v.Clients)
	ov.Groups = diff(b.Groups, v.Groups)
	for sym, l := range v.Instruments {
		if o, ok := b.Instruments[sym]; ok && !sameInst(o, l) {
			if ov.Instruments == nil {
				ov.Instruments = map[string]InstrumentLimits{}
			}
			ov.Instruments[sym] = l
		}
	}
	for n, f := range v.FreeMarginFloors {
		if o, ok := b.FreeMarginFloors[n]; ok && !o.Equal(f) {
			if ov.FreeMarginFloors == nil {
				ov.FreeMarginFloors = map[string]decimal.Decimal{}
			}
			ov.FreeMarginFloors[n] = f
		}
	}
	return ov
}

func sameLimits(a, b config.ClientLimits) bool {
	return a.MaxOrderNotional.Equal(b.MaxOrderNotional) && a.NotionalPerMinute.Equal(b.NotionalPerMinute) && a.OrdersPerSecond == b.OrdersPerSecond
}

func sameInst(a, b InstrumentLimits) bool {
	return a.Trading == b.Trading && a.PriceCollarPct.Equal(b.PriceCollarPct) && a.MaxOrderQty.Equal(b.MaxOrderQty) &&
		a.MaxNetPosition.Equal(b.MaxNetPosition) && a.MaxOrderNotional.Equal(b.MaxOrderNotional)
}

// CheckRiskView rejects negative limits.
func CheckRiskView(v RiskView) error {
	neg := func(what string, d decimal.Decimal) error {
		if d.IsNegative() {
			return fmt.Errorf("%s must not be negative", what)
		}
		return nil
	}
	checkCL := func(who string, l config.ClientLimits) error {
		if err := neg(who+" max order notional", l.MaxOrderNotional); err != nil {
			return err
		}
		if err := neg(who+" notional per minute", l.NotionalPerMinute); err != nil {
			return err
		}
		if l.OrdersPerSecond < 0 {
			return fmt.Errorf("%s orders per second must not be negative", who)
		}
		return nil
	}
	if err := checkCL("default", v.Defaults); err != nil {
		return err
	}
	for k, l := range v.Clients {
		if err := checkCL("client "+k, l); err != nil {
			return err
		}
	}
	for k, l := range v.Groups {
		if err := checkCL("group "+k, l); err != nil {
			return err
		}
	}
	for s, l := range v.Instruments {
		for what, d := range map[string]decimal.Decimal{"price collar": l.PriceCollarPct, "max order qty": l.MaxOrderQty,
			"max net position": l.MaxNetPosition, "max order notional": l.MaxOrderNotional} {
			if err := neg(s+" "+what, d); err != nil {
				return err
			}
		}
	}
	for n, f := range v.FreeMarginFloors {
		if err := neg(n+" free-margin floor", f); err != nil {
			return err
		}
	}
	return nil
}

func decodeOverlay[T any](o Overlay) (T, error) {
	var v T
	if len(o.Doc) == 0 {
		return v, nil
	}
	err := json.Unmarshal(o.Doc, &v)
	return v, err
}
