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
	Groups      map[string]config.ClientLimits
	Floors      map[string]decimal.Decimal // account -> free margin floor (USD)
	Instruments map[string]InstLimits      // Hub symbol -> limits
	// Markets are OKX markets (okx_markets) switched on for trading by
	// risk.markets; on a live-test node they may trade without being in
	// live_test.symbols (the value cap still applies).
	Markets map[string]bool
	// LiveTestMaxNotional, when > 0, replaces the live-test per-order value
	// cap (live_test.max_order_notional, changeable on the Symbols tab).
	LiveTestMaxNotional decimal.Decimal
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
	rc := RiskConfig{Routes: c.Routes, Defaults: c.Risk.Defaults, Clients: c.Risk.Clients, Groups: c.Risk.Groups,
		Floors: map[string]decimal.Decimal{}, Instruments: map[string]InstLimits{}}
	for _, a := range c.Accounts {
		rc.Floors[a.Name] = a.FreeMarginFloor
	}
	for _, in := range c.Instruments {
		rc.Instruments[in.HubSymbol] = InstLimits{Trading: in.Trading, MaxOrderQty: in.MaxOrderQty, MaxNetPosition: in.MaxNetPosition,
			MaxOrderNotional: in.MaxOrderNotional, PriceCollarPct: in.PriceCollarPct}
	}
	if c.LiveTest.Enabled {
		rc.LiveTestMaxNotional = c.LiveTest.MaxOrderNotional
	}
	if c.OKXMarkets.Enabled {
		rc.Markets = map[string]bool{}
		for sym, l := range c.Risk.Markets {
			if _, own := rc.Instruments[sym]; own {
				continue // an instrument configured under this name keeps its limits
			}
			rc.Instruments[sym] = InstLimits{Trading: l.Trading, MaxOrderQty: l.MaxOrderQty, MaxNetPosition: l.MaxNetPosition,
				MaxOrderNotional: l.MaxOrderNotional, PriceCollarPct: l.PriceCollarPct}
			if l.Trading {
				rc.Markets[sym] = true
			}
		}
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
	// OKX's own figures, shown with positions (not used for risk):
	// spot average cost and unrealized PnL by coin (USD), derivatives
	// average open price and unrealized PnL by instId.
	SpotAvgPx, SpotUpl map[string]decimal.Decimal
	PosAvgPx, PosUpl   map[string]decimal.Decimal
}

// KillSwitch blocks new orders (and amends) in its scope and cancels the
// scope's working orders when turned on.
type KillSwitch struct {
	Scope  string    // "global", "symbol", "client" or "account"
	Value  string    // Hub symbol, client or OKX account name; "" for global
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
	case "account":
		return o.account == k.Value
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
	// Type is Spot, Perp or Future.
	Type string
	// AvgPx and UPL are OKX's average price and unrealized PnL of the
	// position (spot: average cost and PnL in USD), when OKX gives them.
	AvgPx, UPL decimal.Decimal
	// Dust: a non-zero position smaller than OKX's minimum order size (a
	// leftover after closing, e.g. the spot fee cover); counts as closed.
	Dust bool
}

// riskState is owned by the Run goroutine.
type riskState struct {
	cfg       RiskConfig
	kills     map[string]KillSwitch
	snaps     map[string]AccountSnapshot
	fills     map[string]*series       // account|instId -> signed base fills since the oldest snapshot
	rates     map[string]*rate.Limiter // client -> orders/s
	rateLimit map[string]int
	notional  map[string]*series   // client -> accepted notional, last 60 s
	seen      map[string]time.Time // client -> last order (rate limiter pruning)
	// working holds the leaves of live orders by account|instId (buy, sell),
	// kept current on every change so the position check is O(1).
	working map[string]*[2]decimal.Decimal
}

func newRiskState() riskState {
	return riskState{kills: map[string]KillSwitch{}, snaps: map[string]AccountSnapshot{},
		rates: map[string]*rate.Limiter{}, rateLimit: map[string]int{}, notional: map[string]*series{}, fills: map[string]*series{}, seen: map[string]time.Time{},
		working: map[string]*[2]decimal.Decimal{}}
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

// SetObserve replaces the latency hook (before Run).
func (r *Router) SetObserve(f func(stage string, d time.Duration)) { r.d.Observe = f }

// SetOnFill sets the fill hook (before Run).
func (r *Router) SetOnFill(f func(FillRecord)) { r.d.OnFill = f }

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
		for _, sr := range r.risk.fills {
			sr.prune(oldest.Add(-time.Second))
		}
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
	case "account":
		if _, ok := r.d.Gateways[k.Value]; !ok {
			return 0, fmt.Errorf("no OKX account %q", k.Value)
		}
	default:
		return 0, fmt.Errorf("kill switch scope must be global, symbol, client or account")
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
//
// A kill switch fails closed: if the journal is down it is applied on this
// node at once (orders blocked, working orders cancelled) and journaled as
// soon as the journal is back; the error tells the operator it will not
// survive a failover until then.
func (r *Router) setKill(k KillSwitch) (int, error) {
	if err := r.journalNow(jKill, k); err != nil {
		r.journalLater(jKill, k, nil, "kill switch "+k.key())
		return r.applyKill(k, true), fmt.Errorf("kill switch applied on this node but not yet journaled (%v): it is retried; until then it would not survive a failover", err)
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
		// One row per account and position: a spot coin once (the coin held
		// is shared by every market quoting it), a derivative per contract.
		// Only what is open: a position of at least OKX's minimum order size,
		// or working orders.
		seen := map[string]bool{}
		add := func(acct string, e instruments.Entry) {
			k := acct + "|" + positionKey(e)
			if seen[k] {
				return
			}
			pv := r.position(acct, e)
			if (pv.Position.IsZero() || pv.Dust) && pv.WorkingBuy.IsZero() && pv.WorkingSell.IsZero() {
				return
			}
			seen[k] = true
			out = append(out, pv)
		}
		for _, o := range r.byOKX { // markets with working orders first
			if !o.final {
				add(o.account, o.ent)
			}
		}
		// Every account a symbol can be routed to: its own, and the accounts
		// of the routing rules naming it or no symbol.
		for _, e := range r.d.Instruments.All() {
			if !r.lim(e).Trading && !e.Spec.IsDerivative() {
				continue // spot coins show on the markets switched on
			}
			add(r.route("", e.Config.HubSymbol, e.Config.Account), e)
			for _, rt := range r.risk.cfg.Routes {
				if rt.Symbol == "" || rt.Symbol == e.Config.HubSymbol {
					add(rt.Account, e)
				}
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

func (r *Router) clientLimits(client, group string) config.ClientLimits {
	if l, ok := r.risk.cfg.Clients[client]; ok {
		return l
	}
	if l, ok := r.risk.cfg.Groups[group]; ok && group != "" {
		return l
	}
	return r.risk.cfg.Defaults
}

func (r *Router) killed(symbol, client, account string) (KillSwitch, bool) {
	for _, k := range []string{"global", "symbol:" + symbol, "client:" + client, "account:" + account} {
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
	for _, o := range r.live {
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
	pv := PositionView{Account: acct, Symbol: e.Config.HubSymbol, InstID: e.Config.InstID, Type: productType(e.Spec.InstType)}
	if s, ok := r.risk.snaps[acct]; ok {
		pv.Known, pv.AsOf = true, s.Time
		if e.Spec.IsDerivative() {
			pv.Position = e.Spec.SzToBase(s.Contracts[e.Config.InstID])
			pv.AvgPx, pv.UPL = s.PosAvgPx[e.Config.InstID], s.PosUpl[e.Config.InstID]
		} else {
			coin := strings.SplitN(e.Config.InstID, "-", 2)[0]
			pv.Position = s.Cash[coin]
			pv.AvgPx, pv.UPL = s.SpotAvgPx[coin], s.SpotUpl[coin]
		}
		if sr := r.risk.fills[acct+"|"+e.Config.InstID]; sr != nil {
			pv.Position = pv.Position.Add(sr.sumAfter(s.Time))
		}
	}
	if w := r.risk.working[acct+"|"+e.Config.InstID]; w != nil {
		pv.WorkingBuy, pv.WorkingSell = w[0], w[1]
	}
	if min := e.Spec.SzToBase(e.Spec.MinSz); !pv.Position.IsZero() && min.IsPositive() && pv.Position.Abs().LessThan(min) {
		pv.Dust = true
	}
	if tick := e.Spec.TickSz; tick.IsPositive() && !pv.AvgPx.IsZero() {
		pv.AvgPx = pv.AvgPx.Round(-tick.Exponent()) // OKX's average to the market's price step
	}
	return pv
}

// positionKey: a spot position is the base coin held, a derivative its
// contract.
func positionKey(e instruments.Entry) string {
	if e.Spec.IsDerivative() {
		return e.Config.InstID
	}
	return "coin:" + strings.SplitN(e.Config.InstID, "-", 2)[0]
}

func productType(instType string) string {
	switch instType {
	case "SWAP":
		return "Perp"
	case "FUTURES":
		return "Future"
	default:
		return "Spot"
	}
}

// pruneClients drops per-client state that no longer matters: rate
// limiters idle long enough to be full again, and notional windows with
// nothing in the last minute (FXCubic clients are retail accounts: many).
func (r *Router) pruneClients(now time.Time) {
	for c, t := range r.risk.seen {
		if now.Sub(t) > 10*time.Second {
			delete(r.risk.seen, c)
			delete(r.risk.rates, c)
			delete(r.risk.rateLimit, c)
		}
	}
	for c, sr := range r.risk.notional {
		sr.prune(now.Add(-time.Minute))
		if len(sr.at) == 0 {
			delete(r.risk.notional, c)
		}
	}
}

// addWorking counts a newly registered order in the working totals.
func (r *Router) addWorking(o *order) { r.syncWorking(o) }

// syncWorking brings the working totals in line with o's leaves (zero once
// final). Call after every change to baseQty, cumBase or final.
func (r *Router) syncWorking(o *order) {
	if o.final {
		delete(r.live, o.okxID)
	} else {
		r.live[o.okxID] = o
	}
	leaves := decimal.Zero
	if !o.final {
		if l := o.baseQty.Sub(o.cumBase); l.IsPositive() {
			leaves = l
		}
	}
	if leaves.Equal(o.counted) {
		return
	}
	k := o.account + "|" + o.ent.Config.InstID
	w := r.risk.working[k]
	if w == nil {
		w = &[2]decimal.Decimal{}
		r.risk.working[k] = w
	}
	i := 0
	if o.in.Side != SideBuy {
		i = 1
	}
	w[i] = w[i].Sub(o.counted).Add(leaves)
	o.counted = leaves
}

// unrecordNotional releases the notional of an order that was not sent
// (recorded at t).
func (r *Router) unrecordNotional(client string, t time.Time, n decimal.Decimal) {
	if sr := r.risk.notional[client]; sr != nil {
		sr.add(t, n.Neg())
	}
}

// recordFill keeps the position current between account snapshots.
func (r *Router) recordFill(o *order, base decimal.Decimal) {
	if o.in.Side == SideSell {
		base = base.Neg()
	}
	k := o.account + "|" + o.ent.Config.InstID
	sr := r.risk.fills[k]
	if sr == nil {
		sr = &series{}
		r.risk.fills[k] = sr
	}
	at := r.d.Now()
	if r.replaying && !r.replayAt.IsZero() {
		at = r.replayAt // a replayed fill happened when it was journaled
	}
	sr.add(at, base)
}

// preTrade runs the risk checks for a new order (or the increase of an
// amend: extra = additional base quantity). It returns a reject text or "".
func (r *Router) preTrade(acct string, e instruments.Entry, client, group string, side byte, extra, notional decimal.Decimal, isNew bool) string {
	sym := e.Config.HubSymbol
	if k, ok := r.killed(sym, client, acct); ok {
		return "kill switch " + k.key() + " is on" + reasonSuffix(k.Reason)
	}
	l := r.lim(e)
	if l.MaxOrderNotional.IsPositive() && notional.GreaterThan(l.MaxOrderNotional) {
		return fmt.Sprintf("order notional %s exceeds the %s limit of %s", notional.StringFixed(2), sym, l.MaxOrderNotional)
	}
	cl := r.clientLimits(client, group)
	if cl.MaxOrderNotional.IsPositive() && notional.GreaterThan(cl.MaxOrderNotional) {
		return fmt.Sprintf("client limit: order notional %s exceeds %s", notional.StringFixed(2), cl.MaxOrderNotional)
	}
	now := r.d.Now()
	if isNew && cl.NotionalPerMinute.IsPositive() {
		sum := decimal.Zero
		if sr := r.risk.notional[client]; sr != nil {
			sum = sr.sumAfter(now.Add(-time.Minute))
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
		r.risk.seen[client] = now
		if !lim.AllowN(now, 1) {
			return fmt.Sprintf("client limit: more than %d orders per second", cl.OrdersPerSecond)
		}
	}
	return ""
}

// recordNotional counts an accepted order against its client's minute.
func (r *Router) recordNotional(client string, n decimal.Decimal) time.Time {
	now := r.d.Now()
	sr := r.risk.notional[client]
	if sr == nil {
		sr = &series{}
		r.risk.notional[client] = sr
	}
	sr.prune(now.Add(-time.Minute))
	sr.add(now, n)
	return now
}

func reasonSuffix(s string) string {
	if s == "" {
		return ""
	}
	return " (" + s + ")"
}
