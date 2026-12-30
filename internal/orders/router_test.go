package orders

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/instruments"
	"github.com/ajoxf/OKX_FIX-Bridge/internal/okx"
)

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

type src []okx.InstrumentSpec

func (s src) Instruments(_ context.Context, t string) ([]okx.InstrumentSpec, error) {
	var out []okx.InstrumentSpec
	for _, sp := range s {
		if sp.InstType == t {
			out = append(out, sp)
		}
	}
	return out, nil
}

type gw struct {
	mu      sync.Mutex
	sent    []okx.OrderArgs
	cancels []okx.CancelArgs
	amends  []okx.AmendArgs
	ids     []string // op ids of cancels / amends
	err     error
	cxlErr  error
}

func (g *gw) CancelOrder(id string, a okx.CancelArgs) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cxlErr != nil {
		return g.cxlErr
	}
	g.cancels = append(g.cancels, a)
	g.ids = append(g.ids, id)
	return nil
}

func (g *gw) AmendOrder(id string, a okx.AmendArgs) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cxlErr != nil {
		return g.cxlErr
	}
	g.amends = append(g.amends, a)
	g.ids = append(g.ids, id)
	return nil
}

func (g *gw) PlaceOrder(_ string, a okx.OrderArgs, _ time.Time) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.err != nil {
		return g.err
	}
	g.sent = append(g.sent, a)
	return nil
}

type rep struct {
	got   []ExecReport
	rejs  []CancelReject
	unexp []UnexplainedFill
}

func (r *rep) Report(e ExecReport)           { r.got = append(r.got, e) }
func (r *rep) CancelReject(c CancelReject)   { r.rejs = append(r.rejs, c) }
func (r *rep) Unexplained(u UnexplainedFill) { r.unexp = append(r.unexp, u) }
func (r *rep) last() ExecReport              { return r.got[len(r.got)-1] }

type prices map[string]decimal.Decimal

func (p prices) Mid(s string) (decimal.Decimal, bool) { v, ok := p[s]; return v, ok }

type lookup struct {
	u   okx.OrderUpdate
	err error
}

func (l *lookup) GetOrder(context.Context, string, string, string) (okx.OrderUpdate, error) {
	return l.u, l.err
}

type fixture struct {
	r   *Router
	gw  *gw
	rep *rep
	lk  *lookup
	now *time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	specs := src{
		{InstID: "BTC-USDT", InstType: "SPOT", State: "live", TickSz: d("0.1"), LotSz: d("0.00000001"), MinSz: d("0.00001")},
		{InstID: "BTC-USDT-SWAP", InstType: "SWAP", State: "live", TickSz: d("0.1"), LotSz: d("0.01"), MinSz: d("0.01"), CtVal: d("0.01"), CtType: "linear"},
		{InstID: "ETH-USDT", InstType: "SPOT", State: "live", TickSz: d("0.01"), LotSz: d("0.000001"), MinSz: d("0.0001")},
	}
	cfg := []config.Instrument{
		{HubSymbol: "BTCUSD", InstID: "BTC-USDT", InstType: "SPOT", TdMode: "cash", Account: "A", LotMultiplier: d("1"), PriceCollarPct: d("1"), MaxOrderQty: d("5"), MaxNetPosition: d("20"), Trading: true},
		{HubSymbol: "BTCUSD.perp", InstID: "BTC-USDT-SWAP", InstType: "SWAP", TdMode: "cross", Account: "A", LotMultiplier: d("1"), PriceCollarPct: d("1"), MaxOrderQty: d("5"), MaxNetPosition: d("20"), Trading: true},
		{HubSymbol: "ETHUSD", InstID: "ETH-USDT", InstType: "SPOT", TdMode: "cash", Account: "A", LotMultiplier: d("1"), PriceCollarPct: d("1"), MaxOrderQty: d("5"), MaxNetPosition: d("20"), Trading: false},
	}
	q := slog.New(slog.NewTextHandler(io.Discard, nil))
	is := instruments.New(specs, cfg, q)
	if err := is.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_700_000_000, 0)
	ids, _ := okx.NewClOrdIDGen("BA", func() time.Time { return now })
	f := &fixture{gw: &gw{}, rep: &rep{}, lk: &lookup{err: okx.ErrOrderNotFound}, now: &now}
	f.r = New(Config{QueueSize: 100, AckTimeout: 500 * time.Millisecond, LookupWindow: 5 * time.Second, LookupEvery: 100 * time.Millisecond}, Deps{
		Instruments: is,
		Prices:      prices{"BTCUSD": d("50000"), "BTCUSD.perp": d("50000"), "ETHUSD": d("3000")},
		Gateways:    map[string]Gateway{"A": f.gw},
		PosMode:     func(string) string { return okx.PosModeNet },
		Lookup:      f.lk,
		Reporter:    f.rep,
		IDs:         ids,
		Log:         q,
		Now:         func() time.Time { return now },
	})
	return f
}

func (f *fixture) submit(n NewOrder) {
	if n.Session == "" {
		n.Session = "S"
	}
	f.r.onNew(n)
}

func ioc(clOrdID, sym, side string, qty, px string) NewOrder {
	s := byte(SideBuy)
	if side == "sell" {
		s = SideSell
	}
	return NewOrder{ClOrdID: clOrdID, Symbol: sym, Side: s, OrdType: '2', TIF: '3', Qty: d(qty), Price: d(px), OnBehalfOf: "B:123", Account: "book1"}
}

func (f *fixture) okxID() string { return f.gw.sent[len(f.gw.sent)-1].ClOrdID }

func (f *fixture) ack(ordID string) {
	f.r.onResponse(okx.OpResponse{ID: f.okxID(), Op: "order", Code: "0", Data: []okx.OpResult{{ClOrdID: f.okxID(), OrdID: ordID, SCode: "0"}}})
}

func TestRejects(t *testing.T) {
	cases := map[string]struct {
		n    NewOrder
		want string
	}{
		"unknown symbol":  {ioc("c1", "NOPE", "buy", "1", "50000"), "unknown symbol"},
		"trading off":     {ioc("c2", "ETHUSD", "buy", "1", "3000"), "trading disabled"},
		"too big":         {ioc("c3", "BTCUSD", "buy", "6", "50000"), "exceeds the limit"},
		"collar":          {ioc("c4", "BTCUSD", "buy", "1", "51000"), "from the OKX mid"},
		"collar (sell)":   {ioc("c4s", "BTCUSD", "sell", "1", "49000"), "from the OKX mid"},
		"zero qty":        {ioc("c5", "BTCUSD", "buy", "0", "50000"), "must be > 0"},
		"off lot (perp)":  {ioc("c6", "BTCUSD.perp", "buy", "0.000105", "50000"), "lot size"},
		"off tick":        {ioc("c7", "BTCUSD", "buy", "1", "50000.05"), "tick size"},
		"stop order":      {NewOrder{ClOrdID: "c8", Symbol: "BTCUSD", Side: SideBuy, OrdType: '3', TIF: '1', Qty: d("1"), Price: d("50000")}, "unsupported"},
		"bad side":        {NewOrder{ClOrdID: "c9", Symbol: "BTCUSD", Side: '5', OrdType: '2', TIF: '3', Qty: d("1"), Price: d("50000")}, "unsupported side"},
		"missing ClOrdID": {ioc("", "BTCUSD", "buy", "1", "50000"), "missing ClOrdID"},
	}
	for name, c := range cases {
		f := newFixture(t)
		f.submit(c.n)
		if len(f.rep.got) != 1 || f.rep.got[0].ExecType != ExecRejected || !strings.Contains(f.rep.got[0].Text, c.want) {
			t.Errorf("%s: got %+v", name, f.rep.got)
		}
		if len(f.gw.sent) != 0 {
			t.Errorf("%s: order was sent to OKX", name)
		}
	}
}

// TestCollarLetsPassiveOrdersRest: a buy below the mid or a sell above it
// is a working order, not a fat finger; the collar does not reject it at any
// distance. Marketable prices stay inside the collar (TestRejects).
func TestCollarLetsPassiveOrdersRest(t *testing.T) {
	for _, c := range []struct{ side, px string }{{"buy", "45000"}, {"sell", "56000"}} {
		f := newFixture(t)
		n := ioc("p1", "BTCUSD", c.side, "1", c.px)
		n.TIF = '1' // GTC: a working order
		f.submit(n)
		if len(f.gw.sent) != 1 {
			t.Fatalf("%s at %s: not sent to OKX; reports %+v", c.side, c.px, f.rep.got)
		}
		if a := f.gw.sent[0]; a.OrdType != "limit" || a.Px != c.px+".0" {
			t.Fatalf("%s at %s: args = %+v", c.side, c.px, a)
		}
	}
}

func TestNoFreshPriceRejects(t *testing.T) {
	f := newFixture(t)
	f.r.d.Prices = prices{}
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	if f.rep.last().ExecType != ExecRejected || !strings.Contains(f.rep.last().Text, "no fresh OKX price") {
		t.Fatalf("got %+v", f.rep.last())
	}
}

func TestDuplicateClOrdID(t *testing.T) {
	f := newFixture(t)
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	if len(f.gw.sent) != 1 || f.rep.last().ExecType != ExecRejected || !strings.Contains(f.rep.last().Text, "duplicate") {
		t.Fatalf("sent=%d reports=%+v", len(f.gw.sent), f.rep.got)
	}
}

func TestIOCPartialThenCanceled(t *testing.T) {
	f := newFixture(t)
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	if a := f.gw.sent[0]; a.OrdType != "ioc" || a.Sz != "1.00000000" || a.Px != "50000.0" {
		t.Fatalf("args = %+v", a)
	}
	f.ack("111")
	id := f.okxID()
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "111", State: "partially_filled", AccFillSz: "0.3", FillSz: "0.3", FillPx: "49999.9", AvgPx: "49999.9", TradeID: "t1"})
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "111", State: "canceled", AccFillSz: "0.3", AvgPx: "49999.9", CancelSource: "14"})

	if len(f.rep.got) != 3 {
		t.Fatalf("reports: %+v", f.rep.got)
	}
	n, tr, c := f.rep.got[0], f.rep.got[1], f.rep.got[2]
	if n.ExecType != ExecNew || n.OrderID != "111" || n.OnBehalfOf != "B:123" {
		t.Errorf("new = %+v", n)
	}
	if tr.ExecType != ExecTrade || tr.OrdStatus != StatusPartial || tr.LastQty != "0.3" || tr.LastPx != "49999.9" || tr.CumQty != "0.3" || tr.LeavesQty != "0.7" {
		t.Errorf("trade = %+v", tr)
	}
	if c.ExecType != ExecCanceled || c.CumQty != "0.3" || c.LeavesQty != "0" || !strings.Contains(c.Text, "IOC") {
		t.Errorf("cancel = %+v", c)
	}
}

func TestFOKNoFill(t *testing.T) {
	f := newFixture(t)
	n := ioc("c1", "BTCUSD", "sell", "2", "50000")
	n.TIF = '4'
	f.submit(n)
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: f.okxID(), OrdID: "9", State: "canceled", AccFillSz: "0", CancelSourceReason: "FOK order not fully filled"})
	if len(f.rep.got) != 2 || f.rep.got[1].ExecType != ExecCanceled || f.rep.got[1].CumQty != "0" || !strings.HasPrefix(f.rep.got[1].Text, "FOK order") {
		t.Fatalf("got %+v", f.rep.got)
	}
	f.ack("9") // late ack after the final state: no extra report
	if len(f.rep.got) != 2 {
		t.Fatalf("late ack produced a report: %+v", f.rep.last())
	}
}

func TestDuplicateAndOutOfOrderPushes(t *testing.T) {
	f := newFixture(t)
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	id := f.okxID()
	t1 := okx.OrderUpdate{ClOrdID: id, OrdID: "1", State: "partially_filled", AccFillSz: "0.4", FillSz: "0.4", FillPx: "50000", AvgPx: "50000", TradeID: "t1"}
	t2 := okx.OrderUpdate{ClOrdID: id, OrdID: "1", State: "filled", AccFillSz: "1", FillSz: "0.6", FillPx: "49999.9", AvgPx: "49999.96", TradeID: "t2"}
	// Link B delivers t2 first, then both links deliver everything again.
	for _, u := range []okx.OrderUpdate{t2, t1, t2, t1} {
		f.r.onUpdate(u)
	}
	sum := decimal.Zero
	trades := 0
	for _, e := range f.rep.got {
		if e.ExecType == ExecTrade {
			trades++
			sum = sum.Add(d(e.LastQty))
		}
	}
	if !sum.Equal(d("1")) || f.rep.last().OrdStatus != StatusFilled || f.rep.last().CumQty != "1" {
		t.Fatalf("LastQty sum=%s trades=%d last=%+v", sum, trades, f.rep.last())
	}
}

func TestOKXRejectResponse(t *testing.T) {
	f := newFixture(t)
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	f.r.onResponse(okx.OpResponse{ID: f.okxID(), Op: "order", Code: "1", Msg: "", Data: []okx.OpResult{{ClOrdID: f.okxID(), SCode: "51008", SMsg: "Order failed. Insufficient balance"}}})
	if len(f.rep.got) != 1 || f.rep.got[0].ExecType != ExecRejected || f.rep.got[0].Text != "OKX 51008: Order failed. Insufficient balance" {
		t.Fatalf("got %+v", f.rep.got)
	}
}

func TestSwapUnits(t *testing.T) {
	f := newFixture(t)
	f.submit(ioc("c1", "BTCUSD.perp", "buy", "0.5", "50000"))
	if a := f.gw.sent[0]; a.Sz != "50.00" || a.TdMode != "cross" {
		t.Fatalf("args = %+v", a)
	}
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: f.okxID(), OrdID: "1", State: "filled", AccFillSz: "50", FillSz: "50", FillPx: "50000", AvgPx: "50000", TradeID: "x"})
	if l := f.rep.last(); l.LastQty != "0.5" || l.CumQty != "0.5" || l.OrdStatus != StatusFilled {
		t.Fatalf("got %+v", l)
	}
}

// drainLookup runs ack checks and feeds the lookup result back.
func (f *fixture) drainLookup(t *testing.T) {
	t.Helper()
	f.r.checkTimers(context.Background())
	select {
	case e := <-f.r.ev:
		f.r.handle(context.Background(), e)
	case <-time.After(2 * time.Second):
		t.Fatal("no lookup result")
	}
}

func TestLostAckResolvedByLookup(t *testing.T) {
	f := newFixture(t)
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	f.lk.err = nil
	f.lk.u = okx.OrderUpdate{ClOrdID: f.okxID(), OrdID: "77", State: "filled", AccFillSz: "1", FillSz: "1", FillPx: "50000", AvgPx: "50000", TradeID: "t9"}
	*f.now = f.now.Add(600 * time.Millisecond)
	f.drainLookup(t)
	if len(f.rep.got) != 2 || f.rep.got[0].ExecType != ExecNew || f.rep.got[1].OrdStatus != StatusFilled || f.rep.got[1].OrderID != "77" {
		t.Fatalf("got %+v", f.rep.got)
	}
}

func TestLostOrderRejectedAfterWindow(t *testing.T) {
	f := newFixture(t)
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	*f.now = f.now.Add(600 * time.Millisecond)
	f.drainLookup(t) // not found yet, inside the window: nothing reported
	if len(f.rep.got) != 0 {
		t.Fatalf("reported too early: %+v", f.rep.got)
	}
	*f.now = f.now.Add(5 * time.Second)
	f.drainLookup(t)
	if len(f.rep.got) != 1 || f.rep.got[0].ExecType != ExecRejected || !strings.Contains(f.rep.got[0].Text, "no record") {
		t.Fatalf("got %+v", f.rep.got)
	}
}

func TestLookupErrorNeverGuesses(t *testing.T) {
	f := newFixture(t)
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	f.lk.err = errors.New("network down")
	*f.now = f.now.Add(10 * time.Second)
	f.drainLookup(t)
	if len(f.rep.got) != 0 {
		t.Fatalf("state guessed while OKX unreachable: %+v", f.rep.got)
	}
}

func TestLinkDownRejectsAndUncertainWaits(t *testing.T) {
	f := newFixture(t)
	f.gw.err = okx.ErrNotReady
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	if f.rep.last().ExecType != ExecRejected || !strings.Contains(f.rep.last().Text, "not available") {
		t.Fatalf("got %+v", f.rep.last())
	}
	f.gw.err = okx.ErrSendUncertain
	f.submit(ioc("c2", "BTCUSD", "buy", "1", "50000"))
	if len(f.rep.got) != 1 {
		t.Fatalf("uncertain send must not be reported yet: %+v", f.rep.got)
	}
}

func TestBackPressure(t *testing.T) {
	f := newFixture(t)
	f.r = New(Config{QueueSize: 1}, f.r.d)
	f.r.Submit(ioc("c1", "BTCUSD", "buy", "1", "50000")) // fills the queue (Run not started)
	f.r.Submit(ioc("c2", "BTCUSD", "buy", "1", "50000"))
	if len(f.rep.got) != 1 || f.rep.got[0].ClOrdID != "c2" || !strings.Contains(f.rep.got[0].Text, "queue full") {
		t.Fatalf("got %+v", f.rep.got)
	}
}

func TestUnexplainedUpdateCounted(t *testing.T) {
	f := newFixture(t)
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: "manual", State: "filled"})
	if f.r.stats.Unexplained != 1 || len(f.rep.got) != 0 {
		t.Fatalf("stats=%+v reports=%v", f.r.stats, f.rep.got)
	}
}

func TestLiveTestCap(t *testing.T) {
	f := newFixture(t)
	f.r.d.LiveTest = &LiveTestCap{MaxNotional: d("100"), Symbols: map[string]bool{"BTCUSD": true}}
	f.submit(ioc("c1", "BTCUSD", "buy", "0.01", "50000")) // 500 > 100
	if f.rep.last().ExecType != ExecRejected || !strings.Contains(f.rep.last().Text, "live-test cap of 100") {
		t.Fatalf("got %+v", f.rep.last())
	}
	f.submit(ioc("c2", "BTCUSD.perp", "buy", "0.001", "50000"))
	if !strings.Contains(f.rep.last().Text, "not in live_test.symbols") {
		t.Fatalf("got %+v", f.rep.last())
	}
	f.submit(ioc("c3", "BTCUSD", "buy", "0.001", "50000")) // 50 <= 100
	if len(f.gw.sent) != 1 {
		t.Fatalf("small live-test order was not sent: %+v", f.rep.got)
	}
	// The cap changed on the Symbols tab (risk reload) replaces the file's.
	f.r.risk.cfg.LiveTestMaxNotional = d("1000")
	f.submit(ioc("c4", "BTCUSD", "buy", "0.01", "50000")) // 500 <= 1000
	if len(f.gw.sent) != 2 {
		t.Fatalf("order under the raised cap was not sent: %+v", f.rep.last())
	}
	f.submit(ioc("c5", "BTCUSD", "buy", "0.03", "50000")) // 1500 > 1000
	if !strings.Contains(f.rep.last().Text, "live-test cap of 1000") {
		t.Fatalf("got %+v", f.rep.last())
	}
}

// ---- cancel / replace / status / reconciliation ----

func gtc(clOrdID, qty, px string) NewOrder {
	return NewOrder{ClOrdID: clOrdID, Symbol: "BTCUSD", Side: SideBuy, OrdType: '2', TIF: '1', Qty: d(qty), Price: d(px), OnBehalfOf: "B:1", Account: "book1"}
}

func (f *fixture) restingOrder(t *testing.T) string {
	t.Helper()
	f.submit(gtc("o1", "1", "49990"))
	f.ack("500")
	id := f.okxID()
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "live", AccFillSz: "0", Px: "49990", Sz: "1"})
	return id
}

func (f *fixture) lastOp() string { return f.gw.ids[len(f.gw.ids)-1] }

func TestCancelConfirmedByPush(t *testing.T) {
	f := newFixture(t)
	id := f.restingOrder(t)
	f.r.onCancel(context.Background(), CancelRequest{Session: "S", ClOrdID: "c1", OrigClOrdID: "o1", Symbol: "BTCUSD", Side: SideBuy})
	if len(f.gw.cancels) != 1 || f.gw.cancels[0].ClOrdID != id {
		t.Fatalf("cancels = %+v", f.gw.cancels)
	}
	f.r.onResponse(okx.OpResponse{ID: f.lastOp(), Op: "cancel-order", Code: "0", Data: []okx.OpResult{{ClOrdID: id, SCode: "0"}}})
	if n := len(f.rep.got); n != 1 { // only the New so far: OKX's push confirms
		t.Fatalf("reported before the push: %+v", f.rep.got)
	}
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "canceled", AccFillSz: "0", CancelSource: "1"})
	c := f.rep.last()
	if c.ExecType != ExecCanceled || c.ClOrdID != "c1" || c.OrigClOrdID != "o1" || c.LeavesQty != "0" || c.OrderID != "500" {
		t.Fatalf("cancel report = %+v", c)
	}
	// The cancel's ClOrdID cannot be reused, and the order is final.
	f.r.onCancel(context.Background(), CancelRequest{Session: "S", ClOrdID: "c2", OrigClOrdID: "o1"})
	if r := f.rep.rejs[len(f.rep.rejs)-1]; r.Reason != CxlTooLate || r.ResponseTo != RespToCancel {
		t.Fatalf("second cancel = %+v", r)
	}
}

func TestCancelRejects(t *testing.T) {
	f := newFixture(t)
	f.r.onCancel(context.Background(), CancelRequest{Session: "S", ClOrdID: "c1", OrigClOrdID: "nope"})
	if r := f.rep.rejs[0]; r.Reason != CxlUnknownOrder || r.OrderID != "NONE" {
		t.Fatalf("unknown = %+v", r)
	}
	f.restingOrder(t)
	f.r.onCancel(context.Background(), CancelRequest{Session: "S", ClOrdID: "o1", OrigClOrdID: "o1"})
	if r := f.rep.rejs[1]; r.Reason != CxlDuplicateID {
		t.Fatalf("dup = %+v", r)
	}
	f.r.onCancel(context.Background(), CancelRequest{Session: "S", ClOrdID: "c2", OrigClOrdID: "o1"})
	f.r.onCancel(context.Background(), CancelRequest{Session: "S", ClOrdID: "c3", OrigClOrdID: "o1"})
	if r := f.rep.rejs[2]; r.Reason != CxlPending {
		t.Fatalf("pending = %+v", r)
	}
	if len(f.gw.cancels) != 1 {
		t.Fatalf("cancels sent = %d", len(f.gw.cancels))
	}
}

// OKX fills the order before the cancel lands: the cancel is rejected as
// too late and the fill is reported, in whichever order they arrive.
func TestCancelRaceWithFill(t *testing.T) {
	for _, fillFirst := range []bool{true, false} {
		f := newFixture(t)
		id := f.restingOrder(t)
		f.r.onCancel(context.Background(), CancelRequest{Session: "S", ClOrdID: "c1", OrigClOrdID: "o1"})
		op := f.lastOp()
		fill := func() {
			f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "filled", AccFillSz: "1", FillSz: "1", FillPx: "49990", AvgPx: "49990", TradeID: "t1"})
		}
		refuse := func() {
			f.r.onResponse(okx.OpResponse{ID: op, Op: "cancel-order", Code: "1", Data: []okx.OpResult{{ClOrdID: id, SCode: "51402", SMsg: "Order cancellation failed as the order has been completed."}}})
		}
		if fillFirst {
			fill()
			refuse()
		} else {
			refuse()
			fill()
		}
		if len(f.rep.rejs) != 1 || f.rep.rejs[0].Reason != CxlTooLate || f.rep.rejs[0].ClOrdID != "c1" {
			t.Fatalf("fillFirst=%v rejects = %+v", fillFirst, f.rep.rejs)
		}
		if l := f.rep.last(); l.OrdStatus != StatusFilled || l.CumQty != "1" || l.ClOrdID != "o1" {
			t.Fatalf("fillFirst=%v fill = %+v", fillFirst, l)
		}
	}
}

func TestCancelFallsBackToREST(t *testing.T) {
	f := newFixture(t)
	id := f.restingOrder(t)
	f.gw.cxlErr = okx.ErrNotReady
	rc := &restCancel{}
	f.r.d.RESTCancel = rc
	f.r.onCancel(context.Background(), CancelRequest{Session: "S", ClOrdID: "c1", OrigClOrdID: "o1"})
	select {
	case e := <-f.r.ev:
		f.r.handle(context.Background(), e)
	case <-time.After(2 * time.Second):
		t.Fatal("no REST result")
	}
	if rc.got() != id || len(f.rep.rejs) != 0 {
		t.Fatalf("rest cancel = %q rejects=%+v", rc.got(), f.rep.rejs)
	}
}

type restCancel struct {
	mu sync.Mutex
	id string
}

func (r *restCancel) CancelOrder(_ context.Context, _ string, a okx.CancelArgs) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.id = a.ClOrdID
	return nil
}
func (r *restCancel) got() string { r.mu.Lock(); defer r.mu.Unlock(); return r.id }

func TestCancelNoLinkNoREST(t *testing.T) {
	f := newFixture(t)
	f.restingOrder(t)
	f.gw.cxlErr = okx.ErrNotReady
	f.r.onCancel(context.Background(), CancelRequest{Session: "S", ClOrdID: "c1", OrigClOrdID: "o1"})
	if len(f.rep.rejs) != 1 || !strings.Contains(f.rep.rejs[0].Text, "not available") {
		t.Fatalf("rejects = %+v", f.rep.rejs)
	}
	// The order is not stuck pending: a later cancel is accepted.
	f.gw.cxlErr = nil
	f.r.onCancel(context.Background(), CancelRequest{Session: "S", ClOrdID: "c2", OrigClOrdID: "o1"})
	if len(f.gw.cancels) != 1 {
		t.Fatalf("cancels = %+v", f.gw.cancels)
	}
}

func TestReplaceAmendsInPlace(t *testing.T) {
	f := newFixture(t)
	id := f.restingOrder(t)
	// partial fill first, then amend qty up and price
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "partially_filled", AccFillSz: "0.4", FillSz: "0.4", FillPx: "49990", AvgPx: "49990", TradeID: "t1"})
	f.r.onReplace(ReplaceRequest{Session: "S", ClOrdID: "o2", OrigClOrdID: "o1", Symbol: "BTCUSD", Side: SideBuy, OrdType: '2', Qty: d("2"), Price: d("49995")})
	if len(f.gw.amends) != 1 {
		t.Fatalf("amends = %+v rejects=%+v", f.gw.amends, f.rep.rejs)
	}
	a := f.gw.amends[0]
	if a.ClOrdID != id || a.NewSz != "2.00000000" || a.NewPx != "49995.0" || a.ReqID != f.lastOp() {
		t.Fatalf("amend args = %+v", a)
	}
	f.r.onResponse(okx.OpResponse{ID: a.ReqID, Op: "amend-order", Code: "0", Data: []okx.OpResult{{ClOrdID: id, SCode: "0"}}})
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "partially_filled", AccFillSz: "0.4", Px: "49995", Sz: "2", ReqID: a.ReqID, AmendResult: "0"})
	r := f.rep.last()
	if r.ExecType != ExecReplaced || r.ClOrdID != "o2" || r.OrigClOrdID != "o1" || r.OrderQty != "2" || r.Price != "49995" ||
		r.CumQty != "0.4" || r.LeavesQty != "1.6" || r.OrdStatus != StatusPartial {
		t.Fatalf("replaced = %+v", r)
	}
	// Later reports carry the new ClOrdID; the old one is no longer current.
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "filled", AccFillSz: "2", FillSz: "1.6", FillPx: "49995", AvgPx: "49993.4", TradeID: "t2"})
	if l := f.rep.last(); l.ClOrdID != "o2" || l.OrdStatus != StatusFilled || l.LastQty != "1.6" {
		t.Fatalf("fill after amend = %+v", l)
	}
}

func TestReplaceRejects(t *testing.T) {
	cases := map[string]struct {
		q    ReplaceRequest
		want string
	}{
		"side":       {ReplaceRequest{Side: SideSell, Qty: d("1"), Price: d("49990")}, "cannot be changed"},
		"collar":     {ReplaceRequest{Side: SideBuy, Qty: d("1"), Price: d("52000")}, "from the OKX mid"},
		"too big":    {ReplaceRequest{Side: SideBuy, Qty: d("9"), Price: d("49990")}, "exceeds the limit"},
		"off tick":   {ReplaceRequest{Side: SideBuy, Qty: d("1"), Price: d("49990.05")}, "tick size"},
		"no change":  {ReplaceRequest{Side: SideBuy, Qty: d("1"), Price: d("49990")}, "nothing to amend"},
		"below fill": {ReplaceRequest{Side: SideBuy, Qty: d("0.2"), Price: d("49990")}, "must exceed the filled"},
	}
	for name, c := range cases {
		f := newFixture(t)
		id := f.restingOrder(t)
		f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "partially_filled", AccFillSz: "0.3", FillSz: "0.3", FillPx: "49990", TradeID: "t1"})
		q := c.q
		q.Session, q.ClOrdID, q.OrigClOrdID, q.Symbol, q.OrdType = "S", "o2", "o1", "BTCUSD", '2'
		f.r.onReplace(q)
		if len(f.rep.rejs) != 1 || f.rep.rejs[0].ResponseTo != RespToReplace || !strings.Contains(f.rep.rejs[0].Text, c.want) {
			t.Errorf("%s: rejects = %+v", name, f.rep.rejs)
		}
		if len(f.gw.amends) != 0 {
			t.Errorf("%s: amend sent", name)
		}
	}
	// IOC orders never rest, so they cannot be amended.
	f := newFixture(t)
	f.submit(ioc("i1", "BTCUSD", "buy", "1", "50000"))
	f.ack("9")
	f.r.onReplace(ReplaceRequest{Session: "S", ClOrdID: "i2", OrigClOrdID: "i1", Symbol: "BTCUSD", Side: SideBuy, Qty: d("2"), Price: d("50000")})
	if len(f.rep.rejs) != 1 || !strings.Contains(f.rep.rejs[0].Text, "resting limit") {
		t.Fatalf("ioc amend = %+v", f.rep.rejs)
	}
}

func TestReplaceFailedAtOKX(t *testing.T) {
	f := newFixture(t)
	id := f.restingOrder(t)
	f.r.onReplace(ReplaceRequest{Session: "S", ClOrdID: "o2", OrigClOrdID: "o1", Symbol: "BTCUSD", Side: SideBuy, Qty: d("1"), Price: d("49995")})
	req := f.lastOp()
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "live", ReqID: req, AmendResult: "-1", Code: "51503", Msg: "amend failed"})
	if len(f.rep.rejs) != 1 || f.rep.rejs[0].ClOrdID != "o2" || f.rep.rejs[0].OrigClOrdID != "o1" {
		t.Fatalf("rejects = %+v", f.rep.rejs)
	}
	// The order keeps its original ClOrdID and can be amended again.
	f.r.onReplace(ReplaceRequest{Session: "S", ClOrdID: "o3", OrigClOrdID: "o1", Symbol: "BTCUSD", Side: SideBuy, Qty: d("1"), Price: d("49996")})
	if len(f.gw.amends) != 2 {
		t.Fatalf("second amend not sent: %+v", f.rep.rejs)
	}
}

// An amend whose push is lost is confirmed by looking the order up.
func TestReplaceConfirmedByLookup(t *testing.T) {
	f := newFixture(t)
	id := f.restingOrder(t)
	f.r.onReplace(ReplaceRequest{Session: "S", ClOrdID: "o2", OrigClOrdID: "o1", Symbol: "BTCUSD", Side: SideBuy, Qty: d("1"), Price: d("49995")})
	f.lk.err = nil
	f.lk.u = okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "live", AccFillSz: "0", Px: "49995", Sz: "1"}
	*f.now = f.now.Add(4 * time.Second)
	f.drainLookup(t)
	if l := f.rep.last(); l.ExecType != ExecReplaced || l.ClOrdID != "o2" {
		t.Fatalf("got %+v", f.rep.got)
	}
}

func TestStatusRequest(t *testing.T) {
	f := newFixture(t)
	f.restingOrder(t)
	f.r.onStatus(StatusRequest{Session: "S", ClOrdID: "o1"})
	if l := f.rep.last(); l.ExecType != ExecStatus || l.OrdStatus != StatusNew || l.OrderID != "500" || l.LeavesQty != "1" {
		t.Fatalf("status = %+v", l)
	}
	f.r.onStatus(StatusRequest{Session: "S", ClOrdID: "zz", Symbol: "BTCUSD"})
	if l := f.rep.last(); l.ExecType != ExecStatus || l.OrdStatus != StatusRejected || l.Text != "unknown order" {
		t.Fatalf("unknown = %+v", l)
	}
}

// A fill missed while the WS was down is found by reconciliation and
// reported once, flagged PossResend; repeating it reports nothing.
func TestReconcileMissedFill(t *testing.T) {
	f := newFixture(t)
	id := f.restingOrder(t)
	u := okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "filled", AccFillSz: "1", AvgPx: "49990"}
	f.r.handle(context.Background(), event{recon: &u})
	l := f.rep.last()
	if l.OrdStatus != StatusFilled || !l.PossResend || l.LastQty != "1" {
		t.Fatalf("recon = %+v", l)
	}
	n := len(f.rep.got)
	f.r.handle(context.Background(), event{recon: &u})
	f.r.onFills(fillsEvent{account: "A", fills: []okx.Fill{{InstID: "BTC-USDT", ClOrdID: id, TradeID: "t7", FillSz: "1", FillPx: "49990"}}})
	if len(f.rep.got) != n {
		t.Fatalf("duplicate reports: %+v", f.rep.got[n:])
	}
}

func TestReconcileUnexplainedFill(t *testing.T) {
	f := newFixture(t)
	fl := okx.Fill{InstID: "BTC-USDT-SWAP", TradeID: "99", OrdID: "123", Side: "sell", FillPx: "50000", FillSz: "3", Ts: "1700000000000"}
	f.r.onFills(fillsEvent{account: "A", fills: []okx.Fill{fl}})
	f.r.onFills(fillsEvent{account: "A", fills: []okx.Fill{fl}})
	if len(f.rep.unexp) != 1 {
		t.Fatalf("unexplained = %+v", f.rep.unexp)
	}
	u := f.rep.unexp[0]
	if u.Symbol != "BTCUSD.perp" || u.Qty != "0.03" || u.Side != SideSell || u.TradeID != "99" {
		t.Fatalf("unexplained = %+v", u)
	}
}

func TestDrainRejectsAndCancels(t *testing.T) {
	f := newFixture(t)
	id := f.restingOrder(t)
	f.r.draining = true
	if n := f.r.cancelAll("bridge shutting down"); n != 1 || f.gw.cancels[0].ClOrdID != id {
		t.Fatalf("cancelAll = %d %+v", n, f.gw.cancels)
	}
	f.submit(gtc("o9", "1", "49990"))
	if l := f.rep.last(); l.ExecType != ExecRejected || !strings.Contains(l.Text, "shutting down") {
		t.Fatalf("new while draining = %+v", l)
	}
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "500", State: "canceled", CancelSource: "1"})
	for _, r := range f.rep.got {
		if r.ExecType == ExecCanceled && (r.ClOrdID != "o1" || !strings.Contains(r.Text, "shutting down")) {
			t.Fatalf("cancel report = %+v", r)
		}
	}
}

func TestInstrumentRateLimit(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < 31; i++ {
		f.submit(ioc(fmt.Sprintf("r%d", i), "BTCUSD", "buy", "0.001", "50000"))
	}
	// A window of 2 s never carries more than 60: burst 30, then 15/s.
	if len(f.gw.sent) != 30 {
		t.Fatalf("sent %d, want 30", len(f.gw.sent))
	}
	if l := f.rep.last(); l.ExecType != ExecRejected || !strings.Contains(l.Text, "rate limit: 60 requests per 2 s for BTC-USDT") {
		t.Fatalf("last = %+v", l)
	}
	*f.now = f.now.Add(time.Second)
	for i := 0; i < 16; i++ {
		f.submit(ioc(fmt.Sprintf("s%d", i), "BTCUSD", "buy", "0.001", "50000"))
	}
	if len(f.gw.sent) != 45 {
		t.Fatalf("sent %d after 1 s, want 45", len(f.gw.sent))
	}
	// Another instrument has its own bucket.
	f.submit(ioc("p1", "BTCUSD.perp", "buy", "0.01", "50000"))
	if len(f.gw.sent) != 46 || f.r.stats.RateLimited != 2 {
		t.Fatalf("sent %d limited %d", len(f.gw.sent), f.r.stats.RateLimited)
	}
}

func TestAccountRateLimit(t *testing.T) {
	f := newFixture(t)
	f.r.d.AccountLimit = map[string]int{"A": 10}
	for i := 0; i < 4; i++ {
		f.submit(ioc(fmt.Sprintf("a%d", i), "BTCUSD", "buy", "0.001", "50000"))
		f.submit(ioc(fmt.Sprintf("b%d", i), "BTCUSD.perp", "buy", "0.01", "50000"))
	}
	if len(f.gw.sent) != 5 || !strings.Contains(f.rep.last().Text, "OKX account A") {
		t.Fatalf("sent %d last %+v", len(f.gw.sent), f.rep.last())
	}
}

// The kill switch cancels everything even past the per-instrument cancel
// limit: the excess waits for headroom instead of being dropped.
func TestCancelAllQueuesPastRateLimit(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < 40; i++ {
		if i == 20 {
			*f.now = f.now.Add(2 * time.Second) // order bucket refills
		}
		f.submit(gtc(fmt.Sprintf("g%d", i), "0.001", "49990"))
		f.ack(fmt.Sprintf("%d", 1000+i))
	}
	if n := f.r.cancelAll("kill switch"); n != 40 {
		t.Fatalf("cancelAll = %d", n)
	}
	if len(f.gw.cancels) != 30 || len(f.r.cancelQueue) != 10 {
		t.Fatalf("sent %d queued %d", len(f.gw.cancels), len(f.r.cancelQueue))
	}
	*f.now = f.now.Add(time.Second)
	f.r.checkTimers(context.Background())
	if len(f.gw.cancels) != 40 || len(f.r.cancelQueue) != 0 {
		t.Fatalf("after 1 s: sent %d queued %d", len(f.gw.cancels), len(f.r.cancelQueue))
	}
}

func TestInstrumentNotLive(t *testing.T) {
	f := newFixture(t)
	f.r.d.Instruments = instruments.New(src{{InstID: "BTC-USDT", InstType: "SPOT", State: "suspend", TickSz: d("0.1"), LotSz: d("0.00000001"), MinSz: d("0.00001")}},
		[]config.Instrument{{HubSymbol: "BTCUSD", InstID: "BTC-USDT", InstType: "SPOT", TdMode: "cash", Account: "A", LotMultiplier: d("1"), PriceCollarPct: d("1"), MaxOrderQty: d("5"), Trading: true}},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := f.r.d.Instruments.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	if l := f.rep.last(); l.ExecType != ExecRejected || !strings.Contains(l.Text, "suspend, not live") || len(f.gw.sent) != 0 {
		t.Fatalf("got %+v", l)
	}
}

func TestOrderTimings(t *testing.T) {
	f := newFixture(t)
	n := ioc("c1", "BTCUSD", "buy", "1", "50000")
	n.Received = f.now.Add(-2 * time.Millisecond) // waited 2 ms before reaching the router
	f.submit(n)
	*f.now = f.now.Add(3 * time.Millisecond)
	f.ack("111")
	*f.now = f.now.Add(5 * time.Millisecond)
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: f.okxID(), OrdID: "111", State: "filled", AccFillSz: "1", FillSz: "1", FillPx: "50000", AvgPx: "50000", TradeID: "t1"})
	tm := f.r.Timings()
	if len(tm) != 1 {
		t.Fatalf("timings: %+v", tm)
	}
	x := tm[0]
	if x.ClOrdID != "c1" || x.Side != "buy" || x.Status != "filled" || x.ToOKXMs != 2 || x.AckMs != 3 || x.TotalMs != 10 {
		t.Fatalf("timing: %+v", x)
	}
	// The ring keeps the newest orders only, newest first.
	var ring timingRing
	for i := 0; i < timingKeep+5; i++ {
		ring.start(fmt.Sprintf("o%d", i), NewOrder{ClOrdID: fmt.Sprintf("k%d", i)}, time.Millisecond)
	}
	ring.update("o0", func(t *OrderTiming) { t.Status = "gone" }) // dropped: no effect
	ring.update(fmt.Sprintf("o%d", timingKeep+4), func(t *OrderTiming) { t.Status = "filled" })
	tm = ring.list()
	if len(tm) != timingKeep || tm[0].ClOrdID != fmt.Sprintf("k%d", timingKeep+4) || tm[0].Status != "filled" || tm[len(tm)-1].ClOrdID != "k5" {
		t.Fatalf("ring: %d %+v %+v", len(tm), tm[0], tm[len(tm)-1])
	}
}

func TestFillsMakerTakerAndFees(t *testing.T) {
	f := newFixture(t)
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	id := f.okxID()
	f.ack("111")
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "111", State: "partially_filled", AccFillSz: "0.4", FillSz: "0.4", FillPx: "49999.9",
		AvgPx: "49999.9", TradeID: "t1", ExecType: "T", FillFee: "-0.0004", FillFeeCcy: "BTC", FillTime: "1700000000123"})
	// The same trade from a second link: counted once.
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "111", State: "partially_filled", AccFillSz: "0.4", FillSz: "0.4", FillPx: "49999.9",
		AvgPx: "49999.9", TradeID: "t1", ExecType: "T", FillFee: "-0.0004", FillFeeCcy: "BTC", FillTime: "1700000000123"})
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "111", State: "filled", AccFillSz: "1", FillSz: "0.6", FillPx: "50000",
		AvgPx: "49999.96", TradeID: "t2", ExecType: "M", FillFee: "0.00012", FillFeeCcy: "BTC"})
	fills, tot := f.r.Fills()
	if len(fills) != 2 || fills[0].TradeID != "t2" || fills[0].Liquidity != "maker" || fills[1].Liquidity != "taker" ||
		fills[1].Fee != "-0.0004" || fills[1].Qty != "0.4" || fills[1].Time.UnixMilli() != 1700000000123 || fills[1].Side != "buy" {
		t.Fatalf("fills: %+v", fills)
	}
	if tot.Fills != 2 || tot.Maker != 1 || tot.Taker != 1 || tot.Fees["BTC"] != "-0.00028" {
		t.Fatalf("totals: %+v", tot)
	}
}

func TestOrderLog(t *testing.T) {
	f := newFixture(t)
	// Filled IOC, then a reject before sending, then a duplicate ClOrdID.
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	id := f.okxID()
	f.ack("111")
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "111", State: "partially_filled", AccFillSz: "0.4", FillSz: "0.4", FillPx: "50000", AvgPx: "50000", TradeID: "t1"})
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "111", State: "canceled", AccFillSz: "0.4", AvgPx: "50000", CancelSource: "14"})
	f.submit(ioc("c2", "NOPE", "sell", "1", "1"))
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	rows := f.r.Orders()
	if len(rows) != 3 {
		t.Fatalf("rows: %+v", rows)
	}
	dup, rej, c1 := rows[0], rows[1], rows[2]
	if c1.ClOrdID != "c1" || c1.Status != "part filled, rest cancelled" || c1.Filled != "0.4" || c1.AvgPx != "50000" ||
		c1.OrderID != "111" || c1.Type != "limit IOC" || c1.Side != "buy" || c1.Text == "" {
		t.Fatalf("c1: %+v", c1)
	}
	if rej.ClOrdID != "c2" || rej.Status != "rejected" || !strings.Contains(rej.Text, "unknown symbol") || rej.OrderID != "NONE" {
		t.Fatalf("c2: %+v", rej)
	}
	if dup.ClOrdID != "c1" || dup.Status != "rejected" || !strings.Contains(dup.Text, "duplicate") || dup.Key == c1.Key {
		t.Fatalf("dup: %+v", dup)
	}
}

func TestSpotBuyGrossedUpForFee(t *testing.T) {
	f := newFixture(t)
	f.r.d.SpotFee = func(string, okx.InstrumentSpec) (decimal.Decimal, bool) { return d("0.001"), true }
	// Full fill: OKX buys 1/0.999 (on the lot); the client sees exactly 1.
	f.submit(ioc("c1", "BTCUSD", "buy", "1", "50000"))
	if a := f.gw.sent[0]; a.Sz != "1.00100101" {
		t.Fatalf("sent sz %s, want 1.00100101", a.Sz)
	}
	id := f.okxID()
	f.ack("1")
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "1", State: "filled", AccFillSz: "1.00100101", FillSz: "1.00100101", FillPx: "50000", AvgPx: "50000", TradeID: "t1"})
	if r := f.rep.last(); r.OrdStatus != StatusFilled || r.CumQty != "1" || r.LastQty != "1" || r.LeavesQty != "0" {
		t.Fatalf("full fill report %+v", r)
	}

	// Partial fill then cancel: scaled down, never more than the account holds.
	f.submit(ioc("c2", "BTCUSD", "buy", "1", "50000"))
	id = f.okxID()
	f.ack("2")
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "2", State: "partially_filled", AccFillSz: "0.5", FillSz: "0.5", FillPx: "50000", AvgPx: "50000", TradeID: "t2"})
	f.r.onUpdate(okx.OrderUpdate{ClOrdID: id, OrdID: "2", State: "canceled", AccFillSz: "0.5", AvgPx: "50000", CancelSource: "14"})
	var cum decimal.Decimal
	for _, r := range f.rep.got {
		if r.ClOrdID == "c2" && r.CumQty != "" {
			cum = d(r.CumQty)
		}
	}
	held := d("0.5").Mul(d("0.999")) // what the account received after the fee
	if !cum.IsPositive() || cum.GreaterThan(held) || f.rep.last().OrdStatus != StatusCanceled {
		t.Fatalf("partial: reported %s, account holds %s; last %+v", cum, held, f.rep.last())
	}

	// Sells and swaps are not grossed up.
	f.submit(ioc("c3", "BTCUSD", "sell", "1", "50000"))
	f.submit(ioc("c4", "BTCUSD.perp", "buy", "1", "50000"))
	if a, b := f.gw.sent[2], f.gw.sent[3]; a.Sz != "1.00000000" || b.Sz != "100.00" {
		t.Fatalf("sell %s swap %s", a.Sz, b.Sz)
	}

	// Fee unknown: spot buys are refused, nothing sent.
	f.r.d.SpotFee = func(string, okx.InstrumentSpec) (decimal.Decimal, bool) { return decimal.Zero, false }
	n := len(f.gw.sent)
	f.submit(ioc("c5", "BTCUSD", "buy", "1", "50000"))
	if len(f.gw.sent) != n || !strings.Contains(f.rep.last().Text, "fee rate") {
		t.Fatalf("unknown fee: %+v", f.rep.last())
	}
}

func TestSpotInMarginAccount(t *testing.T) {
	f := newFixture(t)
	f.r.d.SpotMargin = func(string) bool { return true }
	// Market sell: cross margin, size in the coin (OKX borrows it if needed).
	f.submit(NewOrder{ClOrdID: "s1", Symbol: "BTCUSD", Side: SideSell, OrdType: '1', TIF: '1', Qty: d("0.5"), Price: d("50000")})
	if a := f.gw.sent[0]; a.TdMode != "cross" || a.OrdType != "market" || a.TgtCcy != "" || a.Sz != "0.50000000" || a.Ccy != "USDT" {
		t.Fatalf("sell args %+v", a)
	}
	// Market buy: an IOC limited to mid + collar (1%), size exact in the coin.
	f.submit(NewOrder{ClOrdID: "b1", Symbol: "BTCUSD", Side: SideBuy, OrdType: '1', TIF: '1', Qty: d("0.5"), Price: d("50000")})
	if a := f.gw.sent[1]; a.TdMode != "cross" || a.OrdType != "ioc" || a.Px != "50500.0" || a.TgtCcy != "" || a.Sz != "0.50000000" {
		t.Fatalf("buy args %+v", a)
	}
	// OKX's own band below the collar: the IOC is capped at it.
	f.r.d.BuyLimit = func(string) (decimal.Decimal, bool) { return d("50200.3"), true }
	f.submit(NewOrder{ClOrdID: "b9", Symbol: "BTCUSD", Side: SideBuy, OrdType: '1', TIF: '1', Qty: d("0.1"), Price: d("50000")})
	if a := f.gw.sent[len(f.gw.sent)-1]; a.Px != "50200.3" {
		t.Fatalf("band cap: %+v", a)
	}
	f.gw.sent = f.gw.sent[:len(f.gw.sent)-1]
	f.r.d.BuyLimit = nil
	// Limit orders keep their own price; swaps are unchanged.
	f.submit(gtc("g1", "0.1", "49990"))
	f.submit(ioc("p1", "BTCUSD.perp", "buy", "1", "50000"))
	if a, b := f.gw.sent[2], f.gw.sent[3]; a.TdMode != "cross" || a.OrdType != "limit" || a.Px != "49990.0" || b.TdMode != "cross" || b.OrdType != "ioc" {
		t.Fatalf("limit %+v swap %+v", a, b)
	}
	// Cash accounts are unchanged.
	f.r.d.SpotMargin = func(string) bool { return false }
	f.submit(NewOrder{ClOrdID: "b2", Symbol: "BTCUSD", Side: SideBuy, OrdType: '1', TIF: '1', Qty: d("0.5"), Price: d("50000")})
	if a := f.gw.sent[4]; a.TdMode != "cash" || a.OrdType != "market" || a.TgtCcy != "base_ccy" {
		t.Fatalf("cash buy %+v", a)
	}
}
