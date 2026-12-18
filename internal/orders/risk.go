package orders

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"
	"golang.org/x/time/rate"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/instruments"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

// RiskConfig is the hot-reloadable part of the configuration.
type RiskConfig struct {
	Routes      []config.Route
	Defaults    config.ClientLimits
	Clients     map[string]config.ClientLimits
	Floors      map[string]decimal.Decimal // account -> free margin floor (USD)
	Instruments map[string]InstLimits      // Hub symbol -> limits
}

// InstLimits are the per-instrument limits that can change at run time.
type InstLimits struct {
	Trading          bool
	MaxOrderQty      decimal.Decimal // base units
	MaxNetPosition   decimal.Decimal // base units, per sub-account
	MaxOrderNotional decimal.Decimal // quote currency; 0 = none
	PriceCollarPct   decimal.Decimal
}

// RiskFromConfig extracts the hot-reloadable settings.
func RiskFromConfig(c *config.Config) RiskConfig {
	rc := RiskConfig{Routes: c.Routes, Defaults: c.Risk.Defaults, Clients: c.Risk.Clients,
		Floors: map[string]decimal.Decimal{}, Instruments: map[string]InstLimits{}}
	for _, a := range c.Accounts {
		rc.Floors[a.Name] = a.FreeMarginFloor
	}
	for _, in := range c.Instruments {
		rc.Instruments[in.HubSymbol] = InstLimits{Trading: in.Trading, MaxOrderQty: in.MaxOrderQty, MaxNetPosition: in.MaxNetPosition,
			MaxOrderNotional: in.MaxOrderNotional, PriceCollarPct: in.PriceCollarPct}
	}
	return rc
}

// AccountSnapshot is an OKX account read (balance + positions), taken by
// the bridge's poller.
type AccountSnapshot struct {
	Account    string
	Time       time.Time                  // when the read was started
	FreeMargin decimal.Decimal            // USD: adjEq - imr, or totalEq in simple mode
	Cash       map[string]decimal.Decimal // ccy -> cash balance (spot positions)
	Contracts  map[string]decimal.Decimal // instId -> net contracts (derivatives)
}

// KillSwitch blocks new orders (and amends) in its scope and cancels the
// scope's working orders when turned on.
type KillSwitch struct {
	Scope  string    // "global", "symbol" or "client"
	Value  string    // Hub symbol or OnBehalfOfCompID; "" for global
	On     bool      `json:",omitempty"`
	Reason string    `json:",omitempty"`
	By     string    `json:",omitempty"`
	At     time.Time `json:",omitempty"`
}

func (k KillSwitch) key() string {
	if k.Scope == "global" {
		return "global"
	}
	return k.Scope + ":" + k.Value
}

func (k KillSwitch) covers(o *order) bool {
	switch k.Scope {
	case "global":
		return true
	case "symbol":
		return o.in.Symbol == k.Value
	case "client":
		return o.in.OnBehalfOf == k.Value
	}
	return false
}

// PositionView is one row of the positions report.
type PositionView struct {
	Account string
	Symbol  string
	InstID  string
	// Position in base units: account snapshot plus fills since.
	Position decimal.Decimal
	// Working buy and sell quantity (base units) of open orders.
	WorkingBuy, WorkingSell decimal.Decimal
	AsOf                    time.Time
	Known                   bool
}

type fillMark struct {
	at   time.Time
	key  string // account|instId
	base decimal.Decimal
}

type notionalMark struct {
	at time.Time
	n  decimal.Decimal
}

// riskState is owned by the Run goroutine.
type riskState struct {
	cfg       RiskConfig
	kills     map[string]KillSwitch
	snaps     map[string]AccountSnapshot
	fills     []fillMark
	rates     map[string]*rate.Limiter // client -> orders/s
	rateLimit map[string]int
	notional  map[string][]notionalMark // client -> last 60 s
}

func newRiskState() riskState {
	return riskState{kills: map[string]KillSwitch{}, snaps: map[string]AccountSnapshot{},
		rates: map[string]*rate.Limiter{}, rateLimit: map[string]int{}, notional: map[string][]notionalMark{}}
}

var nilCtx = context.Background()

// SnapshotMaxAge: older account data is treated as unknown (fail closed).
const SnapshotMaxAge = time.Minute

// ---- public entry points ----

// SetRisk installs (or hot-reloads) risk settings.
func (r *Router) SetRisk(rc RiskConfig) bool {
	return r.do(func() {
		r.risk.cfg = rc
		r.risk.rates, r.risk.rateLimit = map[string]*rate.Limiter{}, map[string]int{}
	})
}

// SetRiskUnstarted installs risk settings before Run starts.
func (r *Router) SetRiskUnstarted(rc RiskConfig) { r.risk.cfg = rc }

// OnAccountState feeds an account snapshot (balance + positions).
func (r *Router) OnAccountState(s AccountSnapshot) {
	r.do(func() {
		r.risk.snaps[s.Account] = s
		// Fills older than the oldest snapshot are in every snapshot.
		oldest := s.Time
		for _, sn := range r.risk.snaps {
			if sn.Time.Before(oldest) {
				oldest = sn.Time
			}
		}
		keep := r.risk.fills[:0]
		for _, f := range r.risk.fills {
			if f.at.After(oldest.Add(-time.Second)) {
				keep = append(keep, f)
			}
		}
		r.risk.fills = keep
	})
}

// SetKillSwitch turns a kill switch on or off. Turning it on cancels the
// scope's working orders. It is journaled (survives failover). It returns
// the number of cancels sent.
func (r *Router) SetKillSwitch(k KillSwitch) (int, error) {
	switch k.Scope {
	case "global":
		k.Value = ""
	case "symbol", "client":
		if k.Value == "" {
			return 0, fmt.Errorf("kill switch scope %s needs a value", k.Scope)
		}
	default:
		return 0, fmt.Errorf("kill switch scope must be global, symbol or client")
	}
	if k.At.IsZero() {
		k.At = r.d.Now().UTC()
	}
	n := 0
	var jerr error
	ok := r.do(func() { n, jerr = r.setKill(k) })
	if !ok {
		return 0, fmt.Errorf("router busy")
	}
	return n, jerr
}

// setKill journals and applies a kill switch change (Run goroutine).
func (r *Router) setKill(k KillSwitch) (int, error) {
	if err := r.journal(jKill, k); err != nil {
		return 0, err
	}
	return r.applyKill(k, true), nil
}

// KillSwitches lists the active kill switches.
func (r *Router) KillSwitches() []KillSwitch {
	var out []KillSwitch
	r.do(func() {
		for _, k := range r.risk.kills {
			out = append(out, k)
		}
	})
	sort.Slice(out, func(i, j int) bool { return out[i].key() < out[j].key() })
	return out
}

// EnforceKillSwitches cancels working orders covered by an active kill
// switch (after a failover: the old node may have died before cancelling).
func (r *Router) EnforceKillSwitches() int {
	n := 0
	r.do(func() {
		for _, k := range r.risk.kills {
			n += r.cancelScope(k)
		}
	})
	return n
}

// Positions reports positions per account and symbol, from the last account
// snapshot plus the fills since.
func (r *Router) Positions() []PositionView {
	var out []PositionView
	r.do(func() {
		seen := map[string]bool{}
		for _, o := range r.byOKX {
			k := o.account + "|" + o.in.Symbol
			if !seen[k] {
				seen[k] = true
				out = append(out, r.position(o.account, o.ent))
			}
		}
		for _, e := range r.d.Instruments.All() {
			acct := r.route("", e.Config.HubSymbol, e.Config.Account)
			k := acct + "|" + e.Config.HubSymbol
			if !seen[k] {
				seen[k] = true
				out = append(out, r.position(acct, e))
			}
		}
	})
	sort.Slice(out, func(i, j int) bool {
		if out[i].Symbol != out[j].Symbol {
			return out[i].Symbol < out[j].Symbol
		}
		return out[i].Account < out[j].Account
	})
	return out
}

// ---- checks (Run goroutine) ----

func (r *Router) lim(e instruments.Entry) InstLimits {
	if l, ok := r.risk.cfg.Instruments[e.Config.HubSymbol]; ok {
		return l
	}
	c := e.Config
	return InstLimits{Trading: c.Trading, MaxOrderQty: c.MaxOrderQty, MaxNetPosition: c.MaxNetPosition,
		MaxOrderNotional: c.MaxOrderNotional, PriceCollarPct: c.PriceCollarPct}
}

// route picks the OKX account for a client's order on a symbol.
func (r *Router) route(client, symbol, def string) string {
	for _, rt := range r.risk.cfg.Routes {
		if (rt.OnBehalfOf == "" || rt.OnBehalfOf == client) && (rt.Symbol == "" || rt.Symbol == symbol) {
			return rt.Account
		}
	}
	return def
}

func (r *Router) clientLimits(client string) config.ClientLimits {
	if l, ok := r.risk.cfg.Clients[client]; ok {
		return l
	}
	return r.risk.cfg.Defaults
}

func (r *Router) killed(symbol, client string) (KillSwitch, bool) {
	for _, k := range []string{"global", "symbol:" + symbol, "client:" + client} {
		if ks, ok := r.risk.kills[k]; ok {
			return ks, true
		}
	}
	return KillSwitch{}, false
}

func (r *Router) applyKill(k KillSwitch, cancel bool) int {
	if !k.On {
		delete(r.risk.kills, k.key())
		r.d.Log.Warn("AUDIT kill switch off", "scope", k.Scope, "value", k.Value, "by", k.By, "reason", k.Reason)
		return 0
	}
	r.risk.kills[k.key()] = k
	r.d.Log.Warn("AUDIT kill switch ON", "scope", k.Scope, "value", k.Value, "by", k.By, "reason", k.Reason)
	if !cancel {
		return 0
	}
	return r.cancelScope(k)
}

func (r *Router) cancelScope(k KillSwitch) int {
	n := 0
	reason := "kill switch " + k.key()
	if k.Reason != "" {
		reason += ": " + k.Reason
	}
	for _, o := range r.byOKX {
		if o.final || !k.covers(o) || (o.pend != nil && o.pend.kind != 'r') {
			continue
		}
		if o.pend != nil {
			_ = r.journal(jPendClear, jIDRec{OKXID: o.okxID})
			delete(r.reqs, o.pend.id)
			r.cxlReject(o.in.Session, o.in.OnBehalfOf, o.in.Account, o.pend.clOrdID, o.in.ClOrdID, o, RespToReplace, CxlOther, "amend superseded: "+reason)
			o.pend = nil
		}
		if r.sendCancel(nilCtx, o, &pending{kind: 'x', clOrdID: reason}) {
			n++
		}
	}
	return n
}

// position returns the account's position in the instrument, in base units.
func (r *Router) position(acct string, e instruments.Entry) PositionView {
	pv := PositionView{Account: acct, Symbol: e.Config.HubSymbol, InstID: e.Config.InstID}
	if s, ok := r.risk.snaps[acct]; ok {
		pv.Known, pv.AsOf = true, s.Time
		if e.Spec.IsDerivative() {
			pv.Position = e.Spec.SzToBase(s.Contracts[e.Config.InstID])
		} else {
			pv.Position = s.Cash[strings.SplitN(e.Config.InstID, "-", 2)[0]]
		}
		key := acct + "|" + e.Config.InstID
		for _, f := range r.risk.fills {
			if f.key == key && f.at.After(s.Time) {
				pv.Position = pv.Position.Add(f.base)
			}
		}
	}
	for _, o := range r.byOKX {
		if o.final || o.account != acct || o.ent.Config.InstID != e.Config.InstID {
			continue
		}
		leaves := o.baseQty.Sub(o.cumBase)
		if !leaves.IsPositive() {
			continue
		}
		if o.in.Side == SideBuy {
			pv.WorkingBuy = pv.WorkingBuy.Add(leaves)
		} else {
			pv.WorkingSell = pv.WorkingSell.Add(leaves)
		}
	}
	return pv
}

// recordFill keeps the position current between account snapshots.
func (r *Router) recordFill(o *order, base decimal.Decimal) {
	if o.in.Side == SideSell {
		base = base.Neg()
	}
	r.risk.fills = append(r.risk.fills, fillMark{at: r.d.Now(), key: o.account + "|" + o.ent.Config.InstID, base: base})
}

// preTrade runs the risk checks for a new order (or the increase of an
// amend: extra = additional base quantity). It returns a reject text or "".
func (r *Router) preTrade(acct string, e instruments.Entry, client string, side byte, extra, notional decimal.Decimal, isNew bool) string {
	sym := e.Config.HubSymbol
	if k, ok := r.killed(sym, client); ok {
		return "kill switch " + k.key() + " is on" + reasonSuffix(k.Reason)
	}
	l := r.lim(e)
	if l.MaxOrderNotional.IsPositive() && notional.GreaterThan(l.MaxOrderNotional) {
		return fmt.Sprintf("order notional %s exceeds the %s limit of %s", notional.StringFixed(2), sym, l.MaxOrderNotional)
	}
	cl := r.clientLimits(client)
	if cl.MaxOrderNotional.IsPositive() && notional.GreaterThan(cl.MaxOrderNotional) {
		return fmt.Sprintf("client limit: order notional %s exceeds %s", notional.StringFixed(2), cl.MaxOrderNotional)
	}
	now := r.d.Now()
	if isNew && cl.NotionalPerMinute.IsPositive() {
		sum := decimal.Zero
		for _, m := range r.risk.notional[client] {
			if now.Sub(m.at) < time.Minute {
				sum = sum.Add(m.n)
			}
		}
		if sum.Add(notional).GreaterThan(cl.NotionalPerMinute) {
			return fmt.Sprintf("client limit: notional per minute would be %s (limit %s)", sum.Add(notional).StringFixed(2), cl.NotionalPerMinute)
		}
	}
	snap, ok := r.risk.snaps[acct]
	if r.d.RequireAccountState && (!ok || now.Sub(snap.Time) > SnapshotMaxAge) {
		return "OKX account " + acct + " position and margin unknown or stale; order not sent"
	}
	if ok {
		if floor := r.risk.cfg.Floors[acct]; floor.IsPositive() && snap.FreeMargin.LessThan(floor) {
			return fmt.Sprintf("OKX account %s free margin %s is below the floor %s", acct, snap.FreeMargin.StringFixed(2), floor)
		}
		if l.MaxNetPosition.IsPositive() {
			pv := r.position(acct, e)
			if side == SideBuy {
				if worst := pv.Position.Add(pv.WorkingBuy).Add(extra); worst.GreaterThan(l.MaxNetPosition) {
					return fmt.Sprintf("net position limit: %s %s could reach %s on %s (limit %s)", sym, "long", worst, acct, l.MaxNetPosition)
				}
			} else if worst := pv.Position.Sub(pv.WorkingSell).Sub(extra); worst.LessThan(l.MaxNetPosition.Neg()) {
				return fmt.Sprintf("net position limit: %s %s could reach %s on %s (limit -%s)", sym, "short", worst, acct, l.MaxNetPosition)
			}
		}
	}
	if cl.OrdersPerSecond > 0 {
		lim := r.risk.rates[client]
		if lim == nil || r.risk.rateLimit[client] != cl.OrdersPerSecond {
			lim = okx.WindowLimiter(cl.OrdersPerSecond, time.Second)
			r.risk.rates[client], r.risk.rateLimit[client] = lim, cl.OrdersPerSecond
		}
		if !lim.AllowN(now, 1) {
			return fmt.Sprintf("client limit: more than %d orders per second", cl.OrdersPerSecond)
		}
	}
	return ""
}

// recordNotional counts an accepted order against its client's minute.
func (r *Router) recordNotional(client string, n decimal.Decimal) {
	now := r.d.Now()
	ms := r.risk.notional[client]
	keep := ms[:0]
	for _, m := range ms {
		if now.Sub(m.at) < time.Minute {
			keep = append(keep, m)
		}
	}
	r.risk.notional[client] = append(keep, notionalMark{at: now, n: n})
}

func reasonSuffix(s string) string {
	if s == "" {
		return ""
	}
	return " (" + s + ")"
}
