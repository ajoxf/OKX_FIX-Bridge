package orders

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/instruments"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

// Config for the router.
type Config struct {
	QueueSize    int           // bounded event queue (default 10000)
	ExpTime      time.Duration // OKX expTime offset (default 1 s)
	AckTimeout   time.Duration // wait for a WS ack before looking the order up
	LookupWindow time.Duration // after this, "no record at OKX" means Rejected
	LookupEvery  time.Duration // retry interval for lookups (default 500 ms)
}

// Deps are the router's collaborators.
type Deps struct {
	Instruments *instruments.Service
	Prices      Prices
	Gateways    map[string]Gateway // by OKX account name
	PosMode     func(account string) string
	Lookup      Lookup
	Reporter    Reporter
	IDs         *okx.ClOrdIDGen
	Log         *slog.Logger
	Now         func() time.Time
	// LiveTest, when set, caps orders on a LIVE OKX account used for testing.
	LiveTest *LiveTestCap
}

// LiveTestCap limits a test bridge that trades real funds.
type LiveTestCap struct {
	MaxNotional decimal.Decimal // per order, quote currency
	Symbols     map[string]bool
}

type order struct {
	in      NewOrder
	ent     instruments.Entry
	okxID   string // OKX clOrdId
	ordID   string // OKX ordId
	baseQty decimal.Decimal

	cumBase decimal.Decimal // base units reported to the Hub as filled
	fillSum decimal.Decimal // sum of distinct OKX fills seen
	avgPx   string
	trades  map[string]bool

	sentAt       time.Time
	ackDeadline  time.Time
	acked        bool
	sentNew      bool
	final        bool
	status       byte
	lookupBusy   bool
	nextLookup   time.Time
	uncertainLog bool
}

type event struct {
	newOrder *NewOrder
	resp     *okx.OpResponse
	update   *okx.OrderUpdate
	lookup   *lookupResult
}

type lookupResult struct {
	okxID string
	u     okx.OrderUpdate
	err   error
}

// Stats for the console.
type Stats struct {
	Received, Rejected, Sent, Filled, Canceled, Lookups, Unexplained uint64
}

// Router owns all order state. Create with New, start Run.
type Router struct {
	cfg Config
	d   Deps
	ev  chan event

	// Owned by the Run goroutine only.
	byOKX map[string]*order
	byHub map[string]*order // session|ClOrdID
	stats Stats
	statC chan chan Stats
}

// New creates a router.
func New(cfg Config, d Deps) *Router {
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 10000
	}
	if cfg.ExpTime <= 0 {
		cfg.ExpTime = time.Second
	}
	if cfg.AckTimeout <= 0 {
		cfg.AckTimeout = 500 * time.Millisecond
	}
	if cfg.LookupWindow <= 0 {
		cfg.LookupWindow = 5 * time.Second
	}
	if cfg.LookupEvery <= 0 {
		cfg.LookupEvery = 500 * time.Millisecond
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	return &Router{cfg: cfg, d: d, ev: make(chan event, cfg.QueueSize),
		byOKX: map[string]*order{}, byHub: map[string]*order{}, statC: make(chan chan Stats)}
}

// Submit enqueues a new order. If the queue is full the order is rejected
// at once (back-pressure), never buffered.
func (r *Router) Submit(n NewOrder) {
	select {
	case r.ev <- event{newOrder: &n}:
	default:
		r.d.Reporter.Report(r.rejectReport(n, "bridge busy: order queue full, not sent to OKX"))
	}
}

// OnResponse is wired to every PrivateWS.OnResponse.
func (r *Router) OnResponse(_ string, resp okx.OpResponse) { r.ev <- event{resp: &resp} }

// OnOrder is wired to every PrivateWS.OnOrder.
func (r *Router) OnOrder(_ string, u okx.OrderUpdate) { r.ev <- event{update: &u} }

// Stats returns counters (served by the Run goroutine).
func (r *Router) Stats() Stats {
	c := make(chan Stats, 1)
	select {
	case r.statC <- c:
		return <-c
	case <-time.After(time.Second):
		return Stats{}
	}
}

// Run processes events until ctx ends.
func (r *Router) Run(ctx context.Context) {
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-r.ev:
			r.handle(ctx, e)
		case <-t.C:
			r.checkAcks(ctx)
		case c := <-r.statC:
			c <- r.stats
		}
	}
}

func (r *Router) handle(ctx context.Context, e event) {
	switch {
	case e.newOrder != nil:
		r.onNew(*e.newOrder)
	case e.resp != nil:
		r.onResponse(*e.resp)
	case e.update != nil:
		r.onUpdate(*e.update)
	case e.lookup != nil:
		r.onLookup(ctx, *e.lookup)
	}
}

// ---- new orders ----

func hubKey(session, clOrdID string) string { return session + "|" + clOrdID }

func (r *Router) reject(n NewOrder, format string, a ...any) {
	r.stats.Rejected++
	r.d.Reporter.Report(r.rejectReport(n, fmt.Sprintf(format, a...)))
}

func (r *Router) rejectReport(n NewOrder, text string) ExecReport {
	return ExecReport{
		Session: n.Session, OnBehalfOf: n.OnBehalfOf, Account: n.Account, ClOrdID: n.ClOrdID,
		OrderID: "NONE", ExecID: "R-" + n.ClOrdID + "-" + strconv.FormatInt(r.d.Now().UnixNano(), 36),
		ExecType: ExecRejected, OrdStatus: StatusRejected, Symbol: n.Symbol, Side: n.Side, OrdType: n.OrdType, TIF: n.TIF,
		Price: priceStr(n.Price), OrderQty: n.Qty.String(), CumQty: "0", LeavesQty: "0", AvgPx: "0",
		Text: text, TransactTime: r.d.Now().UTC(),
	}
}

func priceStr(p decimal.Decimal) string {
	if p.IsZero() {
		return ""
	}
	return p.String()
}

func (r *Router) onNew(n NewOrder) {
	r.stats.Received++
	if n.ClOrdID == "" {
		r.reject(n, "missing ClOrdID")
		return
	}
	if _, dup := r.byHub[hubKey(n.Session, n.ClOrdID)]; dup {
		r.reject(n, "duplicate ClOrdID %s", n.ClOrdID)
		return
	}
	ent, ok := r.d.Instruments.ByHub(n.Symbol)
	if !ok {
		r.reject(n, "unknown symbol %s", n.Symbol)
		return
	}
	if !ent.Config.Trading {
		r.reject(n, "trading disabled for %s", n.Symbol)
		return
	}
	var side okx.Side
	switch n.Side {
	case SideBuy:
		side = okx.Buy
	case SideSell:
		side = okx.Sell
	default:
		r.reject(n, "unsupported side %q", n.Side)
		return
	}
	if !n.Qty.IsPositive() {
		r.reject(n, "order quantity must be > 0")
		return
	}
	base := n.Qty.Mul(ent.Config.LotMultiplier)
	if base.GreaterThan(ent.Config.MaxOrderQty) {
		r.reject(n, "order quantity %s exceeds the limit of %s for %s", base, ent.Config.MaxOrderQty, n.Symbol)
		return
	}
	ordType, err := okx.MapOrdType(n.OrdType, n.TIF, n.ExecInst)
	if err != nil {
		r.reject(n, "%v", err)
		return
	}
	// Price collar against a fresh OKX mid. No fresh price: no trading.
	mid, fresh := r.d.Prices.Mid(n.Symbol)
	if !fresh {
		r.reject(n, "no fresh OKX price for %s; order not sent", n.Symbol)
		return
	}
	if ordType != okx.OrdMarket {
		if !n.Price.IsPositive() {
			r.reject(n, "limit price must be > 0")
			return
		}
		dev := n.Price.Sub(mid).Abs().Div(mid).Mul(decimal.NewFromInt(100))
		if dev.GreaterThan(ent.Config.PriceCollarPct) {
			r.reject(n, "price %s is %s%% from the OKX mid %s (collar %s%%)", n.Price, dev.StringFixed(2), mid, ent.Config.PriceCollarPct)
			return
		}
	}
	if lt := r.d.LiveTest; lt != nil {
		if !lt.Symbols[n.Symbol] {
			r.reject(n, "live test: %s is not in live_test.symbols", n.Symbol)
			return
		}
		px := mid
		if ordType != okx.OrdMarket {
			px = n.Price
		}
		if notional := base.Mul(px); notional.GreaterThan(lt.MaxNotional) {
			r.reject(n, "live test: order value %s exceeds live_test.max_order_notional %s", notional.StringFixed(2), lt.MaxNotional)
			return
		}
	}
	gw, ok := r.d.Gateways[ent.Config.Account]
	if !ok {
		r.reject(n, "no OKX account %s configured", ent.Config.Account)
		return
	}
	okxID := r.d.IDs.Next()
	args, err := okx.BuildOrderArgs(okx.OrderInput{
		Spec: ent.Spec, TdMode: ent.Config.TdMode, PosMode: r.d.PosMode(ent.Config.Account),
		ClOrdID: okxID, Side: side, OrdType: ordType, BaseQty: base, LimitPx: limitPx(ordType, n.Price),
		QuoteCcy: quoteCcy(ent.Config.InstID),
	})
	if err != nil {
		r.reject(n, "%v", err)
		return
	}

	now := r.d.Now()
	o := &order{in: n, ent: ent, okxID: okxID, baseQty: base, trades: map[string]bool{},
		sentAt: now, ackDeadline: now.Add(r.cfg.AckTimeout), status: StatusNew}
	// The order is recorded before it is sent, so any reply can be matched.
	// (Durable journaling of this record lands in milestone 7.)
	r.byOKX[okxID] = o
	r.byHub[hubKey(n.Session, n.ClOrdID)] = o

	err = gw.PlaceOrder(okxID, args, now.Add(r.cfg.ExpTime))
	switch {
	case err == nil:
		r.stats.Sent++
	case errors.Is(err, okx.ErrSendUncertain):
		// May have reached OKX: resolve by lookup, never resend.
		r.stats.Sent++
		r.d.Log.Warn("order send uncertain; will resolve by lookup", "clOrdId", okxID, "err", err)
		o.ackDeadline = now
	default:
		// Nothing was written to OKX.
		delete(r.byOKX, okxID)
		delete(r.byHub, hubKey(n.Session, n.ClOrdID))
		r.reject(n, "OKX order link not available: %v", err)
	}
}

func limitPx(ordType string, p decimal.Decimal) decimal.Decimal {
	if ordType == okx.OrdMarket {
		return decimal.Zero
	}
	return p
}

func quoteCcy(instID string) string {
	parts := strings.Split(instID, "-")
	if len(parts) >= 2 {
		return parts[1]
	}
	return ""
}

// ---- OKX events ----

func (r *Router) onResponse(resp okx.OpResponse) {
	if resp.Op != "order" {
		return
	}
	o, ok := r.byOKX[resp.ID]
	if !ok || o.final {
		return
	}
	var res okx.OpResult
	if len(resp.Data) > 0 {
		res = resp.Data[0]
	}
	if resp.Code == "0" && (res.SCode == "" || res.SCode == "0") {
		o.acked = true
		if res.OrdID != "" {
			o.ordID = res.OrdID
		}
		r.ensureNew(o)
		return
	}
	// OKX refused the order: nothing was placed.
	o.acked = true
	code, msg := res.SCode, res.SMsg
	if code == "" {
		code, msg = resp.Code, resp.Msg
	}
	r.finishRejected(o, okx.ExplainReject(code, msg))
}

func (r *Router) onUpdate(u okx.OrderUpdate) {
	o, ok := r.byOKX[u.ClOrdID]
	if !ok {
		r.stats.Unexplained++
		r.d.Log.Warn("okx order update for an order the bridge did not send", "clOrdId", u.ClOrdID, "ordId", u.OrdID, "state", u.State)
		return
	}
	r.apply(o, u)
}

// apply folds one OKX order state into the order and emits reports. It is
// idempotent: the same push from several links, or an older push arriving
// late, never produces a duplicate or backwards report.
func (r *Router) apply(o *order, u okx.OrderUpdate) {
	o.acked = true
	if u.OrdID != "" {
		o.ordID = u.OrdID
	}
	if o.final && (u.TradeID == "" || o.trades[u.TradeID]) {
		return
	}
	r.ensureNew(o)

	acc, _ := decimal.NewFromString(orZero(u.AccFillSz))
	accBase := o.ent.Spec.SzToBase(acc)
	if u.AvgPx != "" && u.AvgPx != "0" {
		o.avgPx = u.AvgPx
	}

	// Filled quantity only ever moves forward. Each report's LastQty is the
	// increase in CumQty, so the LastQty values always add up to CumQty even
	// when pushes from several links arrive out of order or twice.
	newCum := o.cumBase
	execID := ""
	if u.TradeID != "" && !o.trades[u.TradeID] {
		o.trades[u.TradeID] = true
		fill, _ := decimal.NewFromString(orZero(u.FillSz))
		o.fillSum = o.fillSum.Add(o.ent.Spec.SzToBase(fill))
		newCum = decimal.Max(newCum, o.fillSum)
		execID = "T-" + o.okxID + "-" + u.TradeID
	}
	if accBase.GreaterThan(newCum) {
		newCum = accBase
		if execID == "" {
			execID = "T-" + o.okxID + "-acc" + acc.String()
		}
	}
	if delta := newCum.Sub(o.cumBase); delta.IsPositive() {
		if newCum.GreaterThan(o.baseQty) {
			r.d.Log.Error("okx reported more filled than ordered", "clOrdId", o.okxID, "cum", newCum, "qty", o.baseQty)
		}
		o.cumBase = newCum
		st := byte(StatusPartial)
		if o.cumBase.GreaterThanOrEqual(o.baseQty) {
			st = StatusFilled
		}
		o.status = st
		rep := r.report(o, ExecTrade, st, execID, "")
		rep.LastPx = firstNonEmpty(u.FillPx, u.AvgPx)
		rep.LastQty = r.toHub(o, delta).String()
		r.d.Reporter.Report(rep)
		if st == StatusFilled {
			o.final = true
			r.stats.Filled++
			return
		}
	}

	switch u.State {
	case "canceled", "mmp_canceled":
		if o.final {
			return
		}
		o.final = true
		o.status = StatusCanceled
		r.stats.Canceled++
		r.d.Reporter.Report(r.report(o, ExecCanceled, StatusCanceled, "C-"+o.okxID, okx.ExplainCancel(u.CancelSource, u.CancelSourceReason)))
	case "filled":
		o.final = true
	}
}

func orZero(s string) string {
	if s == "" {
		return "0"
	}
	return s
}

func firstNonEmpty(a, b string) string {
	if a != "" && a != "0" {
		return a
	}
	return b
}

func (r *Router) ensureNew(o *order) {
	if o.sentNew || o.final {
		return
	}
	o.sentNew = true
	r.d.Reporter.Report(r.report(o, ExecNew, StatusNew, "N-"+o.okxID, ""))
}

func (r *Router) finishRejected(o *order, text string) {
	if o.final {
		return
	}
	o.final = true
	o.status = StatusRejected
	r.stats.Rejected++
	rep := r.report(o, ExecRejected, StatusRejected, "R-"+o.okxID, text)
	rep.LeavesQty = "0"
	r.d.Reporter.Report(rep)
}

func (r *Router) toHub(o *order, base decimal.Decimal) decimal.Decimal {
	return base.Div(o.ent.Config.LotMultiplier)
}

func (r *Router) report(o *order, execType, status byte, execID, text string) ExecReport {
	orderID := o.ordID
	if orderID == "" {
		orderID = o.okxID
	}
	cum := r.toHub(o, o.cumBase)
	leaves := o.in.Qty.Sub(cum)
	if status == StatusFilled || status == StatusCanceled || status == StatusRejected || leaves.IsNegative() {
		leaves = decimal.Zero
	}
	avg := o.avgPx
	if avg == "" {
		avg = "0"
	}
	return ExecReport{
		Session: o.in.Session, OnBehalfOf: o.in.OnBehalfOf, Account: o.in.Account, ClOrdID: o.in.ClOrdID,
		OrderID: orderID, ExecID: execID, ExecType: execType, OrdStatus: status,
		Symbol: o.in.Symbol, Side: o.in.Side, OrdType: o.in.OrdType, TIF: o.in.TIF, Price: priceStr(o.in.Price),
		OrderQty: o.in.Qty.String(), CumQty: cum.String(), LeavesQty: leaves.String(), AvgPx: avg,
		Text: text, TransactTime: r.d.Now().UTC(),
	}
}

// ---- lost acknowledgements ----

func (r *Router) checkAcks(ctx context.Context) {
	now := r.d.Now()
	for _, o := range r.byOKX {
		if o.acked || o.final || o.lookupBusy || now.Before(o.ackDeadline) || now.Before(o.nextLookup) {
			continue
		}
		o.lookupBusy = true
		r.stats.Lookups++
		id, inst, acct := o.okxID, o.ent.Config.InstID, o.ent.Config.Account
		go func() {
			lctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			u, err := r.d.Lookup.GetOrder(lctx, acct, inst, id)
			select {
			case r.ev <- event{lookup: &lookupResult{okxID: id, u: u, err: err}}:
			case <-ctx.Done():
			}
		}()
	}
}

func (r *Router) onLookup(_ context.Context, lr lookupResult) {
	o, ok := r.byOKX[lr.okxID]
	if !ok {
		return
	}
	o.lookupBusy = false
	if o.acked || o.final {
		return
	}
	now := r.d.Now()
	switch {
	case lr.err == nil:
		r.apply(o, lr.u)
	case errors.Is(lr.err, okx.ErrOrderNotFound):
		if now.Sub(o.sentAt) >= r.cfg.LookupWindow {
			r.finishRejected(o, fmt.Sprintf("no record of the order at OKX %s after sending; not placed", r.cfg.LookupWindow))
			return
		}
		o.nextLookup = now.Add(r.cfg.LookupEvery)
	default:
		// OKX unreachable: the order's state is unknown. Never guess; keep
		// looking it up and alert.
		if !o.uncertainLog {
			o.uncertainLog = true
			r.d.Log.Error("order state unknown: OKX lookup failing", "clOrdId", o.okxID, "err", lr.err)
		}
		o.nextLookup = now.Add(r.cfg.LookupEvery)
	}
}
