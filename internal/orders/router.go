package orders

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/shopspring/decimal"
	"golang.org/x/time/rate"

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
	// PendingTimeout: a cancel or amend not confirmed by OKX within this is
	// resolved by looking the order up (default 3 s).
	PendingTimeout time.Duration
	// Retain finished orders this long for status requests, duplicate
	// ClOrdID checks and late OKX events (default 24 h).
	Retain time.Duration
	// FillsLookback is how far back reconciliation reads OKX fills on its
	// first pass after a start or takeover (later passes read from the
	// previous one); ids of pruned orders are kept this long (default 72h).
	FillsLookback time.Duration
}

// Deps are the router's collaborators.
type Deps struct {
	Instruments *instruments.Service
	Prices      Prices
	Gateways    map[string]Gateway // by OKX account name
	PosMode     func(account string) string
	// SpotFee is an account's spot taker fee for an instrument (fraction
	// charged); ok=false while unknown. OKX takes a spot buy's fee in the
	// coin bought, so Nexus buys that much more (DEVIATIONS #50). Nil: no
	// gross-up.
	SpotFee func(account string, spec okx.InstrumentSpec) (fee decimal.Decimal, ok bool)
	// SpotMargin reports whether an account trades spot in margin mode
	// (OKX multi-currency or portfolio margin, which refuse tdMode cash):
	// spot orders then go as cross, so sells borrow the coin when the
	// account does not hold it (DEVIATIONS #51).
	SpotMargin func(account string) bool
	// BuyLimit is OKX's highest allowed buy price for an instrument, read
	// from OKX's price band and recent enough to use; ok=false otherwise.
	BuyLimit   func(instID string) (px decimal.Decimal, ok bool)
	Lookup     Lookup
	RESTCancel RESTCanceler // optional: cancel fallback when no WS link is ready
	Reporter   Reporter
	IDs        *okx.ClOrdIDGen
	Log        *slog.Logger
	Now        func() time.Time
	// LiveTest, when set, caps orders on a LIVE OKX account used for testing.
	LiveTest *LiveTestCap
	// AccountLimit is max new orders + amends per 2 s per OKX account
	// (config accounts[].max_orders_per_2s; OKX's ceiling is 1000).
	AccountLimit map[string]int
	// Observe, when set, records stage latencies: "fix_to_okx" (FIX order
	// received to OKX request written) and "okx_ack" (written to OKX ack).
	Observe func(stage string, d time.Duration)
	// OnFill, when set, gets every new OKX trade of a Nexus order (from the
	// router's goroutine: it must not block).
	OnFill func(FillRecord)
	// OnOrder, when set, gets an order's latest state after each report.
	OnOrder func(OrderRow)
	// Journal, when set, is written before every action (write-ahead).
	Journal Journal
	// RequireAccountState: reject orders while the OKX account snapshot
	// (positions, free margin) is missing or stale (fail closed).
	RequireAccountState bool
	// NoOKXRateLimits switches off the bridge's OKX rate limiter. Load tests
	// against okx-fake only; never set from config.
	NoOKXRateLimits bool
	// OKXNow is OKX server time (okx.Clock), used for expTime; nil = Now.
	OKXNow func() time.Time
}

// OKX request limits per instrument (shared by REST and WebSocket).
const (
	InstrumentOrdersPer2s  = 60
	InstrumentAmendsPer2s  = 60
	InstrumentCancelsPer2s = 60
)

// LiveTestCap limits a test bridge that trades real funds.
type LiveTestCap struct {
	MaxNotional decimal.Decimal // per order, quote currency
	Symbols     map[string]bool
}

// pending is a cancel or amend in flight at OKX.
type pending struct {
	kind     byte   // 'c' Hub cancel, 'r' Hub replace, 'x' bridge cancel (cancel-all)
	id       string // op id / amend reqId
	clOrdID  string // the Hub's new ClOrdID (c, r)
	newQty   decimal.Decimal
	newPx    decimal.Decimal
	newBase  decimal.Decimal
	newOKX   decimal.Decimal // grossed-up spot buy: the new size at OKX (zero = newBase)
	deadline time.Time
	looked   bool
}

type order struct {
	in      NewOrder
	ent     instruments.Entry
	account string          // OKX sub-account (route)
	okxID   string          // OKX clOrdId
	ordID   string          // OKX ordId
	okxType string          // OKX ordType
	baseQty decimal.Decimal // base units the client asked for
	// okxBase is what was sent to OKX: baseQty, or more for a spot buy
	// grossed up for OKX's fee (zero = same as baseQty). okxCum is filled at
	// OKX in those units; cumBase is okxCum scaled back to the client.
	okxBase  decimal.Decimal
	okxCum   decimal.Decimal
	hubKeys  []string
	finished time.Time

	cumBase decimal.Decimal // base units reported to the Hub as filled
	fillSum decimal.Decimal // sum of distinct OKX fills seen
	avgPx   string
	trades  map[string]bool

	sentAt      time.Time
	ackDeadline time.Time
	acked       bool
	sentNew     bool
	final       bool
	counted     decimal.Decimal // leaves included in the working totals
	lastPush    string          // fingerprint of the last orders-channel push
	// Fill-or-kill orders (AllOrNothing) report their fill once, complete:
	// trades seen before the order is filled are held here.
	heldBase, heldNotional decimal.Decimal
	heldExecID             string
	status                 byte
	lookupBusy             bool
	nextLookup             time.Time
	uncertainLog           bool
	pend                   *pending
}

type event struct {
	newOrder *NewOrder
	cancel   *CancelRequest
	replace  *ReplaceRequest
	status   *StatusRequest
	resp     *okx.OpResponse
	update   *okx.OrderUpdate
	lookup   *lookupResult
	recon    *okx.OrderUpdate
	fills    *fillsEvent
	call     func()
}

type lookupResult struct {
	okxID string
	u     okx.OrderUpdate
	err   error
}

type fillsEvent struct {
	account string
	fills   []okx.Fill
}

// Stats for the console.
type Stats struct {
	Received, Rejected, Sent, Filled, Canceled, Replaced, CancelRejects, Lookups, Unexplained, Open uint64
	RateLimited                                                                                     uint64
	JournalErrors                                                                                   uint64
	DupPushes                                                                                       uint64            // orders-channel pushes skipped as exact repeats (one per extra link)
	RejectsBy                                                                                       map[string]uint64 // by reason class (RejectClass)
}

// Router owns all order state. Create with New, start Run.
type Router struct {
	cfg Config
	d   Deps
	ev  chan event

	// Owned by the Run goroutine only.
	byOKX       map[string]*order
	byHub       map[string]*order // session|ClOrdID
	reqs        map[string]*order // cancel/amend op id
	unexplained map[string]time.Time
	reqSeq      uint64
	possResend  bool
	draining    bool
	stats       Stats
	limits      map[string]*rate.Limiter
	cancelQueue []string // bridge cancels waiting for rate-limit headroom

	// fenced: this node is not the active node. Nothing is sent to OKX and
	// every Hub request is refused. Atomic so fencing takes effect at once,
	// even with events queued.
	fenced atomic.Bool

	risk riskState
	// Group commit (AsyncJournal only): journal entries of a batch of
	// events are published together; effects wait for their acks.
	// live holds the orders that are not final (timers, cancels and
	// kill-switch scans run over these, not over a day of history).
	live map[string]*order
	// knownIDs are orders pruned from memory (final, older than Retain)
	// whose fills reconciliation may still return.
	knownIDs map[string]time.Time
	stopped  chan struct{} // closed when Run returns
	// backlog holds journal records that failed and must be written before
	// their effect (fill reports) or for durability (kill switches, drops).
	backlog   []backlogItem
	nextRetry time.Time
	lastPrune time.Time

	async    AsyncJournal
	batching bool
	pending  []JournalItem
	effects  []effect

	replaying bool // rebuilding from the journal: nothing is sent
	timings   timingRing
	fills     fillLog
	orderLog  orderLog
	replayOut []Outbox  // reports regenerated during a replay
	replayAt  time.Time // journal time of the record being replayed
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
	if cfg.PendingTimeout <= 0 {
		cfg.PendingTimeout = 3 * time.Second
	}
	if cfg.Retain <= 0 {
		cfg.Retain = 24 * time.Hour
	}
	if cfg.FillsLookback <= 0 {
		cfg.FillsLookback = 72 * time.Hour
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	r := &Router{cfg: cfg, d: d, ev: make(chan event, cfg.QueueSize),
		byOKX: map[string]*order{}, byHub: map[string]*order{}, reqs: map[string]*order{}, unexplained: map[string]time.Time{},
		limits: map[string]*rate.Limiter{}, risk: newRiskState(), live: map[string]*order{}, stopped: make(chan struct{}),
		knownIDs: map[string]time.Time{}}
	if d.Journal != nil {
		r.async, _ = d.Journal.(AsyncJournal)
	}
	return r
}

// ---- entry points (any goroutine) ----

// Submit enqueues a new order. If the queue is full the order is rejected
// at once (back-pressure), never buffered.
func (r *Router) Submit(n NewOrder) {
	select {
	case r.ev <- event{newOrder: &n}:
	default:
		r.d.Reporter.Report(r.rejectReport(n, "bridge busy: order queue full, not sent to OKX"))
	}
}

// Cancel enqueues an OrderCancelRequest; a full queue rejects it at once.
func (r *Router) Cancel(c CancelRequest) {
	select {
	case r.ev <- event{cancel: &c}:
	default:
		r.d.Reporter.CancelReject(CancelReject{Session: c.Session, OnBehalfOf: c.OnBehalfOf, Account: c.Account, ClOrdID: c.ClOrdID,
			OrigClOrdID: c.OrigClOrdID, OrderID: "NONE", OrdStatus: StatusNew, ResponseTo: RespToCancel, Reason: CxlOther,
			Text: "bridge busy: request queue full; cancel not sent", TransactTime: r.d.Now().UTC()})
	}
}

// Replace enqueues an OrderCancelReplaceRequest; a full queue rejects it.
func (r *Router) Replace(q ReplaceRequest) {
	select {
	case r.ev <- event{replace: &q}:
	default:
		r.d.Reporter.CancelReject(CancelReject{Session: q.Session, OnBehalfOf: q.OnBehalfOf, Account: q.Account, ClOrdID: q.ClOrdID,
			OrigClOrdID: q.OrigClOrdID, OrderID: "NONE", OrdStatus: StatusNew, ResponseTo: RespToReplace, Reason: CxlOther,
			Text: "bridge busy: request queue full; amend not sent", TransactTime: r.d.Now().UTC()})
	}
}

// Status enqueues an OrderStatusRequest (dropped with a log when the queue
// is full; the Hub may ask again).
func (r *Router) Status(s StatusRequest) {
	select {
	case r.ev <- event{status: &s}:
	default:
		r.d.Log.Warn("order status request dropped: queue full", "clOrdId", s.ClOrdID)
	}
}

// OnResponse is wired to every PrivateWS.OnResponse.
func (r *Router) OnResponse(_ string, resp okx.OpResponse) { r.ev <- event{resp: &resp} }

// OnOrder is wired to every PrivateWS.OnOrder.
func (r *Router) OnOrder(_ string, u okx.OrderUpdate) { r.ev <- event{update: &u} }

// OnReconciled feeds an order state read over REST during reconciliation.
// Any report it produces is flagged PossResend.
func (r *Router) OnReconciled(u okx.OrderUpdate) { r.ev <- event{recon: &u} }

// OnFills feeds fills read over REST during reconciliation.
func (r *Router) OnFills(account string, fills []okx.Fill) {
	r.ev <- event{fills: &fillsEvent{account: account, fills: fills}}
}

// OnOpenOrders checks OKX's open orders (reconciliation) and alerts once on
// each order the bridge does not know (placed outside the bridge, or before
// a restart). It returns how many were unknown.
func (r *Router) OnOpenOrders(account string, open []okx.OrderUpdate) int {
	n := 0
	r.do(func() {
		for _, u := range open {
			if _, ok := r.byOKX[u.ClOrdID]; ok && u.ClOrdID != "" {
				continue
			}
			n++
			key := "open|" + account + "|" + u.OrdID
			if _, seen := r.unexplained[key]; seen {
				continue
			}
			r.unexplained[key] = r.d.Now()
			r.d.Log.Error("UNKNOWN OPEN ORDER AT OKX: not sent by this bridge (or from before a restart); it is not reported to the Hub",
				"account", account, "instId", u.InstID, "ordId", u.OrdID, "clOrdId", u.ClOrdID, "side", u.Side, "px", u.Px, "sz", u.Sz)
		}
	})
	return n
}

// do runs f on the Run goroutine and waits (bounded) for it.
func (r *Router) do(f func()) bool { return r.doWait(f, 2*time.Second) }

// doWait runs f on the Run goroutine and waits for it. It gives up only if
// the request cannot be queued within a second (queue full) or the router
// has stopped: once queued, f is waited for, so no caller ever returns while
// f may still write the caller's variables. wait only sets when a slow call
// is logged.
func (r *Router) doWait(f func(), wait time.Duration) bool {
	done := make(chan struct{})
	select {
	case r.ev <- event{call: func() { f(); r.flushKeep(); close(done) }}:
	case <-r.stopped:
		return false
	case <-time.After(time.Second):
		return false
	}
	select {
	case <-done:
		return true
	case <-r.stopped:
	case <-time.After(wait):
		r.d.Log.Warn("order router call is slow; still waiting", "after", wait)
		select {
		case <-done:
			return true
		case <-r.stopped:
		}
	}
	// Run returned: f either ran in full already or never will.
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// Stats returns counters.
func (r *Router) Stats() Stats {
	var s Stats
	r.do(func() {
		s = r.stats
		s.RejectsBy = make(map[string]uint64, len(r.stats.RejectsBy))
		for k, v := range r.stats.RejectsBy {
			s.RejectsBy[k] = v
		}
		s.Open = uint64(len(r.live))
	})
	return s
}

// OpenOrders lists working orders (console).
func (r *Router) OpenOrders() []OpenOrder {
	var out []OpenOrder
	r.do(func() {
		for _, o := range r.live {
			p := ""
			if o.pend != nil {
				p = map[byte]string{'c': "cancel", 'r': "amend", 'x': "cancel (bridge)"}[o.pend.kind]
			}
			out = append(out, OpenOrder{ClOrdID: o.in.ClOrdID, Symbol: o.in.Symbol, OKXClOrdID: o.okxID, OKXOrdID: o.ordID,
				Side: string(o.in.Side), Qty: o.in.Qty.String(), CumQty: r.toHub(o, o.cumBase).String(), Price: priceStr(o.in.Price),
				Status: string(o.status), Pending: p, Sent: o.sentAt.UTC()})
		}
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Sent.Before(out[j].Sent) })
	return out
}

// Ref identifies an order at OKX (for reconciliation lookups).
type Ref struct{ Account, InstID, ClOrdID string }

// Working returns the orders that are not final, and prunes finished orders
// older than Config.Retain.
func (r *Router) Working() []Ref {
	var out []Ref
	r.do(func() {
		now := r.d.Now()
		cut := now.Add(-r.cfg.Retain)
		for id, o := range r.byOKX {
			if o.final {
				if o.finished.Before(cut) {
					delete(r.byOKX, id)
					for _, k := range o.hubKeys {
						delete(r.byHub, k)
					}
					// Remember the id while reconciliation can still see
					// its fills, so they are not taken for unexplained ones.
					r.knownIDs[id] = o.finished
				}
				continue
			}
			out = append(out, Ref{Account: o.account, InstID: o.ent.Config.InstID, ClOrdID: o.okxID})
		}
		keep := now.Add(-r.cfg.FillsLookback - time.Hour)
		for id, t := range r.knownIDs {
			if t.Before(keep) {
				delete(r.knownIDs, id)
			}
		}
		for tid, t := range r.unexplained {
			if t.Before(keep) {
				delete(r.unexplained, tid)
			}
		}
	})
	return out
}

// Drain stops accepting new orders ("bridge shutting down") and cancels
// every working order at OKX. It returns how many cancels were sent.
func (r *Router) Drain() int {
	n := 0
	r.do(func() {
		r.draining = true
		n = r.cancelAll("bridge shutting down")
	})
	return n
}

// CancelAll cancels every working order at OKX (console / kill switch).
func (r *Router) CancelAll(reason string) int {
	n := 0
	r.do(func() { n = r.cancelAll(reason) })
	return n
}

// SetFenced fences (standby) or unfences (active) the router.
func (r *Router) SetFenced(f bool) {
	if r.fenced.Swap(f) != f {
		if f {
			r.d.Log.Warn("order router fenced: this node is standby; nothing is sent to OKX")
		} else {
			r.d.Log.Info("order router active")
		}
	}
}

// Fenced reports whether the router is fenced.
func (r *Router) Fenced() bool { return r.fenced.Load() }

const fencedText = "bridge node is standby; not sent to OKX"

// okxNow is OKX server time (expTime is judged by OKX's clock).
func (r *Router) okxNow() time.Time {
	if r.d.OKXNow != nil {
		return r.d.OKXNow()
	}
	return r.d.Now()
}

// fillsPerRecord bounds one okx.fills journal record (about 300 bytes a fill).
const fillsPerRecord = 200

// newFills keeps the reconciliation fills the router does not know yet: a
// trade of one of its orders not yet applied, or an unexplained fill not yet
// reported. Applying a known fill again changes nothing.
func (r *Router) newFills(fe fillsEvent) []okx.Fill {
	var out []okx.Fill
	for _, f := range fe.fills {
		if o, ok := r.byOKX[f.ClOrdID]; ok && f.ClOrdID != "" {
			if !o.trades[f.TradeID] {
				out = append(out, f)
			}
			continue
		}
		if _, old := r.knownIDs[f.ClOrdID]; old && f.ClOrdID != "" {
			continue // our order, reported when it filled, since pruned
		}
		if _, seen := r.unexplained[fe.account+"|"+f.InstID+"|"+f.TradeID]; !seen {
			out = append(out, f)
		}
	}
	return out
}

// pushFingerprint identifies an orders-channel push for duplicate skipping.
func pushFingerprint(u *okx.OrderUpdate) string {
	return u.State + "|" + u.AccFillSz + "|" + u.TradeID + "|" + u.OrdID + "|" + u.ReqID + "|" +
		u.AmendResult + "|" + u.UTime + "|" + u.Code + "|" + u.CancelSource
}

func decOr0(s string) decimal.Decimal {
	d, err := decimal.NewFromString(s)
	if err != nil {
		return decimal.Zero
	}
	return d
}

// deltaPx is the average price of the quantity added between two OKX
// average prices: (avgNew*cumNew - avgOld*cumOld) / delta. Rounded to 12
// decimal places only if the division does not end (a reported average of
// a slice of fills, never an order price).
func deltaPx(avgOld, cumOld, avgNew, cumNew, delta decimal.Decimal) (decimal.Decimal, bool) {
	if !avgNew.IsPositive() || !delta.IsPositive() || (cumOld.IsPositive() && !avgOld.IsPositive()) {
		return decimal.Zero, false
	}
	return avgNew.Mul(cumNew).Sub(avgOld.Mul(cumOld)).DivRound(delta, 12), true
}

// heldPx is the price of a fill reported in one piece: OKX's average price
// for the order when it has one (exact), else the volume-weighted price of
// the held trades plus the last one.
func heldPx(o *order, delta, px decimal.Decimal) string {
	if o.avgPx != "" && o.avgPx != "0" {
		return o.avgPx
	}
	qty := o.heldBase.Add(delta)
	if !qty.IsPositive() {
		return px.String()
	}
	return o.heldNotional.Add(delta.Mul(px)).DivRound(qty, 12).String()
}

// allOrNothing maps an order from a counterparty without a partial-fill
// status (FXCubic) to OKX fill-or-kill. Only Immediate-or-Cancel is
// accepted; a market order must carry its worst acceptable price (44),
// which becomes the fill-or-kill limit: Nexus never picks a price itself.
func allOrNothing(n NewOrder) (string, error) {
	if n.TIF != TIFIOC {
		return "", fmt.Errorf("only Immediate or Cancel (59=3) is supported")
	}
	switch n.OrdType {
	case OrdTypeLimit:
		return okx.OrdFOK, nil
	case OrdTypeMarket:
		if !n.Price.IsPositive() {
			return "", fmt.Errorf("market order needs its worst acceptable price in tag 44")
		}
		return okx.OrdFOK, nil
	default:
		return "", fmt.Errorf("unsupported OrdType %q (1 market or 2 limit)", n.OrdType)
	}
}

// maxBatch bounds the events that share one journal round trip.
const maxBatch = 512

// Run processes events until ctx ends.
func (r *Router) Run(ctx context.Context) {
	defer close(r.stopped)
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-r.ev:
			r.beginBatch()
			r.handle(ctx, e)
			// Take whatever else is queued (bounded), so its journal entries
			// share one acknowledgement round trip.
		more:
			for i := 0; i < maxBatch && r.batching; i++ {
				select {
				case e2 := <-r.ev:
					r.handle(ctx, e2)
				default:
					break more
				}
			}
			r.flush()
		case <-t.C:
			r.beginBatch()
			r.checkTimers(ctx)
			r.flush()
		}
	}
}

func (r *Router) handle(ctx context.Context, e event) {
	switch {
	case e.newOrder != nil:
		r.onNew(*e.newOrder)
	case e.cancel != nil:
		r.onCancel(ctx, *e.cancel)
	case e.replace != nil:
		r.onReplace(*e.replace)
	case e.status != nil:
		r.onStatus(*e.status)
	case e.resp != nil:
		if r.fenced.Load() {
			return // a standby does not own the account's orders
		}
		if _, ours := r.byOKX[e.resp.ID]; ours || r.reqs[e.resp.ID] != nil {
			_ = r.journal(jOKXResp, e.resp)
		}
		r.onResponse(*e.resp)
	case e.update != nil:
		if r.fenced.Load() {
			return
		}
		if o, ours := r.byOKX[e.update.ClOrdID]; ours {
			// Every order link carries the orders channel, so each push
			// arrives once per link: skip exact repeats of the last one.
			fp := pushFingerprint(e.update)
			if fp == o.lastPush {
				r.stats.DupPushes++
				return
			}
			o.lastPush = fp
			_ = r.journal(jOKXUpdate, jUpdateRec{U: *e.update})
		}
		r.onUpdate(*e.update)
	case e.lookup != nil:
		r.onLookup(*e.lookup)
	case e.recon != nil:
		if r.fenced.Load() {
			return
		}
		if o, ok := r.byOKX[e.recon.ClOrdID]; ok {
			_ = r.journal(jOKXUpdate, jUpdateRec{U: *e.recon, Recon: true})
			r.possResend = true
			r.apply(o, *e.recon)
			r.possResend = false
		}
	case e.fills != nil:
		if r.fenced.Load() {
			return
		}
		// Reconciliation returns days of fills, almost all known: journal
		// and apply only the new ones, in records of bounded size (a
		// journal message is limited to the NATS payload size).
		fresh := r.newFills(*e.fills)
		for i := 0; i < len(fresh); i += fillsPerRecord {
			part := fresh[i:min(i+fillsPerRecord, len(fresh))]
			_ = r.journal(jOKXFills, jFillsRec{Account: e.fills.account, Fills: part})
			r.onFills(fillsEvent{account: e.fills.account, fills: part})
		}
	case e.call != nil:
		e.call()
	}
}

// ---- new orders ----

func hubKey(session, clOrdID string) string { return session + "|" + clOrdID }

func (r *Router) reject(n NewOrder, format string, a ...any) {
	text := fmt.Sprintf(format, a...)
	r.countReject(text)
	r.emit(r.rejectReport(n, text))
}

func (r *Router) countReject(text string) {
	r.stats.Rejected++
	if r.stats.RejectsBy == nil {
		r.stats.RejectsBy = map[string]uint64{}
	}
	r.stats.RejectsBy[RejectClass(text)]++
}

// RejectClass maps a reject text to a small, fixed set of classes (metric
// label values).
func RejectClass(text string) string {
	for _, c := range []struct{ match, class string }{
		{"kill switch", "kill_switch"}, {"client limit", "client_limit"}, {"net position limit", "position_limit"},
		{"free margin", "margin_floor"}, {"position and margin unknown", "account_state_unknown"}, {"notional", "notional_limit"},
		{"rate limit", "rate_limit"}, {"standby", "standby"}, {"shutting down", "draining"},
		{"queue full", "queue_full"}, {"no fresh OKX price", "stale_price"}, {"collar", "price_collar"},
		{"from the OKX mid", "price_collar"}, {"exceeds the limit", "max_qty"}, {"live test", "live_test"},
		{"duplicate", "duplicate_clordid"}, {"unknown symbol", "unknown_symbol"}, {"trading disabled", "trading_disabled"},
		{"not live", "instrument_not_live"}, {"no record of the order", "lost_at_okx"}, {"link not available", "no_order_link"},
		{"tick size", "price_off_tick"}, {"lot size", "size_off_lot"}, {"minimum", "size_below_min"},
		{"OKX", "okx"},
	} {
		if strings.Contains(text, c.match) {
			return c.class
		}
	}
	return "other"
}

func (r *Router) rejectReport(n NewOrder, text string) ExecReport {
	return ExecReport{
		Session: n.Session, OnBehalfOf: n.OnBehalfOf, Account: n.Account, LinkID: n.LinkID, ClOrdID: n.ClOrdID,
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

// checkPrice applies the fresh-price, collar and live-test checks shared by
// new orders and amends. px is the limit price (zero for market orders);
// side is the FIX side (54).
//
// The collar guards against paying away: it applies only to a marketable
// limit price (a buy above the OKX mid, a sell below it). A passive price (a
// buy below the mid, a sell above it) rests on the book at any distance, so
// a counterparty's working orders are not rejected for being away from the
// market (agreed with the business).
func (r *Router) checkPrice(ent instruments.Entry, symbol string, side byte, base, px decimal.Decimal, market bool) (string, bool) {
	mid, fresh := r.d.Prices.Mid(symbol)
	if !fresh {
		return fmt.Sprintf("no fresh OKX price for %s; order not sent", symbol), false
	}
	if !market {
		if !px.IsPositive() {
			return "limit price must be > 0", false
		}
		marketable := (side == SideBuy && px.GreaterThan(mid)) || (side == SideSell && px.LessThan(mid))
		dev := px.Sub(mid).Abs().Div(mid).Mul(decimal.NewFromInt(100))
		if collar := r.lim(ent).PriceCollarPct; marketable && dev.GreaterThan(collar) {
			return fmt.Sprintf("price %s is %s%% from the OKX mid %s (collar %s%%)", px, dev.StringFixed(2), mid, collar), false
		}
	}
	if lt := r.d.LiveTest; lt != nil {
		if !lt.Symbols[symbol] && !r.risk.cfg.Markets[symbol] {
			return fmt.Sprintf("live test: %s is not in live_test.symbols", symbol), false
		}
		p := mid
		if !market {
			p = px
		}
		max := lt.MaxNotional
		if v := r.risk.cfg.LiveTestMaxNotional; v.IsPositive() {
			max = v // as changed on the Symbols tab
		}
		if notional := base.Mul(p); notional.GreaterThan(max) {
			return fmt.Sprintf("live test: order value %s exceeds the live-test cap of %s per order", notional.StringFixed(2), max), false
		}
	}
	return "", true
}

// protectiveBuyPx is the highest price a market buy sent as IOC may pay:
// the OKX mid plus the price collar, but never above OKX's own price band
// (OKX refuses those, sCode 51137), rounded down to the tick.
func (r *Router) protectiveBuyPx(ent instruments.Entry, symbol string) decimal.Decimal {
	mid, _ := r.d.Prices.Mid(symbol)
	px := mid.Mul(decimal.NewFromInt(100).Add(r.lim(ent).PriceCollarPct)).Div(decimal.NewFromInt(100))
	if r.d.BuyLimit != nil {
		if lmt, ok := r.d.BuyLimit(ent.Config.InstID); ok && lmt.LessThan(px) {
			px = lmt
		}
	}
	if tick := ent.Spec.TickSz; tick.IsPositive() {
		px = px.Div(tick).Floor().Mul(tick)
	}
	return px
}

func (r *Router) onNew(n NewOrder) {
	r.stats.Received++
	if r.fenced.Load() {
		r.reject(n, "%s", fencedText)
		return
	}
	if r.draining {
		r.reject(n, "bridge shutting down; order not sent")
		return
	}
	if n.ClOrdID == "" {
		r.reject(n, "missing ClOrdID")
		return
	}
	if _, dup := r.byHub[hubKey(n.Session, n.ClOrdID)]; dup {
		if n.PossDup {
			// A resend of an order already received (e.g. after a
			// failover): the Hub already has, or will get, its reports.
			r.d.Log.Info("ignoring PossDup resend of a known order", "clOrdId", n.ClOrdID)
			r.stats.Received--
			return
		}
		r.reject(n, "duplicate ClOrdID %s", n.ClOrdID)
		return
	}
	if n.RejectText != "" {
		r.reject(n, "%s", n.RejectText)
		return
	}
	ent, ok := r.d.Instruments.ByHub(n.Symbol)
	if !ok {
		r.reject(n, "unknown symbol %s", n.Symbol)
		return
	}
	lim := r.lim(ent)
	if !lim.Trading {
		r.reject(n, "trading disabled for %s", n.Symbol)
		return
	}
	if ent.Spec.State != "live" {
		r.reject(n, "OKX instrument %s is %s, not live", ent.Config.InstID, ent.Spec.State)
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
	if base.GreaterThan(lim.MaxOrderQty) {
		r.reject(n, "order quantity %s exceeds the limit of %s for %s", base, lim.MaxOrderQty, n.Symbol)
		return
	}
	ordType, err := okx.MapOrdType(n.OrdType, n.TIF, n.ExecInst)
	if n.AllOrNothing {
		ordType, err = allOrNothing(n)
	}
	if err != nil {
		r.reject(n, "%v", err)
		return
	}
	if text, ok := r.checkPrice(ent, n.Symbol, n.Side, base, n.Price, ordType == okx.OrdMarket); !ok {
		r.reject(n, "%s", text)
		return
	}
	acct := r.route(n.OnBehalfOf, n.Symbol, ent.Config.Account)
	gw, ok := r.d.Gateways[acct]
	if !ok {
		r.reject(n, "no OKX account %s configured", acct)
		return
	}
	notional := base.Mul(n.Price)
	if ordType == okx.OrdMarket {
		mid, _ := r.d.Prices.Mid(n.Symbol)
		notional = base.Mul(mid)
	}
	if text := r.preTrade(acct, ent, n.OnBehalfOf, n.Group, n.Side, base, notional, true); text != "" {
		r.reject(n, "%s", text)
		return
	}
	// Spot buy: OKX keeps its fee out of the coin bought, so buy that much
	// more for the account to receive the quantity the client asked for.
	okxBase := base
	if ent.Spec.InstType == "SPOT" && side == okx.Buy && r.d.SpotFee != nil {
		fee, ok := r.d.SpotFee(acct, ent.Spec)
		if !ok {
			r.reject(n, "OKX spot fee rate for account %s is not known yet; order not sent", acct)
			return
		}
		okxBase = okx.GrossUpBuy(ent.Spec, base, fee)
	}
	if text, ok := r.takeLimit('o', acct, ent.Config.InstID); !ok {
		r.stats.RateLimited++
		r.reject(n, "%s; order not sent", text)
		return
	}
	okxID := r.d.IDs.Next()
	tdMode, px := ent.Config.TdMode, limitPx(ordType, n.Price)
	if !ent.Spec.IsDerivative() && tdMode == "cash" && r.d.SpotMargin != nil && r.d.SpotMargin(acct) {
		tdMode = "cross"
		if ordType == okx.OrdMarket && side == okx.Buy {
			// OKX reads a margin market buy's size in the quote currency, so
			// the coin quantity could not be exact: send it as an immediate
			// (IOC) buy, limited to the price collar above the OKX mid.
			ordType, px = okx.OrdIOC, r.protectiveBuyPx(ent, n.Symbol)
		}
	}
	args, err := okx.BuildOrderArgs(okx.OrderInput{
		Spec: ent.Spec, TdMode: tdMode, PosMode: r.d.PosMode(acct),
		ClOrdID: okxID, Side: side, OrdType: ordType, BaseQty: okxBase, LimitPx: px,
		QuoteCcy: quoteCcy(ent.Config.InstID),
	})
	if err != nil {
		r.reject(n, "%v", err)
		return
	}

	now := r.d.Now()
	key := hubKey(n.Session, n.ClOrdID)
	o := &order{in: n, ent: ent, account: acct, okxID: okxID, okxType: ordType, baseQty: base, okxBase: grossOrZero(okxBase, base), trades: map[string]bool{},
		sentAt: now, ackDeadline: now.Add(r.cfg.AckTimeout), status: StatusNew, hubKeys: []string{key}}
	// The order is recorded (and journaled) before it is sent, so any reply
	// can be matched.
	r.byOKX[okxID] = o
	r.byHub[key] = o
	r.addWorking(o)
	recAt := r.recordNotional(n.OnBehalfOf, notional) // released again if not sent
	drop := func() {
		delete(r.byOKX, okxID)
		delete(r.byHub, key)
		o.final = true
		r.syncWorking(o)
		r.unrecordNotional(n.OnBehalfOf, recAt, notional)
	}
	jerr := r.journal(jHubNew, jNewRec{N: n, OKXID: okxID, OKXType: ordType, Base: base, OKXBase: o.okxBase, Sent: now, Account: acct})
	r.after(func() {
		err := okx.ErrNotReady
		if !r.fenced.Load() { // fencing wins even mid-request
			err = gw.PlaceOrder(okxID, args, r.okxNow().Add(r.cfg.ExpTime))
		}
		switch {
		case err == nil:
			r.stats.Sent++
			if !n.Received.IsZero() {
				d := r.d.Now().Sub(n.Received)
				if r.d.Observe != nil {
					r.d.Observe("fix_to_okx", d)
				}
				r.timings.start(okxID, n, d)
			}
		case errors.Is(err, okx.ErrSendUncertain):
			// May have reached OKX: resolve by lookup, never resend.
			r.stats.Sent++
			r.d.Log.Warn("order send uncertain; will resolve by lookup", "clOrdId", okxID, "err", err)
			o.ackDeadline = r.d.Now()
		default:
			// Nothing was written to OKX.
			drop()
			_ = r.journal(jDrop, jIDRec{OKXID: okxID})
			r.reject(n, "OKX order link not available: %v", err)
		}
	}, func() {
		drop()
		// The batch may have been stored even though its ack was lost:
		// record the drop when the journal is back, so a replay does not
		// rebuild the order and reject it a second time.
		r.journalLater(jDrop, jIDRec{OKXID: okxID}, nil, "dropped order "+okxID)
		r.reject(n, "journal unavailable; order not sent to OKX")
	}, jerr)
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

// ---- rate limits ----

// limiter returns the bucket for key, creating it with n per 2 s.
func (r *Router) limiter(key string, n int) *rate.Limiter {
	l, ok := r.limits[key]
	if !ok {
		l = okx.WindowLimiter(n, 2*time.Second)
		r.limits[key] = l
	}
	return l
}

// takeLimit spends one request of kind 'o' (new order), 'a' (amend) or 'c'
// (cancel) against OKX's per-instrument limit and, for new orders and
// amends, the account limit. Over the limit the request is refused, never
// queued (back-pressure).
func (r *Router) takeLimit(kind byte, account, instID string) (string, bool) {
	if r.d.NoOKXRateLimits {
		return "", true
	}
	per := map[byte]int{'o': InstrumentOrdersPer2s, 'a': InstrumentAmendsPer2s, 'c': InstrumentCancelsPer2s}[kind]
	inst := r.limiter(string(kind)+"|"+account+"|"+instID, per)
	var acct *rate.Limiter
	if kind != 'c' {
		if n := r.d.AccountLimit[account]; n > 0 {
			acct = r.limiter("A|"+account, n)
		}
	}
	now := r.d.Now()
	if inst.TokensAt(now) < 1 {
		return fmt.Sprintf("rate limit: %d requests per 2 s for %s reached", per, instID), false
	}
	if acct != nil && acct.TokensAt(now) < 1 {
		return fmt.Sprintf("rate limit: %d orders per 2 s for OKX account %s reached", r.d.AccountLimit[account], account), false
	}
	inst.AllowN(now, 1)
	if acct != nil {
		acct.AllowN(now, 1)
	}
	return "", true
}

// Headroom returns the remaining requests in each rate-limit bucket.
func (r *Router) Headroom() map[string]float64 {
	out := map[string]float64{}
	r.do(func() {
		now := r.d.Now()
		for k, l := range r.limits {
			out[k] = l.TokensAt(now)
		}
	})
	return out
}

// ---- cancel / replace / status ----

func (r *Router) nextReqID() string {
	r.reqSeq++
	return "q" + strconv.FormatInt(r.d.Now().UnixMilli(), 36) + strconv.FormatUint(r.reqSeq, 36)
}

func (r *Router) cxlReject(session, obo, acct, clOrdID, orig string, o *order, respTo byte, reason int, text string) {
	r.stats.CancelRejects++
	cr := CancelReject{Session: session, OnBehalfOf: obo, Account: acct, ClOrdID: clOrdID, OrigClOrdID: orig,
		OrderID: "NONE", OrdStatus: StatusRejected, ResponseTo: respTo, Reason: reason, Text: text, TransactTime: r.d.Now().UTC()}
	if o != nil {
		cr.OrderID = o.orderID()
		cr.OrdStatus = o.status
	}
	r.emitCxl(cr)
}

func (o *order) orderID() string {
	if o.ordID != "" {
		return o.ordID
	}
	return o.okxID
}

// findForAmend checks the conditions shared by cancel and replace.
func (r *Router) findForAmend(session, clOrdID, orig string) (*order, int, string) {
	o, ok := r.byHub[hubKey(session, orig)]
	if !ok {
		return nil, CxlUnknownOrder, "unknown order " + orig
	}
	if clOrdID == "" {
		return o, CxlOther, "missing ClOrdID"
	}
	if _, dup := r.byHub[hubKey(session, clOrdID)]; dup {
		return o, CxlDuplicateID, "duplicate ClOrdID " + clOrdID
	}
	if o.final {
		return o, CxlTooLate, "too late: order is already " + statusText(o.status)
	}
	if o.pend != nil {
		return o, CxlPending, "a cancel or amend is already pending for this order"
	}
	if o.in.ClOrdID != orig {
		// orig names an earlier version of an amended order.
		return o, CxlUnknownOrder, fmt.Sprintf("order %s has been replaced by %s", orig, o.in.ClOrdID)
	}
	return o, 0, ""
}

func statusText(s byte) string {
	switch s {
	case StatusFilled:
		return "filled"
	case StatusCanceled:
		return "cancelled"
	case StatusRejected:
		return "rejected"
	}
	return "final"
}

func (r *Router) onCancel(ctx context.Context, c CancelRequest) {
	o, reason, text := r.findForAmend(c.Session, c.ClOrdID, c.OrigClOrdID)
	if reason == CxlDuplicateID && c.PossDup {
		return // resend of a cancel already received
	}
	if text == "" && r.fenced.Load() {
		reason, text = CxlOther, fencedText
	}
	if text != "" {
		r.cxlReject(c.Session, c.OnBehalfOf, c.Account, c.ClOrdID, c.OrigClOrdID, o, RespToCancel, reason, text)
		return
	}
	key := hubKey(c.Session, c.ClOrdID)
	r.byHub[key] = o
	o.hubKeys = append(o.hubKeys, key)
	r.sendCancel(ctx, o, &pending{kind: 'c', clOrdID: c.ClOrdID})
}

// sendCancel sends cancel-order for o over WS, or REST when no link is
// ready. The cancel is confirmed only by OKX's orders push (state canceled).
func (r *Router) sendCancel(ctx context.Context, o *order, p *pending) bool {
	if r.fenced.Load() {
		return false
	}
	if text, ok := r.takeLimit('c', o.account, o.ent.Config.InstID); !ok {
		r.stats.RateLimited++
		if p.kind == 'x' {
			// Bridge cancels (kill switch, shutdown) must all go out: queue
			// and send as headroom returns.
			r.cancelQueue = append(r.cancelQueue, o.okxID+"\x00"+p.clOrdID)
			return true
		}
		r.cxlReject(o.in.Session, o.in.OnBehalfOf, o.in.Account, p.clOrdID, o.in.ClOrdID, o, RespToCancel, CxlOther, text+"; cancel not sent")
		return false
	}
	p.id = r.nextReqID()
	p.deadline = r.d.Now().Add(r.cfg.PendingTimeout)
	hk := ""
	if p.kind == 'c' {
		hk = hubKey(o.in.Session, p.clOrdID)
	}
	if err := r.journalNow(jPending, jPendRec{OKXID: o.okxID, Kind: string(p.kind), ID: p.id, ClOrdID: p.clOrdID, HubKey: hk}); err != nil {
		if p.kind == 'x' {
			r.d.Log.Error("bridge cancel sent without a journal entry", "clOrdId", o.okxID)
		} else {
			r.cxlReject(o.in.Session, o.in.OnBehalfOf, o.in.Account, p.clOrdID, o.in.ClOrdID, o, RespToCancel, CxlOther,
				"journal unavailable; cancel not sent")
			return false
		}
	}
	o.pend = p
	r.reqs[p.id] = o
	args := okx.CancelArgs{InstID: o.ent.Config.InstID, InstIDCode: o.ent.Spec.InstIDCode, ClOrdID: o.okxID}
	gw := r.d.Gateways[o.account]
	err := okx.ErrNotReady
	if gw != nil {
		err = gw.CancelOrder(p.id, args)
	}
	switch {
	case err == nil, errors.Is(err, okx.ErrSendUncertain):
		// Uncertain: the deadline lookup resolves it. Cancels are idempotent
		// at OKX, but we still never resend blindly.
		return true
	case r.d.RESTCancel != nil:
		acct, id := o.account, p.id
		go func() {
			cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			resp := okx.OpResponse{ID: id, Op: "cancel-order", Code: "0", Data: []okx.OpResult{{ClOrdID: args.ClOrdID, SCode: "0"}}}
			if err := r.d.RESTCancel.CancelOrder(cctx, acct, args); err != nil {
				var ae *okx.APIError
				resp.Code = "1"
				if errors.As(err, &ae) {
					resp.Data[0].SCode, resp.Data[0].SMsg = ae.Code, ae.Msg
				} else {
					resp.Data[0].SCode, resp.Data[0].SMsg = "REST", err.Error()
				}
			}
			select {
			case r.ev <- event{resp: &resp}:
			case <-ctx.Done():
			}
		}()
		return true
	default:
		delete(r.reqs, p.id)
		o.pend = nil
		_ = r.journal(jPendClear, jIDRec{OKXID: o.okxID})
		if p.kind != 'x' {
			r.cxlReject(o.in.Session, o.in.OnBehalfOf, o.in.Account, p.clOrdID, o.in.ClOrdID, o, RespToCancel, CxlOther,
				fmt.Sprintf("OKX order link not available: %v; cancel not sent", err))
		}
		return false
	}
}

func (r *Router) onReplace(q ReplaceRequest) {
	o, reason, text := r.findForAmend(q.Session, q.ClOrdID, q.OrigClOrdID)
	if reason == CxlDuplicateID && q.PossDup {
		return // resend of an amend already received
	}
	if text == "" && r.fenced.Load() {
		reason, text = CxlOther, fencedText
	}
	fail := func(reason int, text string) {
		r.cxlReject(q.Session, q.OnBehalfOf, q.Account, q.ClOrdID, q.OrigClOrdID, o, RespToReplace, reason, text)
	}
	if text != "" {
		fail(reason, text)
		return
	}
	if q.Symbol != o.in.Symbol || q.Side != o.in.Side {
		fail(CxlOther, "symbol and side cannot be changed")
		return
	}
	if o.okxType != okx.OrdLimit && o.okxType != okx.OrdPostOnly {
		fail(CxlOther, "only resting limit orders can be amended")
		return
	}
	if q.OrdType != 0 && q.OrdType != o.in.OrdType {
		fail(CxlOther, "order type cannot be changed")
		return
	}
	if q.TIF != 0 && o.in.TIF != 0 && q.TIF != o.in.TIF {
		fail(CxlOther, "time in force cannot be changed")
		return
	}
	if !q.Qty.IsPositive() {
		fail(CxlOther, "order quantity must be > 0")
		return
	}
	ent := o.ent
	base := q.Qty.Mul(ent.Config.LotMultiplier)
	if max := r.lim(ent).MaxOrderQty; base.GreaterThan(max) {
		fail(CxlOther, fmt.Sprintf("order quantity %s exceeds the limit of %s for %s", base, max, q.Symbol))
		return
	}
	if !base.GreaterThan(o.cumBase) {
		fail(CxlOther, fmt.Sprintf("new quantity %s must exceed the filled quantity %s", q.Qty, r.toHub(o, o.cumBase)))
		return
	}
	// A spot buy sent with OKX's fee added keeps it on its new size.
	okxNew := base
	if !o.okxBase.IsZero() && !base.Equal(o.baseQty) {
		fee, ok := decimal.Zero, false
		if r.d.SpotFee != nil {
			fee, ok = r.d.SpotFee(o.account, ent.Spec)
		}
		if !ok {
			fail(CxlOther, "OKX spot fee rate for account "+o.account+" is not known yet; amend not sent")
			return
		}
		okxNew = okx.GrossUpBuy(ent.Spec, base, fee)
		if !okxNew.GreaterThan(o.okxCum) {
			fail(CxlOther, fmt.Sprintf("new quantity %s must exceed the filled quantity %s", q.Qty, r.toHub(o, o.cumBase)))
			return
		}
	} else if !o.okxBase.IsZero() {
		okxNew = o.okxBase
	}
	if text, ok := r.checkPrice(ent, q.Symbol, o.in.Side, base, q.Price, false); !ok {
		fail(CxlOther, text)
		return
	}
	px, err := ent.Spec.CheckPrice(q.Price)
	if err != nil {
		fail(CxlOther, err.Error())
		return
	}
	sz, err := ent.Spec.BaseToSz(okxNew)
	if err != nil {
		fail(CxlOther, err.Error())
		return
	}
	args := okx.AmendArgs{InstID: ent.Config.InstID, InstIDCode: ent.Spec.InstIDCode, ClOrdID: o.okxID}
	if !okxNew.Equal(o.sentToOKX()) {
		args.NewSz = ent.Spec.FormatSz(sz)
	}
	if !q.Price.Equal(o.in.Price) {
		args.NewPx = px
	}
	if args.NewSz == "" && args.NewPx == "" {
		fail(CxlOther, "nothing to amend: quantity and price are unchanged")
		return
	}
	if text := r.preTrade(o.account, ent, o.in.OnBehalfOf, o.in.Group, o.in.Side, decimal.Max(decimal.Zero, base.Sub(o.baseQty)), base.Mul(q.Price), false); text != "" {
		fail(CxlOther, text+"; amend not sent")
		return
	}
	if text, ok := r.takeLimit('a', o.account, ent.Config.InstID); !ok {
		r.stats.RateLimited++
		fail(CxlOther, text+"; amend not sent")
		return
	}
	gw := r.d.Gateways[o.account]
	p := &pending{kind: 'r', clOrdID: q.ClOrdID, newQty: q.Qty, newPx: q.Price, newBase: base, newOKX: grossOrZero(okxNew, base)}
	p.id = r.nextReqID()
	args.ReqID = p.id
	key := hubKey(q.Session, q.ClOrdID)
	if jerr := r.journalNow(jPending, jPendRec{OKXID: o.okxID, Kind: "r", ID: p.id, ClOrdID: q.ClOrdID,
		NewQty: q.Qty, NewPx: q.Price, NewBase: base, NewOKX: p.newOKX, HubKey: key}); jerr != nil {
		fail(CxlOther, "journal unavailable; amend not sent")
		return
	}
	err = okx.ErrNotReady
	if gw != nil {
		err = gw.AmendOrder(p.id, args)
	}
	if err != nil && !errors.Is(err, okx.ErrSendUncertain) {
		_ = r.journal(jPendClear, jIDRec{OKXID: o.okxID})
		fail(CxlOther, fmt.Sprintf("OKX order link not available: %v; amend not sent", err))
		return
	}
	p.deadline = r.d.Now().Add(r.cfg.PendingTimeout)
	o.pend = p
	r.reqs[p.id] = o
	r.byHub[key] = o
	o.hubKeys = append(o.hubKeys, key)
}

func (r *Router) onStatus(s StatusRequest) {
	o, ok := r.byHub[hubKey(s.Session, s.ClOrdID)]
	if !ok {
		r.statusReply(ExecReport{Session: s.Session, OnBehalfOf: s.OnBehalfOf, ClOrdID: s.ClOrdID, OrderID: "NONE",
			ExecID: "S-" + strconv.FormatInt(r.d.Now().UnixNano(), 36), ExecType: ExecStatus, OrdStatus: StatusRejected,
			Symbol: s.Symbol, Side: s.Side, OrderQty: "0", CumQty: "0", LeavesQty: "0", AvgPx: "0",
			Text: "unknown order", TransactTime: r.d.Now().UTC()})
		return
	}
	rep := r.report(o, ExecStatus, o.status, "S-"+o.okxID+"-"+strconv.FormatInt(r.d.Now().UnixNano(), 36), "")
	if o.pend != nil {
		rep.Text = "cancel or amend pending at OKX"
	}
	r.statusReply(rep)
}

// statusReply answers an OrderStatusRequest (not journaled: it changes
// nothing and the Hub can ask again).
func (r *Router) statusReply(rep ExecReport) {
	if !r.replaying {
		r.emit(rep)
	}
}

func (r *Router) cancelAll(reason string) int {
	n := 0
	for _, o := range r.live {
		if o.final || (o.pend != nil && o.pend.kind != 'r') {
			continue
		}
		if o.pend != nil { // an amend in flight: let it settle, cancel anyway
			_ = r.journal(jPendClear, jIDRec{OKXID: o.okxID})
			delete(r.reqs, o.pend.id)
			r.cxlReject(o.in.Session, o.in.OnBehalfOf, o.in.Account, o.pend.clOrdID, o.in.ClOrdID, o, RespToReplace, CxlOther,
				"amend superseded: "+reason)
			o.pend = nil
		}
		if r.sendCancel(context.Background(), o, &pending{kind: 'x', clOrdID: reason}) {
			n++
		}
	}
	if n > 0 {
		r.d.Log.Warn("cancelling all working orders", "count", n, "reason", reason)
	}
	return n
}

// ---- OKX events ----

func (r *Router) onResponse(resp okx.OpResponse) {
	var res okx.OpResult
	if len(resp.Data) > 0 {
		res = resp.Data[0]
	}
	ok := resp.Code == "0" && (res.SCode == "" || res.SCode == "0")
	code, msg := res.SCode, res.SMsg
	if code == "" || code == "0" {
		code, msg = resp.Code, resp.Msg
	}
	switch resp.Op {
	case "order":
		o, found := r.byOKX[resp.ID]
		if !found {
			return
		}
		r.markAcked(o)
		if o.final {
			return
		}
		if ok {
			if res.OrdID != "" {
				o.ordID = res.OrdID
			}
			r.ensureNew(o)
			return
		}
		// OKX refused the order: nothing was placed.
		r.finishRejected(o, okx.ExplainReject(code, msg))
	case "cancel-order", "amend-order":
		o, found := r.reqs[resp.ID]
		if !found {
			return
		}
		if ok {
			if res.OrdID != "" && o.ordID == "" {
				o.ordID = res.OrdID
			}
			return // confirmed by the orders push
		}
		p := o.pend
		delete(r.reqs, resp.ID)
		o.pend = nil
		if p == nil || p.kind == 'x' {
			r.d.Log.Warn("okx refused a bridge cancel", "clOrdId", o.okxID, "code", code, "msg", msg)
			return
		}
		reason := CxlOther
		switch code {
		case "51400", "51401", "51402", "51503", "51509", "51510":
			reason = CxlTooLate
		}
		respTo := byte(RespToCancel)
		if p.kind == 'r' {
			respTo = RespToReplace
		}
		r.cxlReject(o.in.Session, o.in.OnBehalfOf, o.in.Account, p.clOrdID, o.in.ClOrdID, o, respTo, reason, okx.ExplainReject(code, msg))
	}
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
// markAcked records OKX's first answer about an order (op response or
// push, whichever comes first) and its latency.
func (r *Router) markAcked(o *order) {
	if o.acked {
		return
	}
	o.acked = true
	if !r.replaying {
		d := r.d.Now().Sub(o.sentAt)
		if r.d.Observe != nil {
			r.d.Observe("okx_ack", d)
		}
		r.timings.update(o.okxID, func(t *OrderTiming) {
			t.AckMs = ms(d)
			if t.Status == "sent" {
				t.Status = "working"
			}
		})
	}
}

func (r *Router) apply(o *order, u okx.OrderUpdate) {
	r.markAcked(o)
	if u.OrdID != "" {
		o.ordID = u.OrdID
	}
	if o.final && (u.TradeID == "" || o.trades[u.TradeID]) {
		return
	}
	r.ensureNew(o)

	acc, _ := decimal.NewFromString(orZero(u.AccFillSz))
	accBase := o.ent.Spec.SzToBase(acc)
	prevAvg := decOr0(o.avgPx)
	if u.AvgPx != "" && u.AvgPx != "0" {
		o.avgPx = u.AvgPx
	}

	// Filled quantity only ever moves forward. Each report's LastQty is the
	// increase in CumQty, so the LastQty values always add up to CumQty even
	// when pushes from several links arrive out of order or twice.
	// In OKX units first (more than the client's for a grossed-up spot
	// buy), then scaled back to the client's quantity.
	okxCum := o.filledAtOKX()
	execID := ""
	if u.TradeID != "" && !o.trades[u.TradeID] {
		o.trades[u.TradeID] = true
		r.noteFill(o, u)
		fill, _ := decimal.NewFromString(orZero(u.FillSz))
		o.fillSum = o.fillSum.Add(o.ent.Spec.SzToBase(fill))
		okxCum = decimal.Max(okxCum, o.fillSum)
		execID = "T-" + o.okxID + "-" + u.TradeID
	}
	if accBase.GreaterThan(okxCum) {
		okxCum = accBase
		if execID == "" {
			execID = "T-" + o.okxID + "-acc" + acc.String()
		}
	}
	if okxCum.GreaterThan(o.sentToOKX()) {
		r.d.Log.Error("okx reported more filled than ordered", "clOrdId", o.okxID, "cum", okxCum, "qty", o.sentToOKX())
	}
	if !o.okxBase.IsZero() {
		o.okxCum = decimal.Max(o.okxCum, okxCum)
	}
	newCum := o.toClient(okxCum)
	if delta := newCum.Sub(o.cumBase); delta.IsPositive() {
		o.cumBase = newCum
		r.syncWorking(o)
		r.recordFill(o, delta)
		st := byte(StatusPartial)
		if o.cumBase.GreaterThanOrEqual(o.baseQty) {
			st = StatusFilled
		}
		if !o.final {
			o.status = st
		}
		px, _ := decimal.NewFromString(orZero(firstNonEmpty(u.FillPx, u.AvgPx)))
		if tradeSz := o.ent.Spec.SzToBase(decOr0(u.FillSz)); u.TradeID == "" || delta.GreaterThan(tradeSz) {
			// This report covers more than this one trade (pushes were
			// missed, or the source is a lookup): its price is the average
			// of the new quantity, from OKX's average prices, not the last
			// trade's price.
			if p, ok := deltaPx(prevAvg, o.cumBase.Sub(delta), decOr0(u.AvgPx), o.cumBase, delta); ok {
				px = p
			}
		}
		if o.in.AllOrNothing && st != StatusFilled {
			// Fill-or-kill across several OKX trades: the counterparty has
			// no partial status, so the fill is reported once, complete.
			o.heldBase = o.heldBase.Add(delta)
			o.heldNotional = o.heldNotional.Add(delta.Mul(px))
			o.heldExecID = execID
		} else {
			rep := r.report(o, ExecTrade, o.status, execID, "")
			rep.LastPx = px.String()
			rep.LastQty = r.toHub(o, delta).String()
			if o.heldBase.IsPositive() {
				rep.LastQty = r.toHub(o, o.heldBase.Add(delta)).String()
				rep.LastPx = heldPx(o, delta, px)
				o.heldBase, o.heldNotional = decimal.Zero, decimal.Zero
			}
			r.emit(rep)
		}
		if st == StatusFilled && !o.final {
			r.stats.Filled++
			r.finish(o)
			return
		}
	}
	if o.final {
		return
	}

	// An amend result for our request.
	if p := o.pend; p != nil && p.kind == 'r' && u.ReqID == p.id && u.AmendResult != "" {
		delete(r.reqs, p.id)
		o.pend = nil
		if u.AmendResult == "0" {
			r.stats.Replaced++
			orig := o.in.ClOrdID
			o.in.ClOrdID, o.in.Qty, o.in.Price, o.baseQty = p.clOrdID, p.newQty, p.newPx, p.newBase
			if !o.okxBase.IsZero() {
				o.okxBase = p.newOKX
				if o.okxBase.IsZero() {
					o.okxBase = p.newBase
				}
			}
			r.syncWorking(o)
			rep := r.report(o, ExecReplaced, o.status, "A-"+o.okxID+"-"+p.id, "")
			rep.OrigClOrdID = orig
			r.emit(rep)
		} else {
			r.cxlReject(o.in.Session, o.in.OnBehalfOf, o.in.Account, p.clOrdID, o.in.ClOrdID, o, RespToReplace, CxlOther,
				"OKX amend failed: "+okx.ExplainReject(u.Code, u.Msg))
		}
	}

	switch u.State {
	case "canceled", "mmp_canceled":
		if o.heldBase.IsPositive() {
			// Should never happen (fill-or-kill), but a fill is never
			// hidden: report it before the cancel.
			r.d.Log.Error("FILL-OR-KILL ORDER PARTIALLY FILLED AT OKX; reporting the partial fill", "clOrdId", o.okxID, "filled", o.heldBase)
			rep := r.report(o, ExecTrade, StatusPartial, o.heldExecID, "partial fill of a fill-or-kill order")
			rep.LastQty = r.toHub(o, o.heldBase).String()
			rep.LastPx = heldPx(o, decimal.Zero, decimal.Zero)
			o.heldBase, o.heldNotional = decimal.Zero, decimal.Zero
			r.emit(rep)
		}
		o.status = StatusCanceled
		r.stats.Canceled++
		text := okx.ExplainCancel(u.CancelSource, u.CancelSourceReason)
		rep := r.report(o, ExecCanceled, StatusCanceled, "C-"+o.okxID, text)
		if p := o.pend; p != nil && p.kind == 'c' {
			rep.OrigClOrdID = o.in.ClOrdID
			rep.ClOrdID = p.clOrdID
			rep.Text = ""
			delete(r.reqs, p.id)
			o.pend = nil
		} else if p != nil && p.kind == 'x' {
			rep.Text = "cancelled by the bridge: " + p.clOrdID
			delete(r.reqs, p.id)
			o.pend = nil
		}
		r.emit(rep)
		r.finish(o)
	case "filled":
		r.finish(o)
	}
}

// finish marks o final and answers any cancel/amend still pending on it.
func (r *Router) finish(o *order) {
	o.final = true
	r.syncWorking(o)
	o.finished = r.d.Now()
	if !r.replaying && !o.in.Received.IsZero() {
		total, st := ms(o.finished.Sub(o.in.Received)), statusWord(o.status)
		r.timings.update(o.okxID, func(t *OrderTiming) { t.TotalMs, t.Status = total, st })
	}
	if p := o.pend; p != nil {
		delete(r.reqs, p.id)
		o.pend = nil
		if p.kind == 'x' {
			return
		}
		respTo := byte(RespToCancel)
		if p.kind == 'r' {
			respTo = RespToReplace
		}
		r.cxlReject(o.in.Session, o.in.OnBehalfOf, o.in.Account, p.clOrdID, o.in.ClOrdID, o, respTo, CxlTooLate,
			"too late: order is already "+statusText(o.status))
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
	r.emit(r.report(o, ExecNew, StatusNew, "N-"+o.okxID, ""))
}

func (r *Router) finishRejected(o *order, text string) {
	if o.final {
		return
	}
	o.status = StatusRejected
	r.countReject(text)
	rep := r.report(o, ExecRejected, StatusRejected, "R-"+o.okxID, text)
	rep.LeavesQty = "0"
	r.emit(rep)
	r.finish(o)
}

// newSentToOKX is an amend's new size at OKX.
func (p *pending) newSentToOKX() decimal.Decimal {
	if p.newOKX.IsZero() {
		return p.newBase
	}
	return p.newOKX
}

// grossOrZero is the grossed-up OKX quantity, or zero when it is the
// client's own.
func grossOrZero(okxBase, base decimal.Decimal) decimal.Decimal {
	if okxBase.Equal(base) {
		return decimal.Zero
	}
	return okxBase
}

// sentToOKX is the quantity sent to OKX, in base units.
func (o *order) sentToOKX() decimal.Decimal {
	if o.okxBase.IsZero() {
		return o.baseQty
	}
	return o.okxBase
}

// filledAtOKX is the quantity filled at OKX so far, in base units.
func (o *order) filledAtOKX() decimal.Decimal {
	if o.okxBase.IsZero() {
		return o.cumBase
	}
	return o.okxCum
}

// toClient scales a quantity filled at OKX to the client's: unchanged unless
// grossed up; then in proportion, rounded down to the lot (the account
// always holds at least what is reported), and exactly the client's
// quantity once OKX has filled everything sent.
func (o *order) toClient(okxFilled decimal.Decimal) decimal.Decimal {
	if o.okxBase.IsZero() {
		return okxFilled
	}
	if okxFilled.GreaterThanOrEqual(o.okxBase) {
		return o.baseQty
	}
	q := okxFilled.Mul(o.baseQty).Div(o.okxBase)
	if lot := o.ent.Spec.LotSz; lot.IsPositive() {
		q = q.Div(lot).Floor().Mul(lot)
	}
	return decimal.Min(q, o.baseQty)
}

func (r *Router) toHub(o *order, base decimal.Decimal) decimal.Decimal {
	return base.Div(o.ent.Config.LotMultiplier)
}

func (r *Router) report(o *order, execType, status byte, execID, text string) ExecReport {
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
		Session: o.in.Session, OnBehalfOf: o.in.OnBehalfOf, Account: o.in.Account, LinkID: o.in.LinkID, ClOrdID: o.in.ClOrdID,
		OrderID: o.orderID(), ExecID: execID, ExecType: execType, OrdStatus: status,
		Symbol: o.in.Symbol, Side: o.in.Side, OrdType: o.in.OrdType, TIF: o.in.TIF, Price: priceStr(o.in.Price),
		OrderQty: o.in.Qty.String(), CumQty: cum.String(), LeavesQty: leaves.String(), AvgPx: avg,
		Text: text, TransactTime: r.d.Now().UTC(), PossResend: r.possResend,
	}
}

// ---- reconciliation fills ----

func (r *Router) onFills(fe fillsEvent) {
	for _, f := range fe.fills {
		if o, ok := r.byOKX[f.ClOrdID]; ok && f.ClOrdID != "" {
			r.possResend = true
			r.apply(o, okx.OrderUpdate{InstID: f.InstID, OrdID: f.OrdID, ClOrdID: f.ClOrdID, TradeID: f.TradeID, FillPx: f.FillPx, FillSz: f.FillSz,
				FillTime: f.Ts, ExecType: f.ExecType, FillFee: f.Fee, FillFeeCcy: f.FeeCcy})
			r.possResend = false
			continue
		}
		key := fe.account + "|" + f.InstID + "|" + f.TradeID
		if _, seen := r.unexplained[key]; seen {
			continue
		}
		r.unexplained[key] = r.d.Now()
		r.stats.Unexplained++
		uf := UnexplainedFill{Account: fe.account, InstID: f.InstID, Symbol: f.InstID, TradeID: f.TradeID, OrdID: f.OrdID,
			ClOrdID: f.ClOrdID, Px: f.FillPx, Qty: f.FillSz, Side: SideBuy, Time: r.d.Now().UTC()}
		if f.Side == "sell" {
			uf.Side = SideSell
		}
		if ms, err := strconv.ParseInt(f.Ts, 10, 64); err == nil {
			uf.Time = time.UnixMilli(ms).UTC()
		}
		if ent, ok := r.d.Instruments.ByInst(f.InstID); ok {
			uf.Symbol = ent.Config.HubSymbol
			if sz, err := decimal.NewFromString(f.FillSz); err == nil {
				uf.Qty = ent.Spec.SzToBase(sz).Div(ent.Config.LotMultiplier).String()
			}
		}
		r.d.Log.Error("UNEXPLAINED OKX FILL: not sent by this bridge (manual trade, liquidation, ADL, or an order from before a restart)",
			"account", fe.account, "instId", f.InstID, "tradeId", f.TradeID, "ordId", f.OrdID, "clOrdId", f.ClOrdID,
			"side", f.Side, "px", f.FillPx, "sz", f.FillSz)
		r.emitUnexplained(uf)
	}
}

// ---- timers: lost acknowledgements and unconfirmed cancels/amends ----

func (r *Router) checkTimers(ctx context.Context) {
	if q := r.cancelQueue; len(q) > 0 {
		r.cancelQueue = nil
		for _, item := range q {
			id, reason, _ := strings.Cut(item, "\x00")
			if o, ok := r.byOKX[id]; ok && !o.final && o.pend == nil {
				r.sendCancel(ctx, o, &pending{kind: 'x', clOrdID: reason})
			}
		}
	}
	now := r.d.Now()
	r.retryBacklog(now)
	if now.Sub(r.lastPrune) > time.Minute {
		r.lastPrune = now
		r.pruneClients(now)
	}
	if r.fenced.Load() {
		return // a standby does not look orders up (the active node does)
	}
	for _, o := range r.live {
		if o.final || o.lookupBusy || now.Before(o.nextLookup) {
			continue
		}
		needAck := !o.acked && !now.Before(o.ackDeadline)
		needPend := o.pend != nil && !now.Before(o.pend.deadline)
		if !needAck && !needPend {
			continue
		}
		o.lookupBusy = true
		r.stats.Lookups++
		id, inst, acct := o.okxID, o.ent.Config.InstID, o.account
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

func (r *Router) onLookup(lr lookupResult) {
	o, ok := r.byOKX[lr.okxID]
	if !ok {
		return
	}
	o.lookupBusy = false
	if o.final {
		return
	}
	now := r.d.Now()
	switch {
	case lr.err == nil:
		_ = r.journal(jOKXUpdate, jUpdateRec{U: lr.u})
		r.apply(o, lr.u)
		r.resolveStalePending(o, lr.u)
	case errors.Is(lr.err, okx.ErrOrderNotFound):
		if o.acked {
			// Acked but unknown to the lookup: keep the order, retry.
			o.nextLookup = now.Add(r.cfg.LookupEvery)
			return
		}
		if now.Sub(o.sentAt) >= r.cfg.LookupWindow {
			text := fmt.Sprintf("no record of the order at OKX %s after sending; not placed", r.cfg.LookupWindow)
			_ = r.journal(jLost, jIDRec{OKXID: o.okxID, Text: text})
			r.finishRejected(o, text)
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

// resolveStalePending answers a cancel/amend whose confirmation never came,
// using the order state just read from OKX.
func (r *Router) resolveStalePending(o *order, u okx.OrderUpdate) {
	p := o.pend
	if p == nil || o.final || r.d.Now().Before(p.deadline) {
		return
	}
	switch p.kind {
	case 'r':
		sz, _ := decimal.NewFromString(orZero(u.Sz))
		px, _ := decimal.NewFromString(orZero(u.Px))
		if o.ent.Spec.SzToBase(sz).Equal(p.newSentToOKX()) && px.Equal(p.newPx) {
			// OKX shows the amended values: the push was lost, the amend held.
			u := okx.OrderUpdate{ClOrdID: o.okxID, ReqID: p.id, AmendResult: "0"}
			_ = r.journal(jOKXUpdate, jUpdateRec{U: u})
			r.apply(o, u)
			return
		}
		if !p.looked {
			p.looked = true
			p.deadline = r.d.Now().Add(r.cfg.PendingTimeout)
			return
		}
		delete(r.reqs, p.id)
		o.pend = nil
		_ = r.journal(jPendClear, jIDRec{OKXID: o.okxID})
		r.cxlReject(o.in.Session, o.in.OnBehalfOf, o.in.Account, p.clOrdID, o.in.ClOrdID, o, RespToReplace, CxlOther,
			"amend not confirmed by OKX; order unchanged at OKX")
	case 'c', 'x':
		if !p.looked {
			p.looked = true
			p.deadline = r.d.Now().Add(r.cfg.PendingTimeout)
			return
		}
		delete(r.reqs, p.id)
		o.pend = nil
		_ = r.journal(jPendClear, jIDRec{OKXID: o.okxID})
		if p.kind == 'c' {
			r.cxlReject(o.in.Session, o.in.OnBehalfOf, o.in.Account, p.clOrdID, o.in.ClOrdID, o, RespToCancel, CxlOther,
				"cancel not confirmed by OKX; order still working at OKX")
		} else {
			r.d.Log.Error("bridge cancel not confirmed by OKX; order still working", "clOrdId", o.okxID)
		}
	}
}
